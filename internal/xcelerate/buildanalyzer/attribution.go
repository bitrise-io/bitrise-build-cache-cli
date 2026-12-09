package buildanalyzer

import (
	"maps"
	"sort"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb"
)

// keyListLimit caps a task's ChangeCauseKeys.
const keyListLimit = 10

type attribution struct {
	upstream int
	// causes is every cause key, sorted.
	causes []string
}

// causeIndex attributes ran Commands over int ids, resolving each rule's nearest changed Commands once.
type causeIndex struct {
	snap     builddb.Snapshot
	taskKeys map[string]string
	ids      map[string]int32
	keys     []string
	changed  []bool
	nearest  [][]int32
	ready    []bool

	// Separate marks: the upstream and naming walks resolve nearest while they run.
	mark, nearMark []uint32
	gen, nearGen   uint32
	stack, near    []int32

	// byRule is per rule key: a swift driver's rule backs every one of its sub-events.
	byRule map[string]attribution
	// unrepresentedRoots are the manifest keys of the named roots no task represents.
	unrepresentedRoots map[string]struct{}
}

func newCauseIndex(snap builddb.Snapshot, taskKeys map[string]string) *causeIndex {
	return &causeIndex{
		snap:               snap,
		taskKeys:           taskKeys,
		ids:                make(map[string]int32, len(snap.Deps)),
		byRule:             map[string]attribution{},
		unrepresentedRoots: map[string]struct{}{},
	}
}

func (x *causeIndex) attribute(ruleKey string) attribution {
	if a, ok := x.byRule[ruleKey]; ok {
		return a
	}

	id := x.id(ruleKey)
	a := attribution{upstream: x.upstreamCount(id), causes: x.causeKeys(id)}
	x.byRule[ruleKey] = a

	return a
}

func (x *causeIndex) id(key string) int32 {
	if id, ok := x.ids[key]; ok {
		return id
	}

	id := int32(len(x.keys)) //nolint:gosec // bounded by the build.db rule count
	rule, ok := x.snap.Rules[key]

	x.ids[key] = id
	x.keys = append(x.keys, key)
	// computed_at moves only when the value changes (BuildEngine.cpp).
	x.changed = append(x.changed, ok && rule.ComputedAt == x.snap.Iteration)
	x.nearest = append(x.nearest, nil)
	x.ready = append(x.ready, false)
	x.mark = append(x.mark, 0)
	x.nearMark = append(x.nearMark, 0)

	return id
}

// nearestCauses walks from a rule through its changed inputs, stopping at each changed Command.
func (x *causeIndex) nearestCauses(start int32) []int32 {
	if x.ready[start] {
		return x.nearest[start]
	}

	x.nearGen++
	x.nearMark[start] = x.nearGen
	x.near = append(x.near[:0], start)

	var causes []int32
	for len(x.near) > 0 {
		current := x.near[len(x.near)-1]
		x.near = x.near[:len(x.near)-1]

		for _, key := range x.snap.Deps[x.keys[current]] {
			dep := x.id(key)
			if x.nearMark[dep] == x.nearGen || !x.changed[dep] {
				continue
			}

			x.nearMark[dep] = x.nearGen
			if builddb.IsCommandKey(key) {
				causes = append(causes, dep)

				continue
			}

			x.near = append(x.near, dep)
		}
	}

	x.nearest[start], x.ready[start] = causes, true

	return causes
}

func (x *causeIndex) upstreamCount(start int32) int {
	x.gen++
	x.mark[start] = x.gen
	x.stack = append(x.stack[:0], start)

	count := 0
	for len(x.stack) > 0 {
		current := x.stack[len(x.stack)-1]
		x.stack = x.stack[:len(x.stack)-1]

		for _, dep := range x.nearestCauses(current) {
			if x.mark[dep] == x.gen {
				continue
			}

			x.mark[dep] = x.gen
			count++
			x.stack = append(x.stack, dep)
		}
	}

	return count
}

// causeKeys names id's causes: a Task.Key for a Command a task represents, else its manifest key.
func (x *causeIndex) causeKeys(id int32) []string {
	// A report not joined in this process can't tell represented Commands apart.
	if x.taskKeys == nil {
		return nil
	}

	named := x.namedCauses(id)
	if len(named) == 0 {
		return nil
	}

	keys := make([]string, 0, len(named))
	for _, dep := range named {
		manifestKey := builddb.ManifestKey(x.keys[dep])
		if key, ok := x.taskKeys[manifestKey]; ok {
			keys = append(keys, key)

			continue
		}

		keys = append(keys, manifestKey)
		if len(x.nearestCauses(dep)) == 0 {
			x.unrepresentedRoots[manifestKey] = struct{}{}
		}
	}

	sort.Strings(keys)

	return keys
}

// limitKeys returns the first keyListLimit of sorted keys and whether it cut any.
func limitKeys(keys []string) ([]string, bool) {
	if len(keys) <= keyListLimit {
		return keys, false
	}

	return keys[:keyListLimit], true
}

// namedCauses is start's nearest changed Commands, each one no task represents replaced by the
// nearest beyond it, down to one with no changed Command upstream.
func (x *causeIndex) namedCauses(start int32) []int32 {
	x.gen++
	x.mark[start] = x.gen
	x.stack = x.stack[:0]

	nearest := x.nearestCauses(start)
	for _, dep := range nearest {
		x.mark[dep] = x.gen
		x.stack = append(x.stack, dep)
	}

	var named []int32
	for len(x.stack) > 0 {
		current := x.stack[len(x.stack)-1]
		x.stack = x.stack[:len(x.stack)-1]

		if _, ok := x.taskKeys[builddb.ManifestKey(x.keys[current])]; ok {
			named = append(named, current)

			continue
		}

		upstream := x.nearestCauses(current)
		if len(upstream) == 0 {
			named = append(named, current)

			continue
		}

		for _, dep := range upstream {
			if x.mark[dep] != x.gen {
				x.mark[dep] = x.gen
				x.stack = append(x.stack, dep)
			}
		}
	}

	// Only a cycle of unrepresented Commands names none; the nearest stand in then.
	if len(named) == 0 {
		return nearest
	}

	return named
}

func rootCauseKeys(tasks []Task, taskKeys map[string]string, causes *causeIndex) []string {
	seen := map[string]struct{}{}
	for _, task := range tasks {
		if key, ok := taskKeys[task.ManifestKey]; ok && task.RootCause {
			seen[key] = struct{}{}
		}
	}

	if causes != nil {
		maps.Copy(seen, causes.unrepresentedRoots)
	}

	if len(seen) == 0 {
		return nil
	}

	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	return keys
}
