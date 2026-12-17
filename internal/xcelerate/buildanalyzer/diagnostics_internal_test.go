//go:build unit

package buildanalyzer

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/activitylog"
)

func message(severity int, title string) activitylog.Message {
	return activitylog.Message{Severity: severity, Title: title}
}

func diagnose(cmds ...activitylog.Command) []Task {
	tasks := make([]Task, len(cmds))
	for i, cmd := range cmds {
		tasks[i].Failed, tasks[i].Cancelled = cmd.Failed, cmd.Cancelled
	}
	addDiagnostics(tasks, cmds, keepText)
	addOutputs(tasks, cmds, keepText)

	return tasks
}

func TestAddDiagnostics_ErrorsThenWarningsWithoutNotes(t *testing.T) {
	tasks := diagnose(activitylog.Command{Messages: []activitylog.Message{
		message(severityWarning, "w1"),
		message(0, "a note"),
		message(severityError, "e1"),
		{Severity: severityWarning, Title: "w2\r\nnext\rlast", URL: "file:///src/My%20App/A.swift", Line: 3, Column: 7},
		message(3, "a severity past error"),
		{Severity: severityError, Title: "e2", URL: "https://example.com/doc", Line: 1},
	}})

	assert.Equal(t, []Diagnostic{
		{Severity: DiagnosticError, Message: "e1"},
		{Severity: DiagnosticError, Message: "e2", Line: 1},
		{Severity: DiagnosticWarning, Message: "w1"},
		{Severity: DiagnosticWarning, Message: "w2\nnext\nlast", File: "/src/My App/A.swift", Line: 3, Column: 7},
	}, tasks[0].Diagnostics)
	assert.False(t, tasks[0].DiagnosticsTruncated)
}

func TestAddDiagnostics_KeepsATasksFirstErrorsAndWarnings(t *testing.T) {
	msgs := func(severity, n int) []activitylog.Message {
		out := make([]activitylog.Message, n)
		for i := range out {
			out[i] = message(severity, fmt.Sprint(severity, "-", i))
		}

		return out
	}

	tasks := diagnose(
		activitylog.Command{Messages: msgs(severityError, 20)},
		activitylog.Command{Messages: msgs(severityError, 21)},
		activitylog.Command{Messages: append(msgs(severityWarning, 10), msgs(severityError, 15)...)},
	)

	assert.Len(t, tasks[0].Diagnostics, 20)
	assert.False(t, tasks[0].DiagnosticsTruncated)
	assert.Len(t, tasks[1].Diagnostics, 20)
	assert.Equal(t, "2-19", tasks[1].Diagnostics[19].Message)
	assert.True(t, tasks[1].DiagnosticsTruncated)
	require.Len(t, tasks[2].Diagnostics, 20)
	assert.Equal(t, "2-14", tasks[2].Diagnostics[14].Message)
	assert.Equal(t, "1-4", tasks[2].Diagnostics[19].Message)
	assert.True(t, tasks[2].DiagnosticsTruncated)
}

// The report's budget goes to a late task's error before the warnings of the tasks ahead of it.
func TestAddDiagnostics_ErrorsTakeTheReportsBudgetFirst(t *testing.T) {
	warnings := make([]activitylog.Message, maxTaskDiagnostics)
	for i := range warnings {
		warnings[i] = message(severityWarning, "unused")
	}
	cmds := make([]activitylog.Command, maxReportDiagnostics/maxTaskDiagnostics+2)
	for i := range cmds[:len(cmds)-1] {
		cmds[i].Messages = warnings
	}
	cmds[len(cmds)-1].Messages = []activitylog.Message{message(severityError, "late")}

	tasks := diagnose(cmds...)

	last := len(tasks) - 1
	assert.Equal(t, []Diagnostic{{Severity: DiagnosticError, Message: "late"}}, tasks[last].Diagnostics)
	assert.False(t, tasks[last].DiagnosticsTruncated)
	assert.Len(t, tasks[last-2].Diagnostics, maxTaskDiagnostics-1)
	assert.True(t, tasks[last-2].DiagnosticsTruncated)
	assert.Empty(t, tasks[last-1].Diagnostics)
	assert.True(t, tasks[last-1].DiagnosticsTruncated, "a task the budget left without any keeps the mark")

	total := 0
	for _, task := range tasks {
		total += len(task.Diagnostics)
	}
	assert.Equal(t, maxReportDiagnostics, total)
}

func TestCutMessage(t *testing.T) {
	words := strings.Repeat("word ", maxMessageBytes/5+10)
	got := cutMessage(words)
	assert.True(t, strings.HasSuffix(got, " word "+cutMark), "cut back to a whitespace")
	assert.LessOrEqual(t, len(strings.TrimSuffix(got, " "+cutMark)), maxMessageBytes)

	for name, s := range map[string]string{
		"no whitespace":           strings.Repeat("é", maxMessageBytes),
		"only a leading space":    "  " + strings.Repeat("x", maxMessageBytes),
		"whitespace past the cap": strings.Repeat("x", maxMessageBytes+1) + " tail",
	} {
		assert.Equal(t, cutMark, cutMessage(s), "%s: a cut inside a token keeps no text", name)
	}

	short := strings.Repeat("x", maxMessageBytes)
	assert.Equal(t, short, cutMessage(short))
}

