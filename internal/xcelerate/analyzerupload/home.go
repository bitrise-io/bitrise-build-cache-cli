package analyzerupload

import (
	"strings"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/prefixmap"
)

// scrubHome replaces home, each byte raw or percent-encoded, where its decoded next byte ends a path component, so /Users/u leaves /Users/u2 alone.
func scrubHome(s, home string) string {
	if home == "" {
		return s
	}

	var b strings.Builder
	last := 0
	for i := 0; i < len(s); i++ {
		n, ok := matchHome(s[i:], home)
		if !ok {
			continue
		}

		b.WriteString(s[last:i])
		b.WriteString(prefixmap.HomeName)
		last = i + n
		i = last - 1
	}

	if last == 0 {
		return s
	}
	b.WriteString(s[last:])

	return b.String()
}

// matchHome reports how many bytes of s spell home up to a component end, trying a raw byte before its escape since '%' can be either.
func matchHome(s, home string) (int, bool) {
	if home == "" {
		return 0, endsHomeAt(s)
	}

	if s != "" && s[0] == home[0] {
		if n, ok := matchHome(s[1:], home[1:]); ok {
			return n + 1, true
		}
	}

	if c, w := decodeByte(s); w > 0 && c == home[0] {
		if n, ok := matchHome(s[w:], home[1:]); ok {
			return n + w, true
		}
	}

	return 0, false
}

func endsHomeAt(s string) bool {
	if s == "" || endsHome(s[0]) {
		return true
	}
	c, w := decodeByte(s)

	return w > 0 && endsHome(c)
}

// decodeByte returns the byte a %XX escape or a + (a space in a form-encoded query value) spells, and its width, 0 for neither.
func decodeByte(s string) (byte, int) {
	switch {
	case s == "":
		return 0, 0
	case s[0] == '+':
		return ' ', 1
	case s[0] == '%' && len(s) >= 3:
		hi, okHi := unhex(s[1])
		lo, okLo := unhex(s[2])
		if okHi && okLo {
			return hi<<4 | lo, 3
		}
	}

	return 0, 0
}

func unhex(c byte) (byte, bool) {
	switch {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10, true
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10, true
	}

	return 0, false
}

// endsHome adds a URI's query, query parameter and fragment to the path ends, which no macOS short name contains.
func endsHome(c byte) bool { return c == '?' || c == '#' || c == '&' || prefixmap.EndsTextComponent(c) }
