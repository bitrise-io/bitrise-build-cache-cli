package buildanalyzer

import (
	"sort"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb"
)

// keyListLimit caps a task's ChangeCauseKeys.
const keyListLimit = 10

const ruleKindCommand = 'C'

func isCommandKey(key string) bool { return key != "" && key[0] == ruleKindCommand }

type attribution struct {
	upstream  int
	causes    []string
	truncated bool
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

	// Separate marks: the upstream walk resolves nearest while it runs.
	mark, nearMark []uint32
	gen, nearGen   uint32
	stack, near    []int32

	// byRule is per rule key: a swift driver's rule backs every one of its sub-events.
	byRule map[string]attribution
}

func newCauseIndex(snap builddb.Snapshot, taskKeys map[string]string) *causeIndex {
	return &causeIndex{snap: snap, taskKeys: taskKeys, ids: make(map[string]int32, len(snap.Deps)), byRule: map[string]attribution{}}
}

func (x *causeIndex) attribute(ruleKey string) attribution {
	if a, ok := x.byRule[ruleKey]; ok {
		return a
	}

	id := x.id(ruleKey)
	a := attribution{upstream: x.upstreamCount(id)}
	a.causes, a.truncated = x.causeKeys(id)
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
			if isCommandKey(key) {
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

func (x *causeIndex) causeKeys(id int32) ([]string, bool) {
	nearest := x.nearestCauses(id)
	manifestKeys := make([]string, len(nearest))
	for i, dep := range nearest {
		manifestKeys[i] = x.keys[dep][1:]
	}

	return taskKeyList(manifestKeys, x.taskKeys)
}

func taskKeyList(manifestKeys []string, taskKeys map[string]string) ([]string, bool) {
	var keys []string
	for _, manifestKey := range manifestKeys {
		if key, ok := taskKeys[manifestKey]; ok {
			keys = append(keys, key)
		}
	}

	sort.Strings(keys)
	if len(keys) <= keyListLimit {
		return keys, false
	}

	return keys[:keyListLimit], true
}

func rootCauseKeys(tasks []Task, taskKeys map[string]string) []string {
	seen := map[string]struct{}{}
	for _, task := range tasks {
		if key, ok := taskKeys[task.ManifestKey]; ok && task.RootCause {
			seen[key] = struct{}{}
		}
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
