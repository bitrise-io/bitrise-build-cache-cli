//go:build unit

package buildanalyzer

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/prefixmap"
)

func TestNormalizePaths_RewritesDiagnosticsAndOutput(t *testing.T) {
	roots := prefixmap.Roots{Home: "/Users/x", ProjectDir: "/Users/x/app", DerivedDataPath: "/Users/x/dd"}
	diagnostics := []Diagnostic{
		{Severity: DiagnosticError, Message: "cannot find /Users/x/app/B.swift in /Users/x/dd/Build", File: "/Users/x/app/A.swift", Line: 2},
		{Severity: DiagnosticWarning, Message: "deprecated", File: "/Users/x/.cache/C.swift"},
	}
	report := Report{Tasks: []Task{{Key: "SwiftCompile A", Failed: true, Diagnostics: diagnostics, Output: "/Users/x/app/A.swift:2:1: error\n"}}}

	report.NormalizePaths(roots)

	assert.Equal(t, []Diagnostic{
		{Severity: DiagnosticError, Message: "cannot find /^src/B.swift in /^dd/Build", File: "/^src/A.swift", Line: 2},
		{Severity: DiagnosticWarning, Message: "deprecated", File: "/^home/.cache/C.swift"},
	}, report.Tasks[0].Diagnostics)
	assert.Equal(t, "/^src/A.swift:2:1: error\n", report.Tasks[0].Output)
	assert.Equal(t, "/Users/x/app/A.swift", diagnostics[0].File, "the caller's diagnostics are not rewritten in place")
}

func TestNormalizePaths_RewritesEveryPath(t *testing.T) {
	roots := prefixmap.Roots{Home: "/Users/x", ProjectDir: "/Users/x/app", DerivedDataPath: "/Users/x/dd"}
	compile := "CompileC /Users/x/dd/a.o /Users/x/app/a.c normal arm64 c com.apple.compilers.llvm.clang.1_0.compiler (in target 'App' from project 'App')"
	link := "Ld /Users/x/dd/Products/App normal (in target 'App' from project 'App')"
	shared := []string{"/Users/x/app/a.c", "/Applications/Xcode.app/Contents/Developer/SDKs/iPhoneOS.sdk/usr/include/stdio.h"}
	report := Report{
		Build: BuildMeta{Title: "Build App", Command: "build -project /Users/x/app/App.xcodeproj", DerivedDataPath: "/Users/x/dd"},
		Tasks: []Task{
			{
				Key:         compile,
				ManifestKey: "P0:target-App-x:Debug:CompileC /Users/x/dd/a.o /Users/x/app/a.c normal arm64 c com.apple.compilers.llvm.clang.1_0.compiler",
				Inputs:      shared,
				Outputs:     []string{"/Users/x/dd/a.o", "<target-App-x--begin-compiling>"},
				Args:        []string{"clang", "-I/Users/x/dd/include", "-I/Users/x/.private", "-isysroot", "/Applications/Xcode.app/Contents/Developer/SDKs/iPhoneOS.sdk", "/Users/x/app/a.c"},
			},
			{Key: link, Inputs: []string{"/Users/x/dd/a.o", "<Linked Binary /Users/x/dd/Products/App>"}, ChangeCauseKeys: []string{compile}},
		},
		Dependencies:  []Dependency{{From: compile, To: link}},
		RootCauseKeys: []string{compile},
		InputFiles:    []InputFile{{Path: "/Users/x/app/a.c", Readers: 1}},
	}

	report.NormalizePaths(roots)

	compileKey := "CompileC /^dd/a.o /^src/a.c normal arm64 c com.apple.compilers.llvm.clang.1_0.compiler (in target 'App' from project 'App')"
	linkKey := "Ld /^dd/Products/App normal (in target 'App' from project 'App')"
	compileTask, linkTask := report.Tasks[0], report.Tasks[1]
	assert.Equal(t, compileKey, compileTask.Key)
	assert.Equal(t, "P0:target-App-x:Debug:CompileC /^dd/a.o /^src/a.c normal arm64 c com.apple.compilers.llvm.clang.1_0.compiler", compileTask.ManifestKey)
	assert.Equal(t, []string{"/^src/a.c", "/^xcode/SDKs/iPhoneOS.sdk/usr/include/stdio.h"}, compileTask.Inputs)
	assert.Equal(t, []string{"/^dd/a.o", "<target-App-x--begin-compiling>"}, compileTask.Outputs)
	assert.Equal(t, []string{"clang", "-I/^dd/include", "-I/^home/.private", "-isysroot", "/^xcode/SDKs/iPhoneOS.sdk", "/^src/a.c"}, compileTask.Args)
	assert.Equal(t, []string{"/^dd/a.o", "<Linked Binary /^dd/Products/App>"}, linkTask.Inputs)
	assert.Equal(t, linkKey, linkTask.Key)
	assert.Equal(t, []string{compileKey}, linkTask.ChangeCauseKeys)
	assert.Equal(t, []Dependency{{From: compileKey, To: linkKey}}, report.Dependencies)
	assert.Equal(t, []string{compileKey}, report.RootCauseKeys)
	assert.Equal(t, []InputFile{{Path: "/^src/a.c", Readers: 1}}, report.InputFiles)
	assert.Equal(t, "build -project /^src/App.xcodeproj", report.Build.Command)
	assert.Equal(t, "/^home/dd", report.Build.DerivedDataPath, "the other roots map the DerivedData itself")
	assert.Equal(t, "/Users/x/app/a.c", shared[0], "a manifest's lists are not rewritten in place")

	body, err := json.Marshal(report)
	require.NoError(t, err)
	assert.NotContains(t, string(body), "/Users/")
}

