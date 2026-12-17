package analyzerupload

import (
	"bytes"
	"cmp"
	"regexp"
	"slices"
	"strings"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/prefixmap"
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
	values       []string
	secretValues []string
	maskValues   []string
	declared     int
	home         string
}

// NewRedactor also masks the values of the envs EnvSecretKeyList names, and scrubs home unless it is empty, relative or /.
func NewRedactor(envs map[string]string, home string) Redactor {
	var declared []string
	for name := range strings.SplitSeq(envs[EnvSecretKeyList], ",") {
		if v := strings.TrimSpace(envs[strings.TrimSpace(name)]); len(v) >= minSecretValueLen {
			declared = append(declared, v)
		}
	}
	slices.Sort(declared)
	declared = slices.Compact(declared)

	var forms []string
	for _, v := range declared {
		forms = append(forms, newlineForms(v)...)
	}
	values := append(slices.Clone(declared), forms...)
	var maskValues []string
	if slices.ContainsFunc(declared, buildanalyzer.CutCanSplit) {
		maskValues = needles(forms)
	}

	return Redactor{
		values:       values,
		secretValues: needles(values),
		maskValues:   maskValues,
		declared:     len(declared),
		home:         prefixmap.CleanRoot(home),
	}
}

// Redact returns a redacted, read-only copy of rep sharing its unredacted slices; a cut can split a value holding whitespace, so message and output need MaskDeclared as RunOptions.MaskText first.
func (r Redactor) Redact(rep buildanalyzer.Report) buildanalyzer.Report {
	secrets := r.secretValues
	if roots := rep.PathRoots(); roots != (prefixmap.Roots{}) && len(r.values) > 0 {
		secrets = r.needlesUnder(roots.Mapper())
	}

	rep.Build.Title = r.redact(rep.Build.Title, secrets, maskPairsInText)
	rep.Build.Scheme = r.redact(rep.Build.Scheme, secrets, maskPairsInText)
	rep.Build.Command = r.redact(rep.Build.Command, secrets, maskPairsInText)

	rep.Tasks = slices.Clone(rep.Tasks)
	for i := range rep.Tasks {
		r.redactTask(&rep.Tasks[i], secrets)
	}

	return rep
}

// redactTask replaces, never edits, the slices task shares with the caller's Report.
func (r Redactor) redactTask(task *buildanalyzer.Task, secrets []string) {
	if task.Args != nil {
		args := make([]string, len(task.Args))
		for j, arg := range task.Args {
			args[j] = r.redact(arg, secrets, redactArg)
		}
		task.Args = args
	}

	if task.Diagnostics != nil {
		diagnostics := slices.Clone(task.Diagnostics)
		for j := range diagnostics {
			diagnostics[j].Message = r.redact(diagnostics[j].Message, secrets, maskPairsInText)
		}
		task.Diagnostics = diagnostics
	}

	task.Output = r.redact(task.Output, secrets, maskPairsInText)
}

// MaskDeclared masks each declared value holding whitespace that no other declared value overlaps in newline-normalized s, before any cut or path rewrite.
func (r Redactor) MaskDeclared(s string) string {
	if len(r.maskValues) == 0 {
		return s
	}

	// A longer whitespace-free value still blocks a shorter overlap, but is left whole for Redact.
	spans, _ := declaredSpans(s, r.maskValues, redactedValue)
	spans = slices.DeleteFunc(spans, func(sp span) bool { return !buildanalyzer.CutCanSplit(s[sp.start:sp.end]) })
	if len(spans) == 0 {
		return s
	}

	// Masking a scheme would hide the userinfo after it from Redact; its mark becomes [REDACTED] there.
	return replaceSpans(s, mergeSpans(append(spans, userinfoSpans(s)...)))
}

// SecretValueCount is how many distinct declared secret values the Redactor masks.
func (r Redactor) SecretValueCount() int {
	return r.declared
}

// Private — rules