func TestCutCanSplit_HoldsWhereTheCutsEnd(t *testing.T) {
	for _, sep := range []string{" ", "\t", "\n", " ", " ", "　", "-", "/", "é"} {
		split := CutCanSplit("a" + sep + "b")

		output, _ := cutOutput(strings.Repeat("a", maxOutputBytes) + sep + "b")
		assert.Equal(t, split, output == "b", "%q: output", sep)
		assert.Equal(t, split, cutMessage("a"+sep+strings.Repeat("b", maxMessageBytes)) != cutMark, "%q: message", sep)
	}
}

func TestAddOutputs(t *testing.T) {
	head := strings.Repeat("early line\r", 500)
	lastLines := "/src/A.swift:1:1: error: boom\r\nlast line\r"
	tasks := diagnose(
		activitylog.Command{Failed: true, Output: head + lastLines},
		activitylog.Command{Cancelled: true, Output: "stopped\r"},
		activitylog.Command{Output: "succeeded\r"},
		activitylog.Command{Failed: true, Output: "short\r\n"},
		activitylog.Command{Failed: true},
	)

	assert.True(t, strings.HasPrefix(tasks[0].Output, "early line\n"), "the tail starts at a line")
	assert.True(t, strings.HasSuffix(tasks[0].Output, "/src/A.swift:1:1: error: boom\nlast line\n"))
	assert.LessOrEqual(t, len(tasks[0].Output), maxOutputBytes)
	assert.NotContains(t, tasks[0].Output, "\r")
	assert.True(t, tasks[0].OutputTruncated)
	assert.Empty(t, tasks[1].Output, "a cancelled task carries no output")
	assert.Empty(t, tasks[2].Output)
	assert.Equal(t, "short\n", tasks[3].Output)
	assert.False(t, tasks[3].OutputTruncated)
	assert.Empty(t, tasks[4].Output)
	assert.False(t, tasks[4].OutputTruncated)
}

func TestCutOutput_OneLongLine(t *testing.T) {
	words := strings.Repeat("token ", 5*1024/6)
	got, cut := cutOutput(words)
	assert.True(t, cut)
	assert.True(t, strings.HasPrefix(got, "token "), "the tail starts past a whitespace")

	runes := strings.Repeat("é", 5*1024/2) + " x"
	got, cut = cutOutput(runes)
	assert.True(t, cut)
	assert.True(t, utf8.ValidString(got), "the tail starts at a rune")
	assert.Equal(t, "x", got)

	for name, s := range map[string]string{
		"no whitespace":                strings.Repeat("é", 5*1024/2),
		"only a trailing newline":      "+ echo\n" + strings.Repeat("A", 5*1024) + "\n",
		"whitespace before the window": "token= " + strings.Repeat("A", 5*1024),
		"a line one byte too long":     "early\nZ" + strings.Repeat("A", maxOutputBytes-1) + "\n",
	} {
		got, cut = cutOutput(s)
		assert.True(t, cut, name)
		assert.Empty(t, got, "%s: a cut inside a token keeps no text", name)
		assert.LessOrEqual(t, len(got), maxOutputBytes, name)
	}
}

func TestCutOutput_KeepsWhatStartsAtTheWindowsFirstByte(t *testing.T) {
	errorLine := "/src/A.swift:15:22: error: cannot convert value of type 'String' to specified type 'Int'\n"
	lines := errorLine + strings.Repeat("x", maxOutputBytes-len(errorLine)-1) + "\n"
	for name, tc := range map[string]struct{ before, window string }{
		"a line":                    {"early line\n", lines},
		"a last line that fills it": {"early line\n", strings.Repeat("A", maxOutputBytes-1) + "\n"},
		"a token after a space":     {"early ", strings.Repeat("A", maxOutputBytes)},
	} {
		require.Len(t, tc.window, maxOutputBytes, name)
		got, cut := cutOutput(tc.before + tc.window)
		assert.True(t, cut, name)
		assert.Equal(t, tc.window, got, name)
	}
}

