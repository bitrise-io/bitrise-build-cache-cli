//go:build unit

package prefixmap_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/prefixmap"
)

func TestClangRules_NarrowestFirstSkippingUnsetRoots(t *testing.T) {
	roots := prefixmap.Roots{Home: "/Users/x", DerivedDataPath: "/Users/x/dd", ProjectTempDir: "/Users/x/ptd"}

	assert.Equal(t, []prefixmap.Rule{
		{Abs: "/Users/x/ptd", Virtual: "/^obj"},
		{Abs: "/Users/x/dd", Virtual: "/^dd"},
		{Abs: "/Users/x", Virtual: "/^home"},
	}, roots.ClangRules())
	assert.Empty(t, prefixmap.Roots{}.ClangRules())
}

func TestNormalize_TheNarrowestRootOnWholeComponents(t *testing.T) {
	m := prefixmap.Roots{
		Home:            "/Users/x",
		ProjectDir:      "/Users/x/dev/app",
		DerivedDataPath: "/Users/x/dev/app/DerivedData/",
		ProjectTempDir:  "relative/ptd",
	}.Mapper()

	for path, want := range map[string]string{
		"/Users/x/dev/app/Sources/a.swift":       "/^src/Sources/a.swift",
		"/Users/x/dev/app":                       "/^src",
		"/Users/x/dev/app/DerivedData/Build/a.o": "/^dd/Build/a.o",
		"/Users/x/dev/app2/a.swift":              "/^home/dev/app2/a.swift",
		"/Users/xy/a":                            "/Users/xy/a",
		"/opt/Users/x/a":                         "/opt/Users/x/a",
		"relative/ptd/a":                         "relative/ptd/a",
	} {
		assert.Equal(t, want, m.Normalize(path), path)
	}
}

func TestNormalize_TheNarrowestRootWhicheverClangRulesListsFirst(t *testing.T) {
	m := prefixmap.Roots{ProjectTempDir: "/w", DerivedDataPath: "/w/dd"}.Mapper()

	assert.Equal(t, "/^dd/a.o", m.Normalize("/w/dd/a.o"))
	assert.Equal(t, "/^obj/a.o", m.Normalize("/w/a.o"))
}

func TestNormalize_ARootsPrivateTwinMatchesToo(t *testing.T) {
	m := prefixmap.Roots{DerivedDataPath: "/tmp/dd", ProjectTempDir: "/private/var/folders/T/ptd"}.Mapper()

	for path, want := range map[string]string{
		"/tmp/dd/a":                  "/^dd/a",
		"/private/tmp/dd/a":          "/^dd/a",
		"/var/folders/T/ptd/a":       "/^obj/a",
		"/private/var/folders/T/ptd": "/^obj",
		"/private/tmpx/dd/a":         "/private/tmpx/dd/a",
	} {
		assert.Equal(t, want, m.Normalize(path), path)
	}
}

func TestNormalize_TheXcodeDeveloperDir(t *testing.T) {
	m := prefixmap.Roots{Home: "/Users/x"}.Mapper()

	for path, want := range map[string]string{
		"/Applications/Xcode-26.2.app/Contents/Developer/Platforms/MacOSX.platform": "/^xcode/Platforms/MacOSX.platform",
		"/Users/x/Applications/Xcode.app/Contents/Developer/usr/bin/swiftc":         "/^xcode/usr/bin/swiftc",
		"/Applications/Xcode.app/Contents/DeveloperTools/a":                         "/Applications/Xcode.app/Contents/DeveloperTools/a",
		"/Applications/.app/Contents/Developer/a":                                   "/Applications/.app/Contents/Developer/a",
	} {
		assert.Equal(t, want, m.Normalize(path), path)
	}
}

func TestNormalize_ARootIsNeverTheFilesystemRoot(t *testing.T) {
	m := prefixmap.Roots{Home: "/", ProjectDir: "/work"}.Mapper()

	assert.Equal(t, "/^src/a", m.Normalize("/work/a"))
	assert.Equal(t, "/etc/hosts", m.Normalize("/etc/hosts"))
}