func (r Redactor) redact(s string, secrets []string, rule func(string) string) string {
	s = rule(markSecrets(s, secrets))

	return scrubHome(strings.ReplaceAll(strings.ReplaceAll(s, secretMark, redactedValue), userinfoMark, redactedValue), r.home)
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

	// A declared value masked here, or before the cut, keeps its key sensitive.
	if strings.Contains(key, secretMark) || strings.Contains(key, redactedValue) {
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
func markSecrets(s string, secrets []string) string {
	spans, blanked := declaredSpans(s, secrets, secretMark)
	if len(spans) > 0 {
		spans = append(spans, userinfoSpans(string(blanked))...)
	}

	return replaceSpans(s, mergeSpans(append(spans, userinfoSpans(s)...)))
}

// replaceSpans replaces each of the sorted, disjoint spans with its mark.
func replaceSpans(s string, spans []span) string {
	if len(spans) == 0 {
		return s
	}

	var b strings.Builder
	b.Grow(len(s))
	last := 0
	for _, sp := range spans {
		b.WriteString(s[last:sp.start])
		b.WriteString(sp.mark)
		last = sp.end
	}
	b.WriteString(s[last:])

	return b.String()
}

// declaredSpans finds what masking each declared value in turn, longest first, would mask, and returns s with those bytes blanked to NUL, which no declared value holds.
func declaredSpans(s string, secrets []string, mark string) ([]span, []byte) {
	var spans []span
	var blanked []byte
	for _, needle := range secrets {
		// Text holding no declared value is never copied.
		if blanked == nil {
			if !strings.Contains(s, needle) {
				continue
			}
			blanked = []byte(s)
		}

		b := []byte(needle)
		for pos := 0; ; {
			i := bytes.Index(blanked[pos:], b)
			if i < 0 {
				break
			}

			sp := span{pos + i, pos + i + len(needle), mark}
			clear(blanked[sp.start:sp.end])
			spans = append(spans, sp)
			pos = sp.end
		}
	}

	return spans, blanked
}

// newlineForms is v with its line endings as `\n`, and doubled, in case Xcode stores a printed `\r\n` as `\r\r`.
func newlineForms(v string) []string {
	n := buildanalyzer.NormalizeNewlines(v)
	if !strings.Contains(n, "\n") {
		return []string{n}
	}

	return []string{n, strings.ReplaceAll(n, "\n", "\n\n")}
}

// needlesUnder adds each value as mapper writes it in text, so one NormalizePaths rewrote in an uncut field is still found.
func (r Redactor) needlesUnder(mapper prefixmap.Mapper) []string {
	values := slices.Clone(r.values)
	for _, v := range r.values {
		// A value that is a root alone becomes the root's bare name, which every path under it starts with.
		if n := mapper.NormalizeText(v); n != v && n != mapper.Root(v) && len(n) >= minSecretValueLen {
			values = append(values, n)
		}
	}

	return needles(values)
}

// needles sorts values longest first, so a secret containing another is masked whole.
func needles(values []string) []string {
	values = slices.Clone(values)
	slices.SortFunc(values, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), strings.Compare(a, b)) })

	return slices.Compact(values)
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

// mergeSpans joins overlapping spans in one sweep; a declared value no single userinfo holds keeps the joined span sensitive.
func mergeSpans(spans []span) []span {
	// Userinfo first at a shared start, so it holds a declared value starting there.
	slices.SortFunc(spans, func(a, b span) int { return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(b.mark, a.mark)) })

	merged := spans[:0]
	userinfoEnd := 0
	for _, sp := range spans {
		switch {
		case sp.mark == userinfoMark:
			userinfoEnd = max(userinfoEnd, sp.end)
		case sp.end <= userinfoEnd:
			sp.mark = userinfoMark
		}

		if n := len(merged); n > 0 && sp.start < merged[n-1].end {
			last := &merged[n-1]
			last.end = max(last.end, sp.end)
			if sp.mark == secretMark {
				last.mark = secretMark
			}

			continue
		}
		merged = append(merged, sp)
	}

	return merged
}
