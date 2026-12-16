package buildanalyzer

import (
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/prefixmap"
)

// NormalizePaths replaces the roots of every path in the report by their virtual names, per
// roots.Mapper(). It is the last pass: a manifest key may no longer name its build.db rule. A task
// key that named one task still names one, the cause lists are cut again from the renamed keys, and
// InputFiles rows naming one file by two spellings under one root merge, their readers summed.
// Build.DerivedDataPath is mapped by the other roots.
func (r *Report) NormalizePaths(roots prefixmap.Roots) {
	mapper := roots.Mapper()
	renamed := renameTaskKeys(r.Tasks, mapper)
	rename := func(key string) string {
		if to, ok := renamed[key]; ok {
			return to
		}

		return mapper.NormalizeText(key)
	}

	outside := roots
	outside.DerivedDataPath = ""
	r.Build.DerivedDataPath = outside.Mapper().Normalize(r.Build.DerivedDataPath)
	r.Build.Title = mapper.NormalizeText(r.Build.Title)
	r.Build.Command = mapper.NormalizeText(r.Build.Command)
	for i := range r.Tasks {
		normalizeTask(&r.Tasks[i], mapper, rename)
	}

	r.Dependencies = renameDependencies(r.Dependencies, rename)
	r.RootCauseKeys = renameSorted(r.RootCauseKeys, rename)
	r.InputFiles = normalizeInputFiles(r.InputFiles, mapper)
	r.taskKeys = nil
	r.roots = roots
}

// PathRoots are the roots NormalizePaths mapped, zero before it ran.
func (r Report) PathRoots() prefixmap.Roots { return r.roots }

// Private — path normalization

func normalizeTask(task *Task, mapper prefixmap.Mapper, rename func(string) string) {
	node := func(s string) string {
		if strings.HasPrefix(s, "/") {
			return mapper.Normalize(s)
		}

		return mapper.NormalizeText(s)
	}

	task.Key = rename(task.Key)
	task.ManifestKey = mapper.NormalizeText(task.ManifestKey)
	task.Inputs = mapAll(task.Inputs, node)
	task.Outputs = mapAll(task.Outputs, node)
	task.Args = mapAll(task.Args, mapper.NormalizeText)
	task.llbuildKey, task.scope = "", ""
	task.Output = mapper.NormalizeText(task.Output)
	task.Diagnostics = slices.Clone(task.Diagnostics)
	for i := range task.Diagnostics {
		d := &task.Diagnostics[i]
		d.File = mapper.Normalize(d.File)
		d.Message = mapper.NormalizeText(d.Message)
	}

	all := task.allCauseKeys
	if len(all) < len(task.ChangeCauseKeys) {
		all = task.ChangeCauseKeys
	}

	task.allCauseKeys = renameSorted(all, rename)
	task.ChangeCauseKeys, _ = limitKeys(task.allCauseKeys)
}

// renameTaskKeys maps each key that names one task to a normalized key naming only that task.
func renameTaskKeys(tasks []Task, mapper prefixmap.Mapper) map[string]string {
	named := make(map[string]int, len(tasks))
	for _, task := range tasks {
		named[task.Key]++
	}

	keys := make([]string, len(tasks))
	taken := make(map[string]int, len(tasks))
	for i, task := range tasks {
		keys[i] = mapper.NormalizeText(task.Key)
		taken[keys[i]]++
	}

	var clashing []int
	for i, task := range tasks {
		if named[task.Key] == 1 && taken[keys[i]] > 1 {
			clashing = append(clashing, i)
		}
	}

	slices.SortFunc(clashing, func(a, b int) int { return strings.Compare(tasks[a].Key, tasks[b].Key) })

	retake := func(i int, key string) {
		taken[keys[i]]--
		keys[i] = key
		taken[key]++
	}

	for _, i := range clashing {
		if tasks[i].ManifestKey != "" {
			retake(i, mapper.NormalizeText(tasks[i].ManifestKey))
		}
	}

	var stillClashing []int
	for _, i := range clashing {
		if taken[keys[i]] > 1 {
			stillClashing = append(stillClashing, i)
		}
	}

	for _, i := range stillClashing {
		base := keys[i]
		for n := 1; ; n++ {
			if key := base + " #" + strconv.Itoa(n); taken[key] == 0 {
				retake(i, key)

				break
			}
		}
	}

	renamed := make(map[string]string, len(tasks))
	for i, task := range tasks {
		if named[task.Key] == 1 {
			renamed[task.Key] = keys[i]
		}
	}

	return renamed
}

func mapAll(in []string, f func(string) string) []string {
	if in == nil {
		return nil
	}

	out := make([]string, len(in))
	for i, s := range in {
		out[i] = f(s)
	}

	return out
}

func renameSorted(keys []string, rename func(string) string) []string {
	out := mapAll(keys, rename)
	sort.Strings(out)

	return out
}

func renameDependencies(deps []Dependency, rename func(string) string) []Dependency {
	if deps == nil {
		return nil
	}

	out := make([]Dependency, 0, len(deps))
	seen := make(map[Dependency]struct{}, len(deps))
	for _, dep := range deps {
		dep = Dependency{From: rename(dep.From), To: rename(dep.To)}
		if _, dup := seen[dep]; !dup {
			seen[dep] = struct{}{}
			out = append(out, dep)
		}
	}

	slices.SortFunc(out, func(a, b Dependency) int {
		if c := strings.Compare(a.From, b.From); c != 0 {
			return c
		}

		return strings.Compare(a.To, b.To)
	})

	return out
}

func normalizeInputFiles(files []InputFile, mapper prefixmap.Mapper) []InputFile {
	if files == nil {
		return nil
	}

	out := make([]InputFile, len(files))
	for i, file := range files {
		file.Path = mapper.Normalize(file.Path)
		out[i] = file
	}

	// Stable: of one file's spellings, the first by path stays first.
	slices.SortStableFunc(out, func(a, b InputFile) int { return strings.Compare(a.Path, b.Path) })

	merged := out[:0]
	for _, file := range out {
		if n := len(merged); n > 0 && merged[n-1].Path == file.Path {
			merged[n-1].Readers += file.Readers

			continue
		}

		merged = append(merged, file)
	}

	return merged
}
