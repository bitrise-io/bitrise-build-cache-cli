package analyzerupload

import (
	"net/url"
	"strings"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/prefixmap"
)

// homeForms spells home raw and percent-encoded, as a file:// URL carries it; nil when home is relative or /.
func homeForms(home string) []string {
	home = prefixmap.CleanRoot(home)
	if home == "" {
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
		if end == len(s) || endsHome(s[end]) {
			b.WriteString(replacement)
		} else {
			b.WriteString(old)
		}
		s = s[end:]
	}
	b.WriteString(s)

	return b.String()
}

// endsHome adds a URI's query, query parameter and fragment to the path ends, which no macOS short name contains.
func endsHome(c byte) bool { return c == '?' || c == '#' || c == '&' || prefixmap.EndsTextComponent(c) }
