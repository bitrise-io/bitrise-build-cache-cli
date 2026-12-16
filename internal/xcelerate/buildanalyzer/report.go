package buildanalyzer

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/activitylog"
)

// ReadReport decompresses a .xcactivitylog and returns a Report with one
// Task per IDEActivityLogCommandInvocationSection found in the log.
func ReadReport(path string) (Report, error) {
	report, _, err := readReport(context.Background(), path)

	return report, err
}

func readReport(ctx context.Context, path string) (Report, []error, error) {
	activity, err := activitylog.Read(ctx, path)
	if err != nil {
		return Report{}, nil, fmt.Errorf("read report: %w", err)
	}

	var warnings []error
	if activity.Fallback != nil {
		warnings = append(warnings, fmt.Errorf("read the log flat, without its nesting: %w", activity.Fallback))
	}

	report := Report{Build: BuildMeta{
		Title:                activity.Build.Title,
		StartedAt:            activity.Build.StartedAt,
		FinishedAt:           activity.Build.FinishedAt,
		Duration:             activity.Build.Duration,
		BuildDescriptionHash: activity.Build.DescriptionHash,
		TaskStatusKnown:      activity.StatusKnown,
	}}
	for _, cmd := range activity.Commands {
		task := taskFromCommand(cmd)
		if cmd.LLBuildKey == "" && cmd.Parent != activitylog.NoParent {
			task.scope = report.Tasks[cmd.Parent].scope
		}
		report.Tasks = append(report.Tasks, task)
	}
	addDiagnostics(report.Tasks, activity.Commands)
	addOutputs(report.Tasks, activity.Commands)

	return report, warnings, nil
}

// Private — signature grammar

func taskFromCommand(cmd activitylog.Command) Task {
	return Task{
		Key:        cmd.Signature,
		Target:     extractTarget(cmd.Signature),
		Tool:       extractTool(cmd.Signature),
		StartedAt:  cmd.StartedAt,
		Duration:   cmd.Duration,
		Ran:        true,
		Failed:     cmd.Failed,
		Cancelled:  cmd.Cancelled,
		llbuildKey: cmd.LLBuildKey,
		scope:      keyScope(cmd.LLBuildKey, stripInTargetSuffix(cmd.Signature)),
	}
}

// targetFromSignatureRegexps pull the target name out of a signature's
// `(in target 'Foo' from project 'Foo')` clause, or `(in target 'Foo')` with
// no project; each is anchored on what ends the name, which may hold an
// apostrophe.
//
//nolint:gochecknoglobals // compiled once, read-only
var targetFromSignatureRegexps = []*regexp.Regexp{
	regexp.MustCompile(`in target '(.+?)' from project '`),
	regexp.MustCompile(`in target '(.+?)'\)`),
}

func extractTarget(signature string) string {
	for _, re := range targetFromSignatureRegexps {
		if m := re.FindStringSubmatch(signature); m != nil {
			return m[1]
		}
	}

	return ""
}

// projectFromSignatureRegexp pulls the project name out of a signature's
// closing `from project 'Foo')` clause, which may carry ` at path '…'`.
//
//nolint:gochecknoglobals // compiled once, read-only
var projectFromSignatureRegexp = regexp.MustCompile(`from project '(.+?)'(?: at path '.*')?\)$`)

func extractProject(signature string) string {
	if m := projectFromSignatureRegexp.FindStringSubmatch(signature); m != nil {
		return m[1]
	}

	return ""
}

// extractTool returns the signature's first word (`Ld`, `SwiftCompile`, …),
// without the backslash a log signature escapes the next space with.
func extractTool(signature string) string {
	sig := strings.TrimSpace(signature)
	if i := strings.IndexAny(sig, " \t"); i > 0 {
		sig = sig[:i]
	}

	return strings.TrimSuffix(sig, `\`)
}
