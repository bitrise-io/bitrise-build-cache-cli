package analyzersidecar

import (
	"regexp"
	"slices"
	"strings"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

const redactedValue = "[REDACTED]"

// sensitiveKeySubstrings mark a key as secret when it contains one, case-insensitively and with - read as _.
var sensitiveKeySubstrings = []string{ //nolint:gochecknoglobals
	"TOKEN",
	"SECRET",
	"PASSWORD",
	"PASSWD",
	"API_KEY",
	"APIKEY",
	"PRIVATE_KEY",
	"OAUTH",
	"CREDENTIAL",
}

// secretEnvKeyList matches sensitiveKeySubstrings but holds env names, not their values.
const secretEnvKeyList = "BITRISE_SECRET_ENV_KEY_LIST"

var keyValueInText = regexp.MustCompile(`[^\s=]+=\S+`)

// urlUserinfo matches the whole userinfo, as a token can be the username alone; a ;key= segment ends it.
var urlUserinfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^\s/?#;]+(?:;[^\s/?#;=]*)*@`)

// keyValueRedactor masks secret-keyed KEY=VALUE values and URL userinfo in Task.Args and Task.Errors of a copy of the Report.
type keyValueRedactor struct{}

func (keyValueRedactor) Redact(rep buildanalyzer.Report) buildanalyzer.Report {
	rep.Tasks = slices.Clone(rep.Tasks)
	for i := range rep.Tasks {
		task := &rep.Tasks[i]
		task.Args = redactEach(task.Args, redactArg)
		task.Errors = redactEach(task.Errors, redactText)
	}

	return rep
}

func redactEach(values []string, redact func(string) string) []string {
	if values == nil {
		return nil
	}

	out := make([]string, len(values))
	for i, v := range values {
		out[i] = redact(v)
	}

	return out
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
