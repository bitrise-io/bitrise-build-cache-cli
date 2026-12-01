package analyzersidecar

import (
	"cmp"
	"regexp"
	"slices"
	"strings"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

const redactedValue = "[REDACTED]"

var sensitiveKeySubstrings = []string{ //nolint:gochecknoglobals
	"TOKEN",
	"SECRET",
	"PASS",
	"API_KEY",
	"APIKEY",
	"PRIVATE_KEY",
	"AUTH",
	"SESSION",
	"CREDENTIAL",
}

// secretEnvKeyList matches sensitiveKeySubstrings but holds env names, not their values.
const secretEnvKeyList = "BITRISE_SECRET_ENV_KEY_LIST"

// minSecretValueLen keeps a short secret value like "1" from masking every occurrence of it.
const minSecretValueLen = 4

var keyValueInText = regexp.MustCompile(`[^\s=]+=\S+`)

// urlUserinfo matches the whole userinfo, as a token can be the username alone; a ;key= segment ends it.
var urlUserinfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^\s/?#;]+(?:;[^\s/?#;=]*)*@`)

// keyValueRedactor masks declared secret values, secret-keyed KEY=VALUE values and URL userinfo in Task.Args and Task.Errors of a copy of the Report.
type keyValueRedactor struct {
	secretValues []string
}

// newKeyValueRedactor declares the values of the envs named in BITRISE_SECRET_ENV_KEY_LIST as secrets.
func newKeyValueRedactor(envs map[string]string) keyValueRedactor {
	var values []string
	for name := range strings.SplitSeq(envs[secretEnvKeyList], ",") {
		if v := envs[strings.TrimSpace(name)]; len(v) >= minSecretValueLen {
			values = append(values, v)
		}
	}

	// Longest first, so a secret containing another is masked whole.
	slices.SortFunc(values, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), strings.Compare(a, b)) })

	return keyValueRedactor{secretValues: slices.Compact(values)}
}

func (r keyValueRedactor) Redact(rep buildanalyzer.Report) buildanalyzer.Report {
	rep.Tasks = slices.Clone(rep.Tasks)
	for i := range rep.Tasks {
		task := &rep.Tasks[i]
		task.Args = r.redactEach(task.Args, redactArg)
		task.Errors = r.redactEach(task.Errors, redactText)
	}

	return rep
}

func (r keyValueRedactor) redactEach(values []string, redact func(string) string) []string {
	if values == nil {
		return nil
	}

	out := make([]string, len(values))
	for i, v := range values {
		out[i] = redact(r.maskSecretValues(v))
	}

	return out
}

func (r keyValueRedactor) maskSecretValues(text string) string {
	for _, secret := range r.secretValues {
		text = strings.ReplaceAll(text, secret, redactedValue)
	}

	return text
}

// redactArg masks a secret-keyed argument's VALUE in full, spaces included, and redacts any other argument as text.
func redactArg(arg string) string {
	arg = maskURLUserinfo(arg)
	if masked, ok := maskPair(arg); ok {
		return masked
	}

	return redactText(arg)
}

func redactText(text string) string {
	return keyValueInText.ReplaceAllStringFunc(maskURLUserinfo(text), func(pair string) string {
		masked, _ := maskPair(pair)

		return masked
	})
}

// maskURLUserinfo runs before KEY=VALUE masking, which would otherwise keep a URL's userinfo as part of the key.
func maskURLUserinfo(text string) string {
	return urlUserinfo.ReplaceAllString(text, "${1}"+redactedValue+"@")
}

func maskPair(pair string) (string, bool) {
	key, value, found := strings.Cut(pair, "=")
	if !found || value == "" || !sensitiveKey(key) {
		return pair, false
	}

	return key + "=" + redactedValue, true
}

func sensitiveKey(key string) bool {
	if key == secretEnvKeyList {
		return false
	}

	upper := strings.ReplaceAll(strings.ToUpper(key), "-", "_")

	return slices.ContainsFunc(sensitiveKeySubstrings, func(s string) bool { return strings.Contains(upper, s) })
}
