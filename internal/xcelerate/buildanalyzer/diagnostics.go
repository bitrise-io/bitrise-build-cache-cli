package buildanalyzer

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/activitylog"
)

const (
	DiagnosticError   = "error"
	DiagnosticWarning = "warning"
)

const (
	maxTaskDiagnostics   = 20
	maxReportDiagnostics = 1000
	maxMessageBytes      = 1024
	maxOutputBytes       = 4096
	maxOutputs           = 100
)

// Xcode's message severities; 0 is a note.
const (
	severityWarning = 1
	severityError   = 2
)

const cutMark = "…"

// frontendCommandMark opens the block a failed Swift compile's text ends with: this line, then the one-line frontend command.
const frontendCommandMark = "Failed frontend command:\n"

//nolint:gochecknoglobals // read-only
var newlines = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// NormalizeNewlines turns s's `\r\n` and `\r` into `\n`, as a Report's messages and output are before their cut.
func NormalizeNewlines(s string) string { return newlines.Replace(s) }

// addDiagnostics gives each task its command's errors, then warnings, within the caps; every task's errors take the report's budget before any warning.
func addDiagnostics(tasks []Task, cmds []activitylog.Command, mask func(string) string) {
	// Counts, not copies: a log's messages can outweigh the rest of the Report.
	keep := make([][2]int, len(cmds))
	for i, cmd := range cmds {
		var errs, warns int
		for _, m := range cmd.Messages {
			switch m.Severity {
			case severityError:
				errs++
			case severityWarning:
				warns++
			}
		}

		keep[i][0] = min(errs, maxTaskDiagnostics)
		keep[i][1] = min(warns, maxTaskDiagnostics-keep[i][0])
		tasks[i].DiagnosticsTruncated = keep[i][0]+keep[i][1] < errs+warns
	}

	budget := maxReportDiagnostics
	for pass, severity := range []int{severityError, severityWarning} {
		for i, cmd := range cmds {
			n := min(keep[i][pass], budget)
			budget -= n
			if n < keep[i][pass] {
				tasks[i].DiagnosticsTruncated = true
			}

			for _, m := range cmd.Messages {
				if n == 0 {
					break
				}
				if m.Severity == severity {
					tasks[i].Diagnostics = append(tasks[i].Diagnostics, diagnosticOf(m, mask))
					n--
				}
			}
		}
	}
}

func diagnosticOf(m activitylog.Message, mask func(string) string) Diagnostic {
	severity := DiagnosticWarning
	if m.Severity == severityError {
		severity = DiagnosticError
	}

	return Diagnostic{Severity: severity, Message: cutMessage(mask(NormalizeNewlines(m.Title))), File: fileOf(m.URL), Line: m.Line, Column: m.Column}
}

// addOutputs gives the first maxOutputs failed tasks with text left after cutOutput theirs.
func addOutputs(tasks []Task, cmds []activitylog.Command, mask func(string) string) {
	slots := maxOutputs
	for i, cmd := range cmds {
		if !tasks[i].Failed || cmd.Output == "" {
			continue
		}

		if slots == 0 {
			tasks[i].OutputTruncated = true

			continue
		}

		output, cut := cutOutput(mask(NormalizeNewlines(cmd.Output)))
		tasks[i].OutputTruncated = cut
		if output == "" {
			continue
		}
		slots--

		// A cut keeps a substring, which would pin the whole text.
		if cut {
			output = strings.Clone(output)
		}
		tasks[i].Output = output
	}
}

// CutCanSplit reports whether a cut of a message or output can split v: each cut ends at a unicode.IsSpace rune or a line start.
func CutCanSplit(v string) bool { return strings.ContainsFunc(v, unicode.IsSpace) }

// cutMessage cuts at a whitespace, else keeps no text: a cut inside a token leaves part of a secret the redactor cannot recognize.
func cutMessage(s string) string {
	if len(s) <= maxMessageBytes {
		return s
	}

	i := max(strings.LastIndexFunc(s[:maxMessageBytes+1], unicode.IsSpace), 0)
	kept := strings.TrimRightFunc(s[:i], unicode.IsSpace)
	if kept == "" {
		return cutMark
	}

	// A space, not the mark, ends the last token, so a path ending there still matches its root.
	return kept + " " + cutMark
}

// cutOutput keeps the last maxOutputBytes from a line start, else past a whitespace, else no text, as cutMessage does; true when it cut.
func cutOutput(s string) (string, bool) {
	if len(s) <= maxOutputBytes {
		return s, false
	}

	// The command line alone can fill the tail and push out the error above it.
	if head, ok := withoutFrontendCommand(s); ok {
		head, _ = cutOutput(head)

		return head, true
	}

	// One byte before the window, so a line or token starting at its first byte is kept.
	tail := s[len(s)-maxOutputBytes-1:]
	if i := strings.IndexByte(tail, '\n'); i >= 0 && i < len(tail)-1 {
		return tail[i+1:], true
	}

	if i := strings.IndexFunc(tail, unicode.IsSpace); i >= 0 {
		_, size := utf8.DecodeRuneInString(tail[i:])

		return tail[i+size:], true
	}

	return "", true
}

// withoutFrontendCommand is s before its last frontendCommandMark line, when only one more line follows it.
func withoutFrontendCommand(s string) (string, bool) {
	i := strings.LastIndex(s, frontendCommandMark)
	if i < 0 || i > 0 && s[i-1] != '\n' {
		return "", false
	}

	if command := strings.TrimRight(s[i+len(frontendCommandMark):], "\n"); strings.Contains(command, "\n") {
		return "", false
	}

	return s[:i], true
}

// fileOf is the path a file URL names, percent-decoded; "" for any other URL.
func fileOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "file" {
		return ""
	}

	return u.Path
}
