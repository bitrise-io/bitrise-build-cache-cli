package buildrequest

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Info holds the raw build-request.json fields the wrapperless classifier reads.
// `qos` is "default" for IDE dark builds, "prepareForIndexing"/"utility" for
// the indexer, absent for the main build. `SchemeCommand` is the scheme action
// the request was issued for ("launch", "test", "archive", ...).
// `RunStaticAnalyzer` is the synthesized RUN_CLANG_STATIC_ANALYZER override
// `xcodebuild analyze` injects into an otherwise plain build request.
type Info struct {
	Action            string
	QoS               string
	Command           string
	SchemeCommand     string
	RunStaticAnalyzer string
}

// ErrNotFound is returned when the xcbuilddata dir holds no build-request.json.
var ErrNotFound = errors.New("build-request.json not found")

// Load reads <xcbuildDataDir>/build-request.json.
//
// The JSON has evolved across Xcode versions; several jq-equivalent paths are
// probed per field (.parameters.action, .action, .buildRequest.action, ...).
// Soft-fail: a missing file maps to ErrNotFound; a parse failure maps to the
// decode error. Callers decide whether to warn or Debug.
func Load(xcbuildDataDir string) (Info, error) {
	if xcbuildDataDir == "" {
		return Info{}, errors.New("load build-request: empty xcbuilddata dir")
	}

	path := filepath.Join(xcbuildDataDir, "build-request.json")

	body, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Info{}, ErrNotFound
		}

		return Info{}, fmt.Errorf("read build-request %s: %w", path, err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return Info{}, fmt.Errorf("decode build-request %s: %w", path, err)
	}

	info := Info{
		Action:            pickStringPath(raw, []string{"parameters.action", "action", "buildRequest.action"}),
		QoS:               pickStringPath(raw, []string{"parameters.qos", "qos", "buildRequest.qos"}),
		Command:           pickStringPath(raw, []string{"parameters.command", "command", "buildRequest.command"}),
		SchemeCommand:     pickStringPath(raw, []string{"schemeCommand"}),
		RunStaticAnalyzer: pickStringPath(raw, []string{"parameters.overrides.synthesized.table.RUN_CLANG_STATIC_ANALYZER"}),
	}

	return info, nil
}

// pickStringPath walks dotted paths through nested JSON objects and returns
// the first non-empty string value. Caller passes paths in priority order.
func pickStringPath(root map[string]json.RawMessage, candidates []string) string {
	for _, path := range candidates {
		if v := traversePath(root, path); v != "" {
			return v
		}
	}

	return ""
}

func traversePath(root map[string]json.RawMessage, dotted string) string {
	parts := splitDotted(dotted)
	if len(parts) == 0 {
		return ""
	}

	current := root
	for i, key := range parts {
		raw, ok := current[key]
		if !ok {
			return ""
		}

		if i == len(parts)-1 {
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return ""
			}

			return s
		}

		var next map[string]json.RawMessage
		if err := json.Unmarshal(raw, &next); err != nil {
			return ""
		}

		current = next
	}

	return ""
}

func splitDotted(s string) []string {
	if s == "" {
		return nil
	}

	out := make([]string, 0, 2)
	start := 0
	for i := range len(s) {
		if s[i] == '.' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])

	return out
}
