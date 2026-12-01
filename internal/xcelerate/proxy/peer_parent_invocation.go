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

// InvocationParentLookup returns the invocation ID a live wrapper registered for (pid, start-ms).
type InvocationParentLookup func(pid int, startTimeMS int64) (string, bool)

type peerParentResolver struct {
	registered InvocationParentLookup
}

func (r peerParentResolver) resolve(entries []AncestryEntry) string {
	ctx, cancel := context.WithTimeout(context.Background(), parentInvocationLookupLimit)
	defer cancel()

	return peerParentInvocationIDCtx(ctx, entries, r.registered, resolveEnviron)
}

type processEnvResolver func(ctx context.Context, pid int) ([]string, error)

// The nearest registered ancestor wins; the env walk is only the fallback.
func peerParentInvocationIDCtx(ctx context.Context, entries []AncestryEntry, registered InvocationParentLookup, resolve processEnvResolver) string {
	if registered != nil {
		for _, e := range entries {
			if ctx.Err() != nil {
				return ""
			}

			if id, ok := registered(e.PID, e.StartTimeMS); ok {
				return id
			}
		}
	}

	return envWalkParentInvocationID(ctx, entries, resolve)
}

// Nearest readable env at/above xcodebuild: macOS hides hardened binaries' env (xcodebuild, sh) from non-root readers.
func envWalkParentInvocationID(ctx context.Context, entries []AncestryEntry, resolve processEnvResolver) string {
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
