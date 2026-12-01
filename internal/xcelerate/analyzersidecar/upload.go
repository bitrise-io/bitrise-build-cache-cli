package analyzersidecar

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

// detailsUploadTimeout is detached from the job's timeout so a slow analysis can't starve the upload; the host's exit wait still bounds it.
const detailsUploadTimeout = 20 * time.Second

//go:generate moq -stub -out details_putter_mock_test.go -pkg analyzersidecar . detailsPutter

type detailsPutter interface {
	PutInvocationDetails(ctx context.Context, invocationID string, report json.RawMessage) error
}

type redactor interface {
	Redact(rep buildanalyzer.Report) buildanalyzer.Report
}

// Uploader sends a redacted copy of a Report as the invocation's details.
type Uploader struct {
	Client detailsPutter
	// Enabled is asked before every upload; nil means off.
	Enabled  func() bool
	Redactor redactor
	Logger   log.Logger

	stopMu   sync.Mutex
	stopCtx  context.Context //nolint:containedctx // signals StopBy's deadline to in-flight uploads
	stopFunc context.CancelFunc
}

// NewUploader also masks the values of the envs named in BITRISE_SECRET_ENV_KEY_LIST.
func NewUploader(client detailsPutter, enabled func() bool, envs map[string]string, logger log.Logger) *Uploader {
	r := newKeyValueRedactor(envs)
	if logger != nil {
		logger.Debugf("Invocation details: masking %d declared secret values", len(r.secretValues))
	}

	return &Uploader{Client: client, Enabled: enabled, Redactor: r, Logger: logger}
}

// StopBy cuts off uploads still running at deadline and skips any that start after it.
func (u *Uploader) StopBy(deadline time.Time) {
	u.stopContext()

	u.stopMu.Lock()
	defer u.stopMu.Unlock()

	if u.stopFunc != nil {
		time.AfterFunc(time.Until(deadline), u.stopFunc)
		u.stopFunc = nil
	}
}

func (u *Uploader) stopContext() context.Context {
	u.stopMu.Lock()
	defer u.stopMu.Unlock()

	if u.stopCtx == nil {
		u.stopCtx, u.stopFunc = context.WithCancel(context.Background())
	}

	return u.stopCtx
}

func (u *Uploader) Upload(ctx context.Context, invocationID string, rep buildanalyzer.Report) {
	u.upload(ctx, invocationID, rep, false)
}

func (u *Uploader) upload(ctx context.Context, invocationID string, rep buildanalyzer.Report, invocationUnsaved bool) {
	if u.Enabled == nil || !u.Enabled() {
		return
	}

	if invocationUnsaved {
		if u.Logger != nil {
			u.Logger.Debugf("Invocation details upload skipped id=%s (invocation not saved)", invocationID)
		}

		return
	}

	stop := u.stopContext()
	if stop.Err() != nil {
		u.infof("Invocation details upload skipped id=%s: past the exit deadline", invocationID)

		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), detailsUploadTimeout)
	defer cancel()
	defer context.AfterFunc(stop, cancel)() //nolint:contextcheck // stop only adds the exit deadline to ctx

	err := u.put(ctx, invocationID, rep)
	switch {
	case u.Logger == nil:
	case err != nil && stop.Err() != nil:
		u.Logger.Warnf("Invocation details upload cut off at the exit deadline id=%s: %v", invocationID, err)
	case err != nil:
		u.Logger.Warnf("Invocation details upload failed id=%s: %v", invocationID, err)
	default:
		u.Logger.Infof("Invocation details uploaded id=%s", invocationID)
	}
}

func (u *Uploader) infof(format string, args ...any) {
	if u.Logger != nil {
		u.Logger.Infof(format, args...)
	}
}

func (u *Uploader) put(ctx context.Context, invocationID string, rep buildanalyzer.Report) error {
	r := u.Redactor
	if r == nil {
		r = keyValueRedactor{}
	}

	body, err := json.Marshal(r.Redact(rep))
	if err != nil {
		return fmt.Errorf("encode report: %w", err)
	}

	//nolint:wrapcheck // the caller logs it as an upload failure
	return u.Client.PutInvocationDetails(ctx, invocationID, body)
}
