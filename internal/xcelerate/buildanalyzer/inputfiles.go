package buildanalyzer

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/buildplan"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/filehash"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/prefixmap"
)

//go:generate moq -stub -out inputfiles_mock_test.go . fileSystem
//go:generate moq -stub -pkg buildanalyzer -out inputfiles_file_mock_test.go ./filehash File:fileMock

// InputFile is a file the build's plan read, with llbuild's stat of it.
type InputFile struct {
	Path    string    `json:"path"`
	Size    uint64    `json:"size,omitempty"`
	ModTime time.Time `json:"modTime,omitzero"`
	// Mode is the stat's st_mode, file type bits included.
	Mode uint64 `json:"mode,omitempty"`
	// SHA256 is the content hash, hex, of a project regular file that still has the stat llbuild
	// recorded; empty when unknown.
	SHA256 string `json:"sha256,omitempty"`
	// Readers counts the plan's Commands that read the file, directly or through a directory tree.
	Readers int `json:"readers"`
	// Missing marks a file the build looked for and did not find; it has no stat.
	Missing bool `json:"missing,omitempty"`
}

// InputFileOptions tune ListInputFiles.
type InputFileOptions struct {
	// Roots classify each file by the narrowest root it is under; only ProjectDir's are hashed.
	Roots prefixmap.Roots
	// Container is the plan's buildplan.Container; its Package.resolved is listed when a project
	// file, though no Command reads it.
	Container string
	// HashBudget bounds the hashing, counted from the ListInputFiles call; zero or less is 5 s.
	HashBudget time.Duration

	files fileSystem
}

// ListInputFiles sets report's InputFiles to the input files the manifest's Commands read in snap,
// directly or through a directory tree; Xcode and toolchain files are left out. The container's
// Package.resolved, when a project file, is a row with no readers. Past 20,000 rows it keeps that
// row, then project files, then derived, then the rest, by path. Project regular files that still
// have llbuild's stat are hashed within opts.HashBudget. A ctx error leaves report untouched.
func ListInputFiles(ctx context.Context, report *Report, snap builddb.Snapshot, manifest buildplan.Manifest, opts InputFileOptions) error {
	if report == nil {
		return nil
	}

	started := time.Now()

	readers, err := planInputs(ctx, snap, manifest)
	if err != nil {
		return err
	}

	mapper := opts.Roots.Mapper()
	rows := inputRows(readers, snap, mapper)
	rows, kept := packageResolved(rows, mapper, report.Build.FinishedAt, opts)
	rows, truncated := capInputRows(rows, kept)

	incomplete, err := hashProjectFiles(ctx, rows, opts, started)
	if err != nil {
		return err
	}

	files := make([]InputFile, len(rows))
	for i, row := range rows {
		files[i] = row.file
	}

	report.InputFiles, report.InputFilesTruncated, report.InputFileHashesIncomplete = files, truncated, incomplete

	return nil
}

// Private — input file listing

const (
	maxInputFiles     = 20_000
	defaultHashBudget = 5 * time.Second
)

// fileSystem is the host's files: the container's Package.resolved is stat-ed, and project files hashed.
type fileSystem interface {
	filehash.FileSystem
}

// fileClass orders the classes by the cap's priority.
type fileClass int

const (
	classProject fileClass = iota
	classDerived
	classOther
	classOmitted
)

type inputRow struct {
	file  InputFile
	class fileClass
	// changedAfterBuild marks a file that may have been written after the build ended, whose content
	// is unknown.
	changedAfterBuild bool
}

// planInputs counts, per input file node, the manifest's Commands that read it.
func planInputs(ctx context.Context, snap builddb.Snapshot, manifest buildplan.Manifest) (map[string]int, error) {
	walk := inputWalk{snap: snap, trees: map[string][]string{}}
	readers := map[string]int{}
	lastReader := map[string]int{}

	command := 0
	for manifestKey := range manifest.Commands {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("list input files: %w", err)
		}

		command++
		for _, dep := range snap.Deps[builddb.CommandKey(manifestKey)] {
			walk.each(dep, func(node string) {
				if lastReader[node] != command {
					lastReader[node] = command
					readers[node]++
				}
			})
		}
	}

	return readers, nil
}

// inputWalk resolves a Command's dependency to the input file nodes it reads.
type inputWalk struct {
	snap  builddb.Snapshot
	trees map[string][]string
}

func (w *inputWalk) each(key string, visit func(string)) {
	switch {
	case w.isInputFile(key):
		visit(key)
	case builddb.IsTreeNodeKey(key):
		for _, node := range w.tree(key) {
			visit(node)
		}
	}
}

// isInputFile is a file node no rule produces: a node with dependencies is a Command's output.
func (w *inputWalk) isInputFile(key string) bool {
	return builddb.IsFileNodeKey(key) && !builddb.IsTreeNodeKey(key) && len(w.snap.Deps[key]) == 0
}

