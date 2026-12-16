package activitylog

import (
	"encoding/hex"
	"fmt"
	"math"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf"
)

// decodeTree reads body's section tree into a Log: Commands in pre-order, the
// longest build section as Build, and the plan its top-level section's subtree names.
func decodeTree(body []byte) (Log, error) {
	tree, err := slf.Decode(body)
	if err != nil {
		return Log{}, fmt.Errorf("decode the section tree: %w", err)
	}

	// The decoder keeps every section's int counts the first's.
	w := &treeWalk{statusKnown: tree.Version == statusVersion && len(tree.Sections) > 0 && len(tree.Sections[0].Ints) == 4}
	for i := range tree.Sections {
		w.root = &tree.Sections[i]
		w.visit(w.root, NoParent)
	}

	log := Log{Commands: w.commands, StatusKnown: w.statusKnown}
	if i := primaryBuild(w.builds); i >= 0 {
		log.Build = w.builds[i]
		log.Build.DescriptionHash = descriptionHash(w.buildRoots[i])
	}

	return log, nil
}

// statusVersion is the one SLF version whose status ints are checked against failed and stopped builds.
const statusVersion = 13

type treeWalk struct {
	statusKnown bool
	// root is the top-level section being visited.
	root       *slf.Section
	commands   []Command
	builds     []Build
	buildRoots []*slf.Section
}

// visit adds s and its subtree; parent is the index of the nearest command containing s.
func (w *treeWalk) visit(s *slf.Section, parent int) {
	childParent := parent
	switch s.Class {
	case commandInvocationClass:
		childParent = len(w.commands)
		w.commands = append(w.commands, commandFromSection(s, parent, w.statusKnown))
	case buildSectionClass, commandLineBuildLogClass, majorGroupSectionClass:
		w.builds = append(w.builds, Build{
			Title:      s.Title,
			StartedAt:  absoluteTimeToTime(s.Started),
			FinishedAt: absoluteTimeToTime(s.Stopped),
			Duration:   durationBetween(s.Started, s.Stopped),
		})
		w.buildRoots = append(w.buildRoots, w.root)
	}

	for i := range s.Children {
		w.visit(&s.Children[i], childParent)
	}
}

func commandFromSection(s *slf.Section, parent int, statusKnown bool) Command {
	// SLF 13 writes [failedOrStopped, wasCancelled, ?, ?]; the last two were never non-zero in the captures.
	var failed, cancelled bool
	if statusKnown && len(s.Ints) == 4 {
		cancelled = s.Ints[1] != 0
		failed = s.Ints[0] != 0 && !cancelled
	}

	return Command{
		Signature:  s.Signature,
		StartedAt:  absoluteTimeToTime(s.Started),
		Duration:   durationBetween(s.Started, s.Stopped),
		Parent:     parent,
		LLBuildKey: llbuildKey(s.XCBuildSignature),
		Output:     s.Text,
		Failed:     failed,
		Cancelled:  cancelled,
		Messages:   messagesFromSection(s.Messages),
	}
}

// llbuildKey hex-decodes an xcbuildSignature that is 0x00 followed by the task's llbuild key, else "".
func llbuildKey(signature string) string {
	raw, err := hex.DecodeString(signature)
	if err != nil || len(raw) < 2 || raw[0] != 0x00 {
		return ""
	}

	return string(raw[1:])
}

func messagesFromSection(msgs []slf.Message) []Message {
	if len(msgs) == 0 {
		return nil
	}

	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		msg := Message{Severity: int(m.Severity), Title: m.Title}
		if loc := m.Location; loc != nil {
			msg.URL = loc.URL
			if loc.Class == "DVTTextDocumentLocation" {
				msg.Line, msg.Column = oneBased(loc.StartingLine), oneBased(loc.StartingColumn)
			}
		}
		out = append(out, msg)
	}

	return out
}

// oneBased turns a location's zero-based int into a 1-based one; unset (negative) or out of range is 0.
func oneBased(n int64) int {
	if n < 0 || n >= math.MaxInt32 {
		return 0
	}

	return int(n) + 1
}

// descriptionHash is the plan named by the last CreateBuildDescription in s's subtree; a package-preparation plan comes before the main build's.
func descriptionHash(s *slf.Section) string {
	var hash string
	if s.CommandDetail == createBuildDescriptionDetail {
		hash = decodeBuildDescriptionSignature(s.XCBuildSignature)
	}

	for i := range s.Children {
		if h := descriptionHash(&s.Children[i]); h != "" {
			hash = h
		}
	}

	return hash
}