func TestNormalizePaths_KeepsOneKeySpace(t *testing.T) {
	roots := prefixmap.Roots{ProjectDir: "/src", DerivedDataPath: "/tmp/dd"}
	// Each pair reads the same once normalized: the ld pair's manifest keys too.
	compileTmp, compilePrivate := "CompileC /tmp/dd/a.o /src/a.c", "CompileC /private/tmp/dd/a.o /src/a.c"
	ldTmp, ldPrivate := "Ld /tmp/dd/App", "Ld /private/tmp/dd/App"
	statCache := "ClangStatCache /tmp/dd/x"
	report := Report{
		Tasks: []Task{
			{Key: compileTmp, ManifestKey: "P0:x:" + compileTmp},
			{Key: compilePrivate, ManifestKey: "P0:y:" + compilePrivate},
			{Key: ldTmp, ManifestKey: "P0:z:" + ldTmp, ChangeCauseKeys: []string{compileTmp}},
			{Key: ldPrivate, ManifestKey: "P0:z:" + ldPrivate, ChangeCauseKeys: []string{compilePrivate}},
			{Key: statCache},
			{Key: statCache},
			{Key: "ClangStatCache /private/tmp/dd/x"},
		},
		Dependencies:  []Dependency{{From: compileTmp, To: ldTmp}, {From: compilePrivate, To: ldPrivate}},
		RootCauseKeys: []string{compilePrivate, compileTmp, "ClangStatCache /private/tmp/dd/x"},
	}

	report.NormalizePaths(roots)

	keys := make([]string, 0, len(report.Tasks))
	for _, task := range report.Tasks {
		keys = append(keys, task.Key)
	}
	assert.Equal(t, []string{
		"P0:x:CompileC /^dd/a.o /^src/a.c",
		"P0:y:CompileC /^dd/a.o /^src/a.c",
		"P0:z:Ld /^dd/App #2",
		"P0:z:Ld /^dd/App #1",
		"ClangStatCache /^dd/x",
		"ClangStatCache /^dd/x",
		"ClangStatCache /^dd/x #1",
	}, keys, "a #n follows the keys' order before: /private/tmp sorts first")
	assert.Equal(t, []Dependency{
		{From: "P0:x:CompileC /^dd/a.o /^src/a.c", To: "P0:z:Ld /^dd/App #2"},
		{From: "P0:y:CompileC /^dd/a.o /^src/a.c", To: "P0:z:Ld /^dd/App #1"},
	}, report.Dependencies)
	assert.Equal(t, []string{"P0:x:CompileC /^dd/a.o /^src/a.c"}, report.Tasks[2].ChangeCauseKeys)
	assert.Equal(t, []string{"P0:y:CompileC /^dd/a.o /^src/a.c"}, report.Tasks[3].ChangeCauseKeys)

	assertOneKeySpace(t, report)
}

