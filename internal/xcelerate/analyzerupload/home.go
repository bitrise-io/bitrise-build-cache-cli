package analyzerupload

import (
	"net/url"
	"path/filepath"
	"strings"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/prefixmap"
)

// homeForms spells home raw and percent-encoded, as a file:// URL carries it; nil when home names no user dir.
func homeForms(home string) []string {
	if !filepath.IsAbs(home) {
		return nil
	}

	home = filepath.Clean(home)
	if home == "/" {
		return nil
	}

	forms := []string{home}
	if escaped := (&url.URL{Path: home}).EscapedPath(); escaped != home {
		forms = append(forms, escaped)
	}

	return forms
}

func scrubHome(s string, forms []string) string {
	for _, form := range forms {
		s = replaceAtBoundary(s, form, prefixmap.HomeName)
	}

	return s
}

// replaceAtBoundary replaces only an old that ends a path component, so /Users/u leaves /Users/u2 alone.
func replaceAtBoundary(s, old, replacement string) string {
	if !strings.Contains(s, old) {
		return s
	}

	var b strings.Builder
	b.Grow(len(s))

	for {
		i := strings.Index(s, old)
		if i < 0 {
			break
		}

		end := i + len(old)
		b.WriteString(s[:i])
		if end == len(s) || endsComponent(s[end]) {
			b.WriteString(replacement)
		} else {
			b.WriteString(old)
		}
		s = s[end:]
	}
	b.WriteString(s)

	return b.String()
}

func endsComponent(c byte) bool {
	switch c {
	case '/', ' ', '\t', '\n', '\r', '\'', '"', '`', ':', ';', ',', '=', '(', ')', '[', ']', '{', '}', '<', '>', '|':
		return true
	}

	return false
}
