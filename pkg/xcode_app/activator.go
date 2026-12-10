package xcode_app

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	"github.com/bitrise-io/go-utils/v2/log"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
	xa "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcode_app"
)

var ErrUnsupportedPlatform = errors.New("xcode link/unlink is only supported on macOS")

// Activator drives Xcode.app link/unlink. Nil fields fall back to production
// defaults; tests inject fakes.
type Activator struct {
	Logger  log.Logger
	Envs    map[string]string
	OsProxy utils.OsProxy
}

type (
	LinkResult   = xa.LinkResult
	UnlinkResult = xa.UnlinkResult
)

// Link wires each build configuration in the referenced project(s), in
// project.pbxproj or project.xcproj format, to the override xcconfig written
// by `activate xcode`. Required on Xcode 27+ IDE builds — Xcode no longer
// propagates the `XCODE_XCCONFIG_FILE` user-env override to SwiftBuild, so
// the project is the only route into the IDE's compilation tasks.
func (a *Activator) Link(_ context.Context, projectPath string) (LinkResult, error) {
	if runtime.GOOS != utils.DarwinGOOS {
		return LinkResult{}, ErrUnsupportedPlatform
	}

	osProxy := a.osProxy()
	logger := a.logger()

	logger.TInfof("Linking %s to the Xcode.app build-cache override", projectPath)

	overridePath, err := xa.ResolveOverrideXCConfigPath("", a.envs(), osProxy)
	if err != nil {
		return LinkResult{}, fmt.Errorf("resolve override xcconfig path: %w", err)
	}
	logger.Debugf("Override xcconfig: %s", overridePath)

	params := xa.LinkParams{ProjectPath: projectPath, OverrideXCConfigPath: overridePath}

	result, err := xa.Link(osProxy, params)
	if err != nil {
		return LinkResult{}, fmt.Errorf("link %s: %w", projectPath, err)
	}

	return result, nil
}

// Unlink strips Link's `#include?` block, removes the sibling xcconfig once
// it is empty, and drops the project's references to the sibling. References
// to the project's own xcconfigs are left in place, and so are project.xcproj
// build-configuration references it cannot resolve, listed in UnresolvedRefs.
func (a *Activator) Unlink(_ context.Context, projectPath string) (UnlinkResult, error) {
	if runtime.GOOS != utils.DarwinGOOS {
		return UnlinkResult{}, ErrUnsupportedPlatform
	}

	osProxy := a.osProxy()
	logger := a.logger()

	logger.TInfof("Unlinking %s from the Xcode.app build-cache override", projectPath)

	result, err := xa.Unlink(osProxy, xa.LinkParams{ProjectPath: projectPath})
	if err != nil {
		return UnlinkResult{}, fmt.Errorf("unlink %s: %w", projectPath, err)
	}

	return result, nil
}

func (a *Activator) osProxy() utils.OsProxy {
	if a.OsProxy != nil {
		return a.OsProxy
	}

	return utils.DefaultOsProxy{}
}

func (a *Activator) logger() log.Logger {
	if a.Logger != nil {
		return a.Logger
	}

	return log.NewLogger()
}

func (a *Activator) envs() map[string]string {
	if a.Envs != nil {
		return a.Envs
	}

	return utils.AllEnvs()
}
