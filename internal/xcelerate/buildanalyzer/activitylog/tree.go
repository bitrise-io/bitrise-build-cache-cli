package activitylog

import (
	"fmt"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf"
)

// decodeTree reads body's section tree into a Log: Commands in pre-order, the
// longest build section as Build, and the plan its subtree names.
func decodeTree(body []byte) (Log, error) {
	tree, err := slf.Decode(body)
	if err != nil {
		return Log{}, fmt.Errorf("decode the section tree: %w", err)
	}

	w := &treeWalk{}
	for i := range tree.Sections {
		w.visit(&tree.Sections[i])
	}

	var log Log
	log.Commands = w.commands
	if i := primaryBuild(w.builds); i >= 0 {
		log.Build = w.builds[i]
		log.Build.DescriptionHash = descriptionHash(w.buildSections[i])
	}

	return log, nil
}

type treeWalk struct {
	commands      []Command
	builds        []Build
	buildSections []*slf.Section
}

func (w *treeWalk) visit(s *slf.Section) {
	switch s.Class {
	case commandInvocationClass:
		w.commands = append(w.commands, Command{
			Signature: s.Signature,
			StartedAt: absoluteTimeToTime(s.Started),
			Duration:  durationBetween(s.Started, s.Stopped),
		})
	case buildSectionClass, commandLineBuildLogClass, majorGroupSectionClass:
		w.builds = append(w.builds, Build{
			Title:      s.Title,
			StartedAt:  absoluteTimeToTime(s.Started),
			FinishedAt: absoluteTimeToTime(s.Stopped),
			Duration:   durationBetween(s.Started, s.Stopped),
		})
		w.buildSections = append(w.buildSections, s)
	}

	for i := range s.Children {
		w.visit(&s.Children[i])
	}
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