// assertOneKeySpace checks that every edge end and cause key names exactly one task.
func assertOneKeySpace(t *testing.T, report Report) {
	t.Helper()

	tasksByKey := map[string]int{}
	for _, task := range report.Tasks {
		tasksByKey[task.Key]++
	}

	referenced := slices.Clone(report.RootCauseKeys)
	for _, dep := range report.Dependencies {
		referenced = append(referenced, dep.From, dep.To)
	}
	for _, task := range report.Tasks {
		referenced = append(referenced, task.ChangeCauseKeys...)
	}

	for _, key := range referenced {
		assert.Equal(t, 1, tasksByKey[key], "%q names one task", key)
	}
}

func TestNormalizePaths_CutsTheCauseListAgainFromTheRenamedKeys(t *testing.T) {
	// Before, every /Users/x/app key sorts first; after, every /^dd one.
	roots := prefixmap.Roots{ProjectDir: "/Users/x/app", DerivedDataPath: "/Users/x/zdd"}
	var causes []string
	for _, dir := range []string{"app", "zdd"} {
		for i := range 8 {
			causes = append(causes, fmt.Sprintf("Copy /Users/x/%s/%d", dir, i))
		}
	}
	report := ranTasks(append([]string{"Link"}, causes...)...)
	snap := builddb.Snapshot{Iteration: 2, Rules: rules(2, 2, "CLink"), Deps: map[string][]string{}}
	for i, cause := range causes {
		output := fmt.Sprintf("N/out/%d", i)
		snap.Rules = merge(snap.Rules, rules(2, 2, "C"+cause, output))
		snap.Deps[output] = []string{"C" + cause}
		snap.Deps["CLink"] = append(snap.Deps["CLink"], output)
	}
	require.NoError(t, Classify(t.Context(), report, snap))
	decoded := Report{Tasks: slices.Clone(report.Tasks)}
	decoded.Tasks[0].allCauseKeys = nil
	require.Equal(t, causes[:10], report.Tasks[0].ChangeCauseKeys)

	report.NormalizePaths(roots)
	decoded.NormalizePaths(roots)

	link := report.Tasks[0]
	assert.Equal(t, []string{
		"Copy /^dd/0", "Copy /^dd/1", "Copy /^dd/2", "Copy /^dd/3", "Copy /^dd/4", "Copy /^dd/5", "Copy /^dd/6", "Copy /^dd/7",
		"Copy /^src/0", "Copy /^src/1",
	}, link.ChangeCauseKeys)
	assert.True(t, link.ChangeCauseKeysTruncated)
	assert.Equal(t, []string{
		"Copy /^dd/0", "Copy /^dd/1",
		"Copy /^src/0", "Copy /^src/1", "Copy /^src/2", "Copy /^src/3", "Copy /^src/4", "Copy /^src/5", "Copy /^src/6", "Copy /^src/7",
	}, decoded.Tasks[0].ChangeCauseKeys, "a decoded report re-sorts the 10 it has")
	assertOneKeySpace(t, *report)
}

func TestNormalizePaths_MergesOneFilesTwoSpellings(t *testing.T) {
	report := Report{InputFiles: []InputFile{
		{Path: "/private/tmp/dd/a.h", Size: 1, Readers: 1},
		{Path: "/private/tmp/dd/b.h", Readers: 1},
		{Path: "/tmp/dd/a.h", Size: 2, Readers: 2},
	}}

	report.NormalizePaths(prefixmap.Roots{DerivedDataPath: "/tmp/dd"})

	assert.Equal(t, []InputFile{
		{Path: "/^dd/a.h", Size: 1, Readers: 3},
		{Path: "/^dd/b.h", Readers: 1},
	}, report.InputFiles)
}
