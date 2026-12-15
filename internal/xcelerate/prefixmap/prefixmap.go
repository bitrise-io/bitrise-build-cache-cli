// Package prefixmap names the absolute roots a build's paths sit under by stable virtual names,
// as clang's -fdepscan-prefix-map does in compilation-cache keys.
package prefixmap

import (
	"path/filepath"
	"sort"
	"strings"
)

// VirtualPrefix starts every virtual name.
const VirtualPrefix = "/^"

const (
	ProjectTempDirName = VirtualPrefix + "obj"
	DerivedDataName    = VirtualPrefix + "dd"
	ProjectName        = VirtualPrefix + "src"
	HomeName           = VirtualPrefix + "home"
	XcodeName          = VirtualPrefix + "xcode"
)

// Roots are the absolute paths mapped to virtual names; an empty one maps nothing.
type Roots struct {
	Home            string
	ProjectDir      string
	DerivedDataPath string
	ProjectTempDir  string
}

// Rule maps Abs, and every path under it, to Virtual.
type Rule struct {
	Abs     string
	Virtual string
}

// ClangRules returns a rule per set root, narrowest first by a fixed order: when one root sits
// inside another, the narrower name wins whether clang applies the first matching rule or the longest.
func (r Roots) ClangRules() []Rule {
	all := []Rule{
		{r.ProjectTempDir, ProjectTempDirName},
		{r.DerivedDataPath, DerivedDataName},
		{r.ProjectDir, ProjectName},
		{r.Home, HomeName},
	}

	rules := make([]Rule, 0, len(all))
	for _, rule := range all {
		if rule.Abs != "" {
			rules = append(rules, rule)
		}
	}

	return rules
}

// Mapper rewrites paths by the narrowest of r's rules, of their spellings through macOS's
// /tmp and /var links into /private and as log signatures escape them, and of the Xcode
// developer dir, `<name>.app/Contents/Developer`, which it maps to XcodeName.
func (r Roots) Mapper() Mapper {
	var rules []Rule
	for _, rule := range r.ClangRules() {
		abs := CleanRoot(rule.Abs)
		if abs == "" {
			continue
		}

		spellings := []string{abs}
		if twin := privateTwin(abs); twin != "" {
			spellings = append(spellings, twin)
		}

		for _, spelling := range spellings {
			rules = append(rules, Rule{spelling, rule.Virtual})
			if escaped := escapeAsSignature(spelling); escaped != spelling {
				rules = append(rules, Rule{escaped, rule.Virtual})
			}
		}
	}

	// Stable, so a tie keeps ClangRules' order.
	sort.SliceStable(rules, func(i, j int) bool { return len(rules[i].Abs) > len(rules[j].Abs) })

	return Mapper{rules: rules}
}

// CleanRoot cleans path, or returns "" when it is relative or / and so roots nothing.
func CleanRoot(path string) string {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) || path == "/" {
		return ""
	}

	return path
}

// EndsTextComponent reports whether c ends a path in free text, as NormalizeText reads it.
func EndsTextComponent(c byte) bool { return c == '/' || isTextTerminator(c) }

// Mapper is built by Roots.Mapper.
type Mapper struct {
	rules []Rule
}

// Root returns the virtual name of the narrowest root path is under, "" when none.
func (m Mapper) Root(path string) string {
	virtual, _ := m.match(path, len(path), isSlash)

	return virtual
}

// Normalize replaces path's narrowest root by its virtual name.
func (m Mapper) Normalize(path string) string {
	virtual, n := m.match(path, len(path), isSlash)
	if n == 0 {
		return path
	}

	return virtual + path[n:]
}

// NormalizeText replaces the root of every absolute path in free text: a path starts at a `/`
// outside another path and runs to whitespace or punctuation that rarely sits in a file name.
func (m Mapper) NormalizeText(text string) string {
	if !strings.Contains(text, "/") {
		return text
	}

	var b strings.Builder
	b.Grow(len(text))

	for i := 0; i < len(text); {
		next := strings.IndexByte(text[i:], '/')
		if next < 0 {
			b.WriteString(text[i:])

			break
		}

		b.WriteString(text[i : i+next])
		i += next

		virtual, n := m.match(text[i:], tokenLen(text[i:]), EndsTextComponent)
		b.WriteString(virtual)
		i += n

		rest := tokenLen(text[i:])
		b.WriteString(text[i : i+rest])
		i += rest
	}

	return b.String()
}

// Private — matching

const xcodeDeveloperDir = ".app/Contents/Developer"

// match returns the virtual name and length of the narrowest root s starts with, a root ending
// where s does or at a byte endsComponent accepts; the Xcode developer dir must end within token.
func (m Mapper) match(s string, token int, endsComponent func(byte) bool) (string, int) {
	virtual, n := "", 0
	if end := xcodeDeveloperEnd(s[:token]); end > 0 && (end == len(s) || endsComponent(s[end])) {
		virtual, n = XcodeName, end
	}

	for _, rule := range m.rules {
		if len(rule.Abs) <= n {
			break
		}

		if strings.HasPrefix(s, rule.Abs) && (len(s) == len(rule.Abs) || endsComponent(s[len(rule.Abs)])) {
			return rule.Virtual, len(rule.Abs)
		}
	}

	return virtual, n
}

// xcodeDeveloperEnd returns the end of path's first `<name>.app/Contents/Developer`, 0 when none.
func xcodeDeveloperEnd(path string) int {
	i := strings.Index(path, xcodeDeveloperDir)
	if i <= 0 || path[0] != '/' || path[i-1] == '/' {
		return 0
	}

	return i + len(xcodeDeveloperDir)
}

func isSlash(c byte) bool { return c == '/' }

// tokenLen is how far the path s starts with runs in free text.
func tokenLen(s string) int {
	for i := range len(s) {
		if isTextTerminator(s[i]) {
			return i
		}
	}

	return len(s)
}

func isTextTerminator(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '\'', '"', '`', ':', ';', ',', '=', '(', ')', '[', ']', '{', '}', '<', '>', '|':
		return true
	}

	return false
}

// escapeAsSignature spells path as swift-build's quotedDescription does in log signatures.
func escapeAsSignature(path string) string {
	var b strings.Builder
	for i := range len(path) {
		switch path[i] {
		case ' ', '\t', '\n', '\r', '"', '\'', '\\':
			b.WriteByte('\\')
		}

		b.WriteByte(path[i])
	}

	return b.String()
}

// privateTwin is path's other spelling through macOS's /tmp and /var links into /private, "" when none.
func privateTwin(path string) string {
	if rest, ok := strings.CutPrefix(path, "/private"); ok && underLinkedDir(rest) {
		return rest
	}

	if underLinkedDir(path) {
		return "/private" + path
	}

	return ""
}

func underLinkedDir(path string) bool {
	for _, dir := range []string{"/tmp", "/var"} {
		if path == dir || strings.HasPrefix(path, dir+"/") {
			return true
		}
	}

	return false
}
