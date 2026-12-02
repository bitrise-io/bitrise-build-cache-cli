package reactnative

import (
	"fmt"
	"os"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildidentity"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/pkg/common/childstats"
)

// recordAsParent lets the xcelerate proxy attribute builds whose launcher env it cannot read.
func recordAsParent(invocationID string) error {
	pid := os.Getpid()

	start, err := buildidentity.ProcessStartTimeMS(pid)
	if err != nil {
		return fmt.Errorf("resolve own start time: %w", err)
	}

	//nolint:wrapcheck // childstats errors already name the failed step
	return childstats.WriteParent(invocationID, childstats.ParentRecord{PID: pid, StartTimeMS: start})
}