func TestAddOutputs_DropsATrailingFrontendCommand(t *testing.T) {
	errorAndExcerpt := "/src/File07.swift:15:22: error: cannot convert value of type 'String' to specified type 'Int'\r" +
		"15 |     let value: Int = \"not an int\"\r" +
		"   |                      `- error: cannot convert value of type 'String' to specified type 'Int'\r"
	command := "/usr/bin/swift-frontend -frontend -c" + strings.Repeat(" -Xcc -I/src/include", 400) + "\r"
	require.Greater(t, len(command), maxOutputBytes)

	tasks := diagnose(
		activitylog.Command{Failed: true, Output: errorAndExcerpt + "Failed frontend command:\r" + command},
		activitylog.Command{Failed: true, Output: "Failed frontend command:\r" + command},
		activitylog.Command{Failed: true, Output: errorAndExcerpt + "Failed frontend command:\r/usr/bin/swift-frontend -c\r"},
		activitylog.Command{Failed: true, Output: errorAndExcerpt + "Failed frontend command:\r" + command + "\r\n\r"},
	)

	assert.Equal(t, strings.ReplaceAll(errorAndExcerpt, "\r", "\n"), tasks[0].Output)
	assert.True(t, tasks[0].OutputTruncated)
	assert.Empty(t, tasks[1].Output, "a text that is only the block keeps none")
	assert.True(t, tasks[1].OutputTruncated)
	assert.Contains(t, tasks[2].Output, "Failed frontend command:\n", "a text within the cap is kept whole")
	assert.False(t, tasks[2].OutputTruncated)
	assert.Equal(t, tasks[0].Output, tasks[3].Output, "blank lines after the command")
}

func TestCutOutput_KeepsAFrontendCommandThatIsNotTheTrailingBlock(t *testing.T) {
	for name, ending := range map[string]string{
		"no marker":            "last line\n",
		"lines after its line": "Failed frontend command:\n/usr/bin/swift-frontend -c\nlast line\n",
		"not a line start":     "echo Failed frontend command:\n/usr/bin/swift-frontend -c\n",
	} {
		got, cut := cutOutput(strings.Repeat("early line\n", 500) + ending)
		assert.True(t, cut, name)
		assert.True(t, strings.HasPrefix(got, "early line\n"), name)
		assert.True(t, strings.HasSuffix(got, ending), name)
		assert.LessOrEqual(t, len(got), maxOutputBytes, name)
	}
}

func TestAddOutputs_OnlyTheFirstFailedTasks(t *testing.T) {
	cmds := make([]activitylog.Command, maxOutputs+1)
	for i := range cmds {
		cmds[i] = activitylog.Command{Failed: true, Output: fmt.Sprintf("failure %d\r", i)}
	}

	tasks := diagnose(cmds...)

	assert.Equal(t, fmt.Sprintf("failure %d\n", maxOutputs-1), tasks[maxOutputs-1].Output)
	assert.False(t, tasks[maxOutputs-1].OutputTruncated)
	assert.Empty(t, tasks[maxOutputs].Output)
	assert.True(t, tasks[maxOutputs].OutputTruncated)
}

// An Xcode 26 batch's text is only its frontend command, so it would take a slot its file's error needs.
func TestAddOutputs_ATextCutToNothingTakesNoSlot(t *testing.T) {
	onlyTheBlock := "Failed frontend command:\r/usr/bin/swift-frontend -c" + strings.Repeat(" -Xcc -I/src/include", 400) + "\r"
	cmds := make([]activitylog.Command, maxOutputs+1)
	cmds[0] = activitylog.Command{Failed: true, Output: onlyTheBlock}
	for i := 1; i < len(cmds); i++ {
		cmds[i] = activitylog.Command{Failed: true, Output: fmt.Sprintf("failure %d\r", i)}
	}

	tasks := diagnose(cmds...)

	assert.Empty(t, tasks[0].Output)
	assert.True(t, tasks[0].OutputTruncated)
	assert.Equal(t, fmt.Sprintf("failure %d\n", maxOutputs), tasks[maxOutputs].Output)
	assert.False(t, tasks[maxOutputs].OutputTruncated)
}

func TestAddDiagnosticsAndOutputs_MaskTheKeptTextBeforeTheCut(t *testing.T) {
	var masked []string
	mask := func(s string) string {
		masked = append(masked, s)

		return strings.ReplaceAll(s, "alpha\nbravo", "[M]")
	}
	long := strings.Repeat("w ", maxOutputBytes)
	cmds := []activitylog.Command{
		{Failed: true, Output: long + "alpha\r\nbravo\r\n", Messages: []activitylog.Message{message(severityError, long+"alpha\rbravo"), message(0, "a note")}},
		{Output: "succeeded alpha\nbravo\n"},
	}
	tasks := []Task{{Failed: true}, {}}

	addDiagnostics(tasks, cmds, mask)
	addOutputs(tasks, cmds, mask)

	assert.Equal(t, []string{long + "alpha\nbravo", long + "alpha\nbravo\n"}, masked, "newlines normalized, uncut, kept text only")
	assert.True(t, tasks[0].OutputTruncated)
	assert.True(t, strings.HasSuffix(tasks[0].Output, " [M]\n"))
	assert.True(t, strings.HasSuffix(tasks[0].Diagnostics[0].Message, cutMark))
}
