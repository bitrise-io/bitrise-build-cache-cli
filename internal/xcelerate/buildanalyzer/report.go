package buildanalyzer

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/activitylog"
)

// ReadReport decompresses a .xcactivitylog and returns a Report with one
// Task per IDEActivityLogCommandInvocationSection found in the log.
func ReadReport(path string) (Report, error) {
	activity, err := activitylog.Read(path)
	if err != nil {
		return Report{}, fmt.Errorf("activity log: %w", err)
	}

	report := Report{Build: BuildMeta{
		Title:                activity.Build.Title,
		StartedAt:            activity.Build.StartedAt,
		FinishedAt:           activity.Build.FinishedAt,
		Duration:             activity.Build.Duration,
		BuildDescriptionHash: activity.Build.DescriptionHash,
	}}
	for _, cmd := range activity.Commands {
		report.Tasks = append(report.Tasks, taskFromCommand(cmd))
	}

	return report, nil
}

// Private — signature grammar

func taskFromCommand(cmd activitylog.Command) Task {
	return Task{
		Key:       cmd.Signature,
		Target:    extractTarget(cmd.Signature),
		Tool:      extractTool(cmd.Signature),
		StartedAt: cmd.StartedAt,
		Duration:  cmd.Duration,
		Ran:       true,
	}
}

// targetFromSignatureRegexp pulls the target name out of signatures shaped
// like `Ld /path/Foo.app/Foo normal (in target 'Foo' from project 'Foo')`.
//
//nolint:gochecknoglobals // compiled once, read-only
var targetFromSignatureRegexp = regexp.MustCompile(`in target '([^']+)'`)

func extractTarget(signature string) string {
	if m := targetFromSignatureRegexp.FindStringSubmatch(signature); m != nil {
		return m[1]
	}

	return ""
}

// extractTool returns the signature's first word (`Ld`, `SwiftCompile`, …).
func extractTool(signature string) string {
	sig := strings.TrimSpace(signature)
	if sig == "" {
		return ""
	}

	if i := strings.IndexAny(sig, " \t"); i > 0 {
		return sig[:i]
	}

	return sig
}
