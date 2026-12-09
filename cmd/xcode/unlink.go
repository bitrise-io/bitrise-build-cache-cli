package xcode

import (
	"errors"
	"fmt"
	"strings"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/spf13/cobra"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/cmd/common"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
	xapkg "github.com/bitrise-io/bitrise-build-cache-cli/v3/pkg/xcode_app"
)

//nolint:gochecknoglobals
var unlinkCmd = &cobra.Command{
	Use:   "unlink <path>",
	Short: "Revert the Bitrise Build Cache include added by `xcode link`",
	Long: `unlink removes the marker-fenced include block from every xcconfig that "link"
touched, removes any sibling .bitrise-build-cache.xcconfig that is now empty, and
drops the project's references to that sibling (project.pbxproj or project.xcproj).
References to the project's own xcconfigs are left in place.

Idempotent.`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		logger := log.NewLogger(log.WithDebugLog(common.IsDebugLogMode))

		activator := &xapkg.Activator{
			Logger: logger,
			Envs:   utils.AllEnvs(),
		}

		result, err := activator.Unlink(cmd.Context(), args[0])
		if err != nil {
			if errors.Is(err, xapkg.ErrUnsupportedPlatform) {
				return err //nolint:wrapcheck // sentinel
			}

			return fmt.Errorf("xcode unlink: %w", err)
		}

		for _, f := range result.ModifiedXCConfigs {
			logger.Donef("Stripped include block from: %s", f)
		}
		for _, f := range result.RemovedSiblings {
			logger.Donef("Removed sibling xcconfig: %s", f)
		}
		if len(result.WarnBaseRefs) > 0 {
			logger.Warnf("Project references left in place (the project's own xcconfigs, and any reference unlink could not resolve, which may still carry the include): %s",
				strings.Join(result.WarnBaseRefs, ", "))
		}

		return nil
	},
}

func init() {
	xcodeCommand.AddCommand(unlinkCmd)
}
