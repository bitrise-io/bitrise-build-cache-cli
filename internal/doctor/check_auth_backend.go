package doctor

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/build_cache/kv"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common"
)

const (
	backendProbeTimeout  = 5 * time.Second
	backendProbeKeyBytes = 4 // 4 bytes → 8 hex chars in the sentinel key
)

// BackendProbeFunc returns latency (always populated, even on error so callers can surface "took N ms then failed").
type BackendProbeFunc func(ctx context.Context, cfg auth.Credential, envs map[string]string) (time.Duration, error)

func (d *Doctor) authBackendCheck() Check {
	return Check{
		Name: "auth-backend",
		Diagnose: func(ctx context.Context) Result {
			cfg, origin, err := d.probeCredential(ctx)
			srcLabel := origin.ShortLabel()
			if errors.Is(err, auth.ErrTokenNonPrintable) {
				return Result{
					State:  StateError,
					Detail: "token-malformed: " + auth.ErrTokenNonPrintable.Error(),
				}
			}
			if errors.Is(err, errVMTokenExchange) {
				return Result{State: backendErrorState(err), Detail: err.Error()}
			}
			if err != nil {
				return Result{State: StateOK, Detail: "skipped (source=none, no credentials resolvable: " + err.Error() + ")"}
			}

			probe := d.BackendProbe
			if probe == nil {
				probe = defaultBackendProbe(d.Debug)
			}

			probeCtx, cancel := context.WithTimeout(ctx, backendProbeTimeout)
			defer cancel()

			latency, err := probe(probeCtx, cfg, d.Envs)
			if err != nil {
				res := Result{
					State:   backendErrorState(err),
					Detail:  backendErrorDetail(err, cfg, srcLabel, latency),
					Fixable: backendErrorFixable(err),
				}
				if res.Fixable {
					res.Fixer = AuthPromptFixer{Prompt: d.AuthFixPrompt}
				}

				return res
			}

			return Result{
				State:  StateOK,
				Detail: fmt.Sprintf("latency %dms, source=%s, workspace=%s", latency.Milliseconds(), srcLabel, cfg.WorkspaceID),
			}
		},
	}
}

var errVMTokenExchange = errors.New("vm-token-exchange-failed")

// probeCredential performs the VM token exchange where BrokeringEnv says builds will,
// unlike elsewhere in the doctor.
func (d *Doctor) probeCredential(ctx context.Context) (auth.Credential, auth.Origin, error) {
	resolver := d.resolver()
	if resolver.BrokeringEnv(d.Envs) == "" {
		return resolver.ResolveNoRefresh(d.Envs) //nolint:wrapcheck // sentinel; the check errors.Is on it
	}

	exchangeCtx, cancel := context.WithTimeout(ctx, backendProbeTimeout)
	defer cancel()

	cred, origin, err := resolver.Brokered(exchangeCtx, d.Envs)
	if err != nil {
		return cred, origin, fmt.Errorf("%w: %w", errVMTokenExchange, err)
	}

	return cred, origin, nil
}

func backendErrorFixable(err error) bool {
	if errors.Is(err, kv.ErrCacheUnauthenticated) {
		return true
	}

	if s, ok := status.FromError(err); ok {
		switch s.Code() { //nolint:exhaustive // only the two auth-related codes are fixable.
		case codes.Unauthenticated, codes.PermissionDenied:
			return true
		}
	}

	return false
}

func defaultBackendProbe(debug bool) BackendProbeFunc {
	return func(ctx context.Context, cfg auth.Credential, envs map[string]string) (time.Duration, error) {
		return runBackendProbe(ctx, cfg, envs, debug)
	}
}

func runBackendProbe(ctx context.Context, cfg auth.Credential, envs map[string]string, debug bool) (time.Duration, error) {
	endpoint := common.SelectCacheEndpointURL("", envs)
	host, insecureGRPC, err := kv.ParseURLGRPC(endpoint)
	if err != nil {
		return 0, fmt.Errorf("parse endpoint %q: %w", endpoint, err)
	}

	// kv.NewClient ignores DialTimeout — grpc.NewClient is lazy. The probeCtx
	// deadline on the caller is the real budget for dial + handshake + RPC.
	client, err := kv.NewClient(kv.NewClientParams{
		UseInsecure: insecureGRPC,
		Host:        host,
		ClientName:  "doctor-backend-probe",
		AuthConfig:  cfg,
		Logger:      log.NewLogger(log.WithDebugLog(debug)),
		// One attempt: a rejected token will not be accepted on a retry, and the
		// default of 3 turns a diagnostic into seconds of failure logging.
		UploadRetry:     1,
		UploadRetryWait: time.Millisecond,
	})
	if err != nil {
		return 0, fmt.Errorf("dial %s: %w", host, err)
	}
	defer func() { _ = client.Close() }()

	key, err := probeKey()
	if err != nil {
		return 0, err
	}

	payload := []byte{0}

	start := time.Now()
	uploadErr := client.UploadStreamToBuildCache(ctx, bytes.NewReader(payload), key, int64(len(payload)))
	latency := time.Since(start)

	if uploadErr != nil {
		return latency, uploadErr //nolint:wrapcheck // caller classifies via kv sentinel + status.FromError.
	}

	// Best-effort cleanup.
	_ = client.Delete(ctx, key)

	return latency, nil
}

func probeKey() (string, error) {
	var b [backendProbeKeyBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("read random bytes for probe key: %w", err)
	}

	return "doctor-probe-" + hex.EncodeToString(b[:]), nil
}

func backendErrorState(err error) State {
	if errors.Is(err, kv.ErrCacheUnauthenticated) || errors.Is(err, auth.ErrTokenNonPrintable) {
		return StateError
	}

	if s, ok := status.FromError(err); ok {
		switch s.Code() { //nolint:exhaustive // only auth + transport-class codes have specific handling; all others fall through.
		case codes.Unauthenticated, codes.PermissionDenied:
			return StateError
		case codes.Unavailable, codes.DeadlineExceeded:
			return StateWarn
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return StateWarn
	}

	return StateError
}

func backendErrorDetail(err error, cfg auth.Credential, srcLabel string, latency time.Duration) string {
	prefix := fmt.Sprintf("latency %dms, source=%s, workspace=%s — ", latency.Milliseconds(), srcLabel, cfg.WorkspaceID)

	// The kv client converts gRPC Unauthenticated into a plain sentinel error
	// before returning, so status.FromError can't see it. Check the sentinel first.
	if errors.Is(err, kv.ErrCacheUnauthenticated) {
		return prefix + "auth-failed: token rejected by Build Cache (expired / revoked / wrong workspace)"
	}

	if s, ok := status.FromError(err); ok {
		switch s.Code() { //nolint:exhaustive // only auth + transport-class codes have specific handling; all others fall through.
		case codes.Unauthenticated:
			return prefix + "auth-failed: token rejected by Build Cache (expired / revoked / wrong workspace)"
		case codes.PermissionDenied:
			return prefix + "workspace-misconfig: token accepted but no access to this workspace"
		case codes.Unavailable, codes.DeadlineExceeded:
			return prefix + "network: " + s.Message()
		}
	}

	return prefix + err.Error()
}