func TestRoot_NamesTheNarrowestRoot(t *testing.T) {
	m := prefixmap.Roots{Home: "/Users/x", ProjectDir: "/Users/x/app", DerivedDataPath: "/Users/x/app/dd"}.Mapper()

	assert.Equal(t, prefixmap.DerivedDataName, m.Root("/Users/x/app/dd/a.o"))
	assert.Equal(t, prefixmap.ProjectName, m.Root("/Users/x/app/a.swift"))
	assert.Equal(t, prefixmap.HomeName, m.Root("/Users/x/.zshrc"))
	assert.Equal(t, prefixmap.XcodeName, m.Root("/Applications/Xcode.app/Contents/Developer/usr/lib/a.dylib"))
	assert.Empty(t, m.Root("/usr/lib/a.dylib"))
}

func TestNormalizeText_ReplacesEveryPathsRoot(t *testing.T) {
	m := prefixmap.Roots{
		Home:            "/Users/x",
		ProjectDir:      "/Users/x/dev/My App",
		DerivedDataPath: "/Users/x/dd",
		ProjectTempDir:  "/git",
	}.Mapper()

	for text, want := range map[string]string{
		"CompileC /Users/x/dd/a.o /Users/x/dev/My App/a.m normal arm64": "CompileC /^dd/a.o /^src/a.m normal arm64",
		`SwiftCompile normal arm64 /Users/x/dev/My\ App/a.swift`:        "SwiftCompile normal arm64 /^src/a.swift",
		"-I/Users/x/dd/include":                                           "-I/^dd/include",
		"-fdepscan-prefix-map=/Users/x/dd=/^dd":                           "-fdepscan-prefix-map=/^dd=/^dd",
		"/Users/x/dev/My App/a.swift:12:3: error: boom":                   "/^src/a.swift:12:3: error: boom",
		"error: no such file '/Users/x/dd/a.h'":                           "error: no such file '/^dd/a.h'",
		"-sdk /Applications/Xcode.app/Contents/Developer/SDKs/MacOSX.sdk": "-sdk /^xcode/SDKs/MacOSX.sdk",
		"<Linked Binary /Users/x/dd/App>":                                 "<Linked Binary /^dd/App>",
		"/opt/git/a /git/b":                                               "/opt/git/a /^obj/b",
		"/Users/x/dd2/a":                                                  "/^home/dd2/a",
		"https://example.com/Users/x":                                     "https://example.com/Users/x",
		"no paths here":                                                   "no paths here",
		"":                                                                "",
	} {
		assert.Equal(t, want, m.NormalizeText(text), text)
	}
}

func TestNormalizeText_ARootAsLogSignaturesEscapeIt(t *testing.T) {
	m := prefixmap.Roots{
		Home:            "/Users/x",
		ProjectDir:      `/Users/x/Bob's "App" (Dev)`,
		DerivedDataPath: `/Users/x/d\d`,
		ProjectTempDir:  "/tmp/Bob's tmp",
	}.Mapper()

	for text, want := range map[string]string{
		`CompileC /Users/x/Bob\'s\ \"App\"\ (Dev)/a.m normal arm64`: "CompileC /^src/a.m normal arm64",
		`Ld /Users/x/d\\d/App normal`:                               "Ld /^dd/App normal",
		`SwiftCompile /private/tmp/Bob\'s\ tmp/a.swift`:             "SwiftCompile /^obj/a.swift",
		`CompileC /Users/x/Bob\'s\ \"App\"\ (Dev)/a\\b.m`:           `CompileC /^src/a\\b.m`,
		`CompileC /Users/x/Bob\'s\ \"App\"\ (Dev)\\/a.m`:            `CompileC /^home/Bob\'s\ \"App\"\ (Dev)\\/a.m`,
	} {
		assert.Equal(t, want, m.NormalizeText(text), text)
	}

	assert.Equal(t, `/^src/a\b.m`, m.Normalize(`/Users/x/Bob's "App" (Dev)/a\b.m`))
	assert.Equal(t, `/^home/Bob's "App" (Dev)\/a.m`, m.Normalize(`/Users/x/Bob's "App" (Dev)\/a.m`))
	assert.Equal(t, "/^dd/a.o", m.Normalize(`/Users/x/d\d/a.o`))
}
