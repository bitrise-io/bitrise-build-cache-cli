package analyzerupload

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analytics"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

//go:generate moq -stub -out details_putter_mock_test.go . detailsPutter

type detailsPutter interface {
	PutInvocationDetails(ctx context.Context, invocationID string, report any) error
}

// StopBy cuts off every slot wait, analysis stage, body encode and upload still running at deadline and skips the jobs that would start later;
// Run's log parse and final path normalization, and a redaction already started, finish first.
// A deadline already past stops before StopBy returns; the earliest deadline set wins, and a stop cannot be undone.
func (p *Producer) StopBy(deadline time.Time) {
	if p == nil {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.stopped() || (!p.stopAt.IsZero() && !deadline.Before(p.stopAt)) {
		return
	}

	p.stopAt = deadline
	if p.stopTimer != nil {
		p.stopTimer.Stop()
	}

	wait := time.Until(deadline)
	if wait <= 0 {
		p.stopCancel()

		return
	}

	p.stopTimer = time.AfterFunc(wait, p.stopCancel)
}

// Private — upload

func (p *Producer) upload(invocationID string, rep buildanalyzer.Report, r redactor) {
	if p.stopped() {
		p.logSkippedPastDeadline(invocationID)

		return
	}

	redacted := r.Redact(rep)
	if p.stopped() {
		p.logSkippedPastDeadline(invocationID)

		return
	}

	ctx, cancel := context.WithTimeout(p.stopCtx, p.budgets.Upload)
	defer cancel()

	err := p.client.PutInvocationDetails(ctx, invocationID, redacted)
	switch {
	case err == nil:
		p.logger.Infof("Invocation details uploaded id=%s", invocationID)
	case p.cutOff(err):
		p.logger.Warnf("Invocation details upload cut off at the exit deadline id=%s", invocationID)
		p.logger.Debugf("Invocation details upload cut off at the exit deadline id=%s: %s", invocationID, describe(err))
	default:
		p.logger.Warnf("Invocation details upload failed id=%s: %s", invocationID, uploadFailure(err))
		p.logger.Debugf("Invocation details upload failed id=%s: %s", invocationID, describe(err))
	}
}

// uploadFailure's class is logged at Warn, so it must not carry the response body or the request URL.
func uploadFailure(err error) string {
	var httpErr *analytics.HTTPError
	switch {
	case errors.As(err, &httpErr):
		return fmt.Sprintf("HTTP %d", httpErr.StatusCode)
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	default:
		return "request failed"
	}
}

func (p *Producer) stopped() bool {
	return p.stopCtx.Err() != nil
}

// cutOff reports whether err comes from StopBy rather than a budget or the backend.
func (p *Producer) cutOff(err error) bool {
	return errors.Is(err, context.Canceled) && p.stopped()
}

func (p *Producer) logSkippedPastDeadline(invocationID string) {
	p.logger.Infof("Invocation details upload skipped id=%s: past the exit deadline", invocationID)
}