// tree returns the input file nodes under a `<path>/` node, through its signature (S) and
// directory listing (D) rules: each member, and the path's own stat.
func (w *inputWalk) tree(root string) []string {
	if nodes, ok := w.trees[root]; ok {
		return nodes
	}

	var nodes []string
	visited := map[string]struct{}{root: {}}
	stack := []string{root}

	for len(stack) > 0 {
		key := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		for _, dep := range w.snap.Deps[key] {
			if _, seen := visited[dep]; seen {
				continue
			}

			visited[dep] = struct{}{}
			switch {
			case w.isInputFile(dep):
				nodes = append(nodes, dep)
			case builddb.IsDirectoryKey(dep):
				stack = append(stack, dep)
			}
		}
	}

	w.trees[root] = nodes

	return nodes
}

// inputRows leaves out the Xcode and toolchain files and nodes whose value is not an input file's.
func inputRows(readers map[string]int, snap builddb.Snapshot, mapper prefixmap.Mapper) []inputRow {
	rows := make([]inputRow, 0, len(readers))
	for node, count := range readers {
		row := inputRow{file: InputFile{Path: builddb.NodePath(node), Readers: count}}
		if row.class = classifyInput(row.file.Path, mapper); row.class == classOmitted {
			continue
		}

		value := snap.Rules[node].Value
		if info := builddb.DecodeFileInfo(value); info != nil {
			row.file.Mode, row.file.Size, row.file.ModTime = info.Mode, info.Size, info.ModTime
		} else if row.file.Missing = builddb.IsMissingInput(value); !row.file.Missing {
			continue
		}

		rows = append(rows, row)
	}

	return rows
}

// classifyInput takes the narrowest of a file's roots; toolchain files are left out with Xcode's.
func classifyInput(path string, mapper prefixmap.Mapper) fileClass {
	switch root := mapper.Root(path); {
	case root == prefixmap.DerivedDataName || root == prefixmap.ProjectTempDirName:
		return classDerived
	case root == prefixmap.XcodeName || strings.Contains(path+"/", ".xctoolchain/"):
		return classOmitted
	case root == prefixmap.ProjectName:
		return classProject
	default:
		return classOther
	}
}

// packageResolved returns the container's Package.resolved, which pins its Swift packages, as a row
// when it is a project file no Command read. Its stat is the analysis's, so one written after
// finishedAt may pin a later build's packages.
func packageResolved(rows []inputRow, mapper prefixmap.Mapper, finishedAt time.Time, opts InputFileOptions) ([]inputRow, []inputRow) {
	if opts.Container == "" {
		return rows, nil
	}

	path := paths.SwiftPackageResolvedFile(opts.Container)
	if classifyInput(path, mapper) != classProject {
		return rows, nil
	}

	if i := slices.IndexFunc(rows, func(row inputRow) bool { return row.file.Path == path }); i >= 0 {
		read := rows[i]

		return slices.Delete(rows, i, i+1), []inputRow{read}
	}

	info, err := opts.fileSystem().Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 0 {
		return rows, nil
	}

	return rows, []inputRow{{
		class:             classProject,
		changedAfterBuild: finishedAt.IsZero() || info.ModTime().After(finishedAt),
		file: InputFile{
			Path:    path,
			Size:    uint64(info.Size()), //nolint:gosec // checked non-negative
			ModTime: info.ModTime().UTC(),
			Mode:    filehash.ModeRegular | uint64(info.Mode().Perm()),
		},
	}}
}

// hashProjectFiles sets the SHA256 of each project row it can, reporting whether the budget, counted
// from started, ran out first; a ctx error is returned.
func hashProjectFiles(ctx context.Context, rows []inputRow, opts InputFileOptions, started time.Time) (bool, error) {
	var (
		hashed []int
		want   []filehash.Want
	)

	for i, row := range rows {
		if row.class == classProject && !row.changedAfterBuild && filehash.Hashable(row.file.Mode, row.file.Size) {
			hashed = append(hashed, i)
			want = append(want, filehash.Want{Path: row.file.Path, Size: row.file.Size, ModTime: row.file.ModTime})
		}
	}

	budget := opts.HashBudget
	if budget <= 0 {
		budget = defaultHashBudget
	}

	sums, incomplete, err := filehash.HashAll(ctx, opts.fileSystem(), want, started.Add(budget))
	if err != nil {
		return false, fmt.Errorf("list input files: %w", err)
	}

	for j, i := range hashed {
		rows[i].file.SHA256 = sums[j]
	}

	return incomplete, nil
}

func (o InputFileOptions) fileSystem() fileSystem {
	if o.files == nil {
		return filehash.OS{}
	}

	return o.files
}

func capInputRows(rows, kept []inputRow) ([]inputRow, bool) {
	limit := maxInputFiles - len(kept)
	truncated := len(rows) > limit
	if truncated {
		slices.SortFunc(rows, func(a, b inputRow) int {
			return cmp.Or(cmp.Compare(a.class, b.class), strings.Compare(a.file.Path, b.file.Path))
		})
		rows = rows[:limit]
	}

	rows = append(rows, kept...)
	slices.SortFunc(rows, func(a, b inputRow) int { return strings.Compare(a.file.Path, b.file.Path) })

	return rows, truncated
}
