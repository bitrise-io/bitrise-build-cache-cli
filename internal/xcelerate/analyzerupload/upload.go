package analyzerupload

import (
	"context"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

//go:generate moq -stub -out details_putter_mock_test.go . detailsPutter

type detailsPutter interface {
	PutInvocationDetails(ctx context.Context, invocationID string, report any) error
}

func (p *Producer) upload(invocationID string, rep buildanalyzer.Report, r redactor) {
	redacted := r.Redact(rep)

	ctx, cancel := context.WithTimeout(context.Background(), p.budgets.Upload)
	defer cancel()

	if err := p.client.PutInvocationDetails(ctx, invocationID, redacted); err != nil {
		p.logger.Warnf("Invocation details upload failed id=%s: %s", invocationID, describe(err))

		return
	}

	p.logger.Infof("Invocation details uploaded id=%s", invocationID)
}
