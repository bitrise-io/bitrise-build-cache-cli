package buildanalyzer

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/activitylog"
)

// Diagnostic severities.
const (
	DiagnosticError   = "error"
	DiagnosticWarning = "warning"
)

// Caps on the log text a Report carries.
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

//nolint:gochecknoglobals // read-only
var newlines = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// addDiagnostics gives each task its command's errors, then warnings, within the caps; every task's errors take the report's budget before any warning.
func addDiagnostics(tasks []Task, cmds []activitylog.Command) {
	errs := make([][]activitylog.Message, len(cmds))
	warns := make([][]activitylog.Message, len(cmds))

	for i, cmd := range cmds {
		for _, m := range cmd.Messages {
			switch m.Severity {
			case severityError:
				errs[i] = append(errs[i], m)
			case severityWarning:
				warns[i] = append(warns[i], m)
			}
		}

		keepErrs := min(len(errs[i]), maxTaskDiagnostics)
		keepWarns := min(len(warns[i]), maxTaskDiagnostics-keepErrs)
		tasks[i].DiagnosticsTruncated = keepErrs+keepWarns < len(errs[i])+len(warns[i])
		errs[i], warns[i] = errs[i][:keepErrs], warns[i][:keepWarns]
	}

	budget := maxReportDiagnostics
	for _, severity := range []struct {
		name string
		msgs [][]activitylog.Message
	}{{DiagnosticError, errs}, {DiagnosticWarning, warns}} {
		for i, msgs := range severity.msgs {
			keep := min(len(msgs), budget)
			budget -= keep
			if keep < len(msgs) {
				tasks[i].DiagnosticsTruncated = true
			}

			for _, m := range msgs[:keep] {
				tasks[i].Diagnostics = append(tasks[i].Diagnostics, Diagnostic{
					Severity: severity.name,
					Message:  cutMessage(newlines.Replace(m.Title)),
					File:     fileOf(m.URL),
					Line:     m.Line,
					Column:   m.Column,
				})
			}
		}
	}
}

// addOutputs gives the first maxOutputs failed tasks with text their command's, its tail past maxOutputBytes.
func addOutputs(tasks []Task, cmds []activitylog.Command) {
	slots := maxOutputs
	for i, cmd := range cmds {
		if !tasks[i].Failed || cmd.Output == "" {
			continue
		}

		if slots == 0 {
			tasks[i].OutputTruncated = true

			continue
		}
		slots--

		tasks[i].Output, tasks[i].OutputTruncated = cutOutput(newlines.Replace(cmd.Output))
	}
}

// cutMessage cuts at a whitespace, not inside a token, where part of a secret could slip past the redactor.
func cutMessage(s string) string {
	if len(s) <= maxMessageBytes {
		return s
	}

	i := strings.LastIndexFunc(s[:maxMessageBytes+1], unicode.IsSpace)
	if i <= 0 {
		i = maxMessageBytes
		for !utf8.RuneStart(s[i]) {
			i--
		}
	}

	return strings.TrimRightFunc(s[:i], unicode.IsSpace) + cutMark
}

// cutOutput keeps the last maxOutputBytes from a line start, else a whitespace, as cutMessage does; true when it cut.
func cutOutput(s string) (string, bool) {
	if len(s) <= maxOutputBytes {
		return s, false
	}

	tail := s[len(s)-maxOutputBytes:]
	if i := strings.IndexByte(tail, '\n'); i >= 0 && i < len(tail)-1 {
		return tail[i+1:], true
	}

	if i := strings.IndexFunc(tail, unicode.IsSpace); i >= 0 {
		_, size := utf8.DecodeRuneInString(tail[i:])
		if rest := tail[i+size:]; rest != "" {
			return rest, true
		}
	}

	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}

	return tail, true
}

// fileOf is the path a file URL names, percent-decoded; "" for any other URL.
func fileOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "file" {
		return ""
	}

	return u.Path
}
