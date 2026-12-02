package buildanalyzer

// Upstream-attribution walks across Snapshot.Deps.
//
// llbuild's rule graph has two kinds of nodes: Commands (manifest-derived,
// key-prefixed `C`) and Nodes (files / virtual nodes, key-prefixed `N`).
// Every edge carries through a Node — a Command reads a Node (an input file),
// a Node is produced by a Command (an output file). So the "A depends on B"
// relation at the Command level is a two-hop walk: `C_A -> N_X -> C_B`.
//
// The walkers here return Command keys only; Node intermediates are stepped
// over. All walkers are iterative DFS so the call stack doesn't blow on the
// 10k+ edge chains a monorepo produces. Cycle guards use a visited set.

// Rule-key prefix tags.
const (
	rulePrefixCommand = 'C'
	rulePrefixNode    = 'N'
)

// TransitiveCommandDeps returns every Command key transitively reachable from
// cmdKey via the two-hop C -> N -> C walk. The starting Command is NOT
// included in the result. Order is insertion-order along a DFS pre-order
// traversal — stable between runs on the same adjacency, not sorted.
//
// A plain []string reads cleaner here than iter.Seq — callers typically want
// `len()` and random access (for truncation / amplification math), and the
// result set is bounded by the total Command count which fits comfortably in
// RAM.
func TransitiveCommandDeps(snap Snapshot, cmdKey string) []string {
	if snap.Deps == nil {
		return nil
	}

	if !isCommandKey(cmdKey) {
		return nil
	}

	visited := make(map[string]struct{}, 32)
	visited[cmdKey] = struct{}{}

	out := make([]string, 0, 32)
	stack := []string{cmdKey}

	for len(stack) > 0 {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		for _, cmd := range directCommandDeps(snap, current, visited) {
			visited[cmd] = struct{}{}
			out = append(out, cmd)
			stack = append(stack, cmd)
		}
	}

	return out
}

// DirectCommandDeps returns the immediate upstream Commands of cmdKey — the
// `C -> N -> C` single-hop. Used by Classify to populate ChangeCauseKeys. The
// walker still uses the Command-level visited set so a Node fanning into
// multiple producers deduplicates.
func DirectCommandDeps(snap Snapshot, cmdKey string) []string {
	if snap.Deps == nil || !isCommandKey(cmdKey) {
		return nil
	}

	return directCommandDeps(snap, cmdKey, map[string]struct{}{cmdKey: {}})
}

// UpstreamRanCommands returns the subset of TransitiveCommandDeps whose rule
// row carries the snapshot's current iteration — i.e. Commands that also ran
// this build. Used to compute UpstreamRanCount and RootCause: when the count
// is zero the task is a root cause of the ran set.
//
// Returns a deduplicated set as a []string in DFS pre-order; callers typically
// treat it as a set via `len()`.
func UpstreamRanCommands(snap Snapshot, cmdKey string) []string {
	all := TransitiveCommandDeps(snap, cmdKey)
	if len(all) == 0 {
		return nil
	}

	out := make([]string, 0, len(all))
	for _, k := range all {
		rule, ok := snap.Rules[k]
		if !ok {
			continue
		}

		if ruleRanThisBuild(rule, snap.Iteration) {
			out = append(out, k)
		}
	}

	return out
}

// Private — helpers.

// upstreamIndex counts UpstreamRanCommands over int ids, resolving each Command's direct upstream once per Classify.
type upstreamIndex struct {
	snap  Snapshot
	ids   map[string]int32
	keys  []string
	up    [][]int32
	ready []bool
	ran   []bool
	mark  []uint32
	gen   uint32
	stack []int32
	// attributed is per rule key: a swift driver's rule backs every one of its sub-events.
	attributed map[string]attribution
}

type attribution struct {
	count  int
	causes []string
}

func newUpstreamIndex(snap Snapshot) *upstreamIndex {
	return &upstreamIndex{snap: snap, ids: make(map[string]int32, len(snap.Deps)), attributed: map[string]attribution{}}
}

// ranCount equals len(UpstreamRanCommands(snap, cmdKey)).
func (x *upstreamIndex) ranCount(cmdKey string) int {
	if x.snap.Deps == nil || !isCommandKey(cmdKey) {
		return 0
	}

	start := x.id(cmdKey)
	x.gen++
	x.mark[start] = x.gen
	x.stack = append(x.stack[:0], start)

	count := 0
	for len(x.stack) > 0 {
		current := x.stack[len(x.stack)-1]
		x.stack = x.stack[:len(x.stack)-1]

		for _, dep := range x.upstream(current) {
			if x.mark[dep] == x.gen {
				continue
			}

			x.mark[dep] = x.gen
			if x.ran[dep] {
				count++
			}
			x.stack = append(x.stack, dep)
		}
	}

	return count
}

func (x *upstreamIndex) id(key string) int32 {
	if id, ok := x.ids[key]; ok {
		return id
	}

	id := int32(len(x.keys)) //nolint:gosec // bounded by the build.db rule count
	rule, ok := x.snap.Rules[key]

	x.ids[key] = id
	x.keys = append(x.keys, key)
	x.up = append(x.up, nil)
	x.ready = append(x.ready, false)
	x.ran = append(x.ran, ok && ruleRanThisBuild(rule, x.snap.Iteration))
	x.mark = append(x.mark, 0)

	return id
}

func (x *upstreamIndex) upstream(id int32) []int32 {
	if x.ready[id] {
		return x.up[id]
	}

	deps := directCommandDeps(x.snap, x.keys[id], map[string]struct{}{x.keys[id]: {}})
	up := make([]int32, 0, len(deps))
	for _, dep := range deps {
		up = append(up, x.id(dep))
	}

	x.up[id], x.ready[id] = up, true

	return up
}

// directCommandDeps walks `cmdKey`'s declared upstream dep set once: each dep
// is either a Node (step through to its producers) or a Command (collect). We
// never emit `cmdKey` itself, and the shared `visited` set stops a diamond
// from double-counting a shared ancestor. A Command reached through two
// different Node intermediates (e.g. a `.o` and a `.d` both produced by the
// same clang invocation) is emitted once.
func directCommandDeps(snap Snapshot, cmdKey string, visited map[string]struct{}) []string {
	nodeDeps := snap.Deps[cmdKey]
	if len(nodeDeps) == 0 {
		return nil
	}

	localSeen := make(map[string]struct{}, len(nodeDeps))
	out := make([]string, 0, len(nodeDeps))

	emit := func(cmd string) {
		if _, seen := visited[cmd]; seen {
			return
		}

		if _, seen := localSeen[cmd]; seen {
			return
		}

		localSeen[cmd] = struct{}{}
		out = append(out, cmd)
	}

	for _, dep := range nodeDeps {
		switch {
		case isCommandKey(dep):
			emit(dep)
		case isNodeKey(dep):
			for _, producer := range snap.Deps[dep] {
				if !isCommandKey(producer) {
					continue
				}

				emit(producer)
			}
		}
	}

	return out
}

// ruleRanThisBuild mirrors reasonForRule's ran-this-build check without
// building a ReasonBucket. Iteration == 0 means the snapshot had no info row
// (test fixtures); in that mode we have no signal to attribute upstream causes
// against and conservatively treat no rule as ran-this-build.
func ruleRanThisBuild(rule RuleResult, iteration int64) bool {
	if iteration == 0 {
		return false
	}

	return rule.Iteration == iteration
}

func isCommandKey(k string) bool { return len(k) > 0 && k[0] == rulePrefixCommand }
func isNodeKey(k string) bool    { return len(k) > 0 && k[0] == rulePrefixNode }
