// Package analyzerupload redacts a buildanalyzer.Report for upload — see docs/xcode-build-analyzer.md.
package analyzerupload

import (
	"cmp"
	"regexp"
	"slices"
	"strings"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

// EnvSecretKeyList names the envs whose values are secrets.
const EnvSecretKeyList = "BITRISE_SECRET_ENV_KEY_LIST"

const redactedValue = "[REDACTED]"

// secretMark stands in for a masked declared value until the key rules ran, so a key holding one stays sensitive; one rune, so no rule can split it.
const secretMark = "\x00"

// userinfoMark stands in for masked URL userinfo, which keeps no key sensitive.
const userinfoMark = "\x01"

// minSecretValueLen keeps a short secret value like "1" from masking every occurrence of it.
const minSecretValueLen = 4

var sensitiveKeySubstrings = []string{ //nolint:gochecknoglobals
	"TOKEN",
	"SECRET",
	"PASS",
	"API_KEY",
	"APIKEY",
	"PRIVATE_KEY",
	"PRIVATEKEY",
	"AUTH",
	"SESSION",
	"CREDENTIAL",
}

var keyValueInText = regexp.MustCompile(`[^\s=]+=\S+`)

// joinedKey finds a KEY= that ?, #, &, ; or , joins onto a pair, as a URL or -DA=1,B=2 does; its value may be empty or start with a joiner.
var joinedKey = regexp.MustCompile(`[?#&;,]([^?#&;,=\s]+)=`)

// urlUserinfo matches the whole userinfo, as a token can be the username alone.
var urlUserinfo = regexp.MustCompile(`((?i:jdbc:(?:[A-Za-z][A-Za-z0-9+.-]*:)*)?)[A-Za-z][A-Za-z0-9+.-]*://([^\s/?#]+)@`)

// jdbcUserinfo ends at a ;key= segment, which in a JDBC URL is a property, not userinfo.
var jdbcUserinfo = regexp.MustCompile(`^[^\s/?#;]+(?:;[^\s/?#;=]*)*@`)

type redactor interface {
	Redact(rep buildanalyzer.Report) buildanalyzer.Report
}

var _ redactor = Redactor{}

// Redactor masks secrets in, and scrubs the home dir from, a Report's argv and free-text fields.
type Redactor struct {
	secretValues []string
	homes        []string
}

// NewRedactor also masks the values of the envs EnvSecretKeyList names, and scrubs home unless it is empty, relative or /.
func NewRedactor(envs map[string]string, home string) Redactor {
	var values []string
	for name := range strings.SplitSeq(envs[EnvSecretKeyList], ",") {
		if v := strings.TrimSpace(envs[strings.TrimSpace(name)]); len(v) >= minSecretValueLen {
			values = append(values, v)
		}
	}

	// Longest first, so a secret containing another is masked whole.
	slices.SortFunc(values, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), strings.Compare(a, b)) })

	return Redactor{secretValues: slices.Compact(values), homes: homeForms(home)}
}

// Redact returns a redacted copy of rep, leaving rep intact; the copy shares unredacted slices with rep, so treat it as read-only.
func (r Redactor) Redact(rep buildanalyzer.Report) buildanalyzer.Report {
	rep.Build.Title = r.redact(rep.Build.Title, maskPairsInText)
	rep.Build.Scheme = r.redact(rep.Build.Scheme, maskPairsInText)
	rep.Build.Command = r.redact(rep.Build.Command, maskPairsInText)

	rep.Tasks = slices.Clone(rep.Tasks)
	for i := range rep.Tasks {
		task := &rep.Tasks[i]
		if task.Args == nil {
			continue
		}

		args := make([]string, len(task.Args))
		for j, arg := range task.Args {
			args[j] = r.redact(arg, redactArg)
		}
		task.Args = args
	}

	return rep
}

// Private — rules

func (r Redactor) redact(s string, rule func(string) string) string {
	s = rule(r.markSecrets(s))

	return scrubHome(strings.ReplaceAll(strings.ReplaceAll(s, secretMark, redactedValue), userinfoMark, redactedValue), r.homes)
}

// redactArg masks the VALUE of a leading or joined secret-keyed pair to the end of the argument, spaces included, then redacts the argument as text.
func redactArg(arg string) string {
	if masked, ok := maskPair(arg); ok {
		return maskPairsInText(masked)
	}

	return maskPairsInText(arg)
}

