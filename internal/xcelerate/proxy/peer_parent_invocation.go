package proxy

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

const (
	envParentInvocationID       = "BITRISE_INVOCATION_ID"
	parentInvocationLookupLimit = 500 * time.Millisecond
)

// Nearest readable env at/above xcodebuild: macOS hides hardened binaries' env (xcodebuild, sh) from non-root readers.
func peerParentInvocationID(entries []AncestryEntry) string {
	ctx, cancel := context.WithTimeout(context.Background(), parentInvocationLookupLimit)
	defer cancel()

	return peerParentInvocationIDCtx(ctx, entries, resolveEnviron)
}

type processEnvResolver func(ctx context.Context, pid int) ([]string, error)

func peerParentInvocationIDCtx(ctx context.Context, entries []AncestryEntry, resolve processEnvResolver) string {
	start := slices.IndexFunc(entries, func(e AncestryEntry) bool { return e.Name == xcodebuildAncestorName })
	if start < 0 {
		return ""
	}

	for _, e := range entries[start:] {
		if ctx.Err() != nil {
			return ""
		}

		env, err := resolve(ctx, e.PID)
		if err != nil || len(env) == 0 {
			continue
		}

		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, envParentInvocationID+"="); ok {
				return v
			}
		}

		return ""
	}

	return ""
}

func resolveEnviron(ctx context.Context, pid int) ([]string, error) {
	//nolint:gosec // PIDs fit in int32.
	proc, err := process.NewProcessWithContext(ctx, int32(pid))
	if err != nil {
		return nil, err //nolint:wrapcheck // caller treats as "no parent"
	}

	return proc.EnvironWithContext(ctx) //nolint:wrapcheck // caller treats as "no parent"
}