func maskPairsInText(text string) string {
	return keyValueInText.ReplaceAllStringFunc(text, func(pair string) string {
		masked, _ := maskPair(pair)

		return masked
	})
}

func maskPair(pair string) (string, bool) {
	key, value, found := strings.Cut(pair, "=")
	if !found || value == "" {
		return pair, false
	}

	if !sensitiveKey(key) {
		return maskJoinedPair(pair)
	}

	return key + "=" + redactedValue, true
}

func maskJoinedPair(pair string) (string, bool) {
	for _, m := range joinedKey.FindAllStringSubmatchIndex(pair, -1) {
		if sensitiveKey(pair[m[2]:m[3]]) {
			return pair[:m[1]] + redactedValue, true
		}
	}

	return pair, false
}

func sensitiveKey(key string) bool {
	// Contains SECRET, but its value is env names.
	if key == EnvSecretKeyList {
		return false
	}

	if strings.Contains(key, secretMark) {
		return true
	}

	upper := strings.ReplaceAll(strings.ToUpper(key), "-", "_")

	return slices.ContainsFunc(sensitiveKeySubstrings, func(s string) bool { return strings.Contains(upper, s) })
}

// Private — marking

type span struct {
	start, end int
	mark       string
}

// markSecrets finds URL userinfo with and without the declared values blanked, so masking one cannot hide the other.
func (r Redactor) markSecrets(s string) string {
	spans := r.declaredSpans(s)
	userinfos := userinfoSpans(s)
	if len(spans) > 0 {
		userinfos = append(userinfos, userinfoSpans(fill(s, spans))...)
	}

	for _, userinfo := range userinfos {
		spans = mergeUserinfo(spans, userinfo)
	}

	if len(spans) == 0 {
		return s
	}

	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.start, b.start) })

	var b strings.Builder
	last := 0
	for _, sp := range spans {
		b.WriteString(s[last:sp.start])
		b.WriteString(sp.mark)
		last = sp.end
	}
	b.WriteString(s[last:])

	return b.String()
}

// declaredSpans finds what masking each declared value in turn, longest first, would mask.
func (r Redactor) declaredSpans(s string) []span {
	var spans []span
	for _, secret := range r.secretValues {
		for pos := 0; ; {
			i := strings.Index(s[pos:], secret)
			if i < 0 {
				break
			}

			sp := span{pos + i, pos + i + len(secret), secretMark}
			if slices.ContainsFunc(spans, sp.overlaps) {
				pos = sp.start + 1

				continue
			}
			spans = append(spans, sp)
			pos = sp.end
		}
	}

	return spans
}

// fill blanks the spans with a byte any part of a URL may hold, so a declared value holding /, ?, # or a space cannot cut a userinfo short.
func fill(s string, spans []span) string {
	b := []byte(s)
	for _, sp := range spans {
		for i := sp.start; i < sp.end; i++ {
			b[i] = 'x'
		}
	}

	return string(b)
}

func userinfoSpans(text string) []span {
	matches := urlUserinfo.FindAllStringSubmatchIndex(text, -1)
	spans := make([]span, 0, len(matches))
	for _, m := range matches {
		start, end := m[4], m[5]
		if m[3] > m[2] {
			n := len(jdbcUserinfo.FindString(text[start:m[1]]))
			if n == 0 {
				continue
			}
			end = start + n - 1
		}
		spans = append(spans, span{start, end, userinfoMark})
	}

	return spans
}

// mergeUserinfo joins the userinfo with the declared values it overlaps; a value reaching outside it keeps the whole sensitive.
func mergeUserinfo(spans []span, userinfo span) []span {
	merged := userinfo
	kept := spans[:0]
	for _, sp := range spans {
		if !sp.overlaps(userinfo) {
			kept = append(kept, sp)

			continue
		}

		merged.start, merged.end = min(merged.start, sp.start), max(merged.end, sp.end)
		if sp.mark == secretMark && (sp.start < userinfo.start || sp.end > userinfo.end) {
			merged.mark = secretMark
		}
	}

	return append(kept, merged)
}

func (sp span) overlaps(other span) bool { return sp.start < other.end && other.start < sp.end }
