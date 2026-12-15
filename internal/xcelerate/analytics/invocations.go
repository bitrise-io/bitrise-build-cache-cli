package analytics

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/go-retryablehttp"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/blobstats"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/redaction"
)

type InvocationRunStats struct {
	InvocationDate   time.Time
	InvocationID     string
	Duration         int64
	HitRate          float32
	Command          string
	FullCommand      string
	Success          bool
	Cancelled        bool
	Error            error
	XcodeVersion     string
	XcodeBuildNumber string
	CacheBlobStats   *blobstats.Snapshot
}

func NewInvocation(runStats InvocationRunStats, authMetadata auth.Credential, commonMetadata common.CacheConfigMetadata) *Invocation {
	errorStr := ""
	if runStats.Error != nil {
		errorStr = runStats.Error.Error()
	}

	redact := redaction.NewSession(authMetadata.WorkspaceID, commonMetadata.Envs, authMetadata.Token)

	return &Invocation{
		InvocationID:         runStats.InvocationID,
		InvocationDate:       runStats.InvocationDate,
		BitriseOrgSlug:       authMetadata.WorkspaceID,
		BitriseAppSlug:       commonMetadata.BitriseAppID,
		BitriseBuildSlug:     commonMetadata.BitriseBuildID,
		BitriseStepID:        commonMetadata.BitriseStepExecutionID,
		Hostname:             commonMetadata.HostMetadata.Hostname,
		Username:             commonMetadata.HostMetadata.Username,
		CommitHash:           commonMetadata.GitMetadata.CommitHash,
		Branch:               commonMetadata.GitMetadata.Branch,
		RepositoryURL:        redact.Values(commonMetadata.GitMetadata.RepoURL),
		CommitEmail:          commonMetadata.GitMetadata.CommitEmail,
		Command:              redact.Values(runStats.Command),
		FullCommand:          redact.Values(runStats.FullCommand),
		DurationMs:           runStats.Duration,
		HitRate:              runStats.HitRate,
		Success:              runStats.Success,
		Cancelled:            runStats.Cancelled,
		Error:                redact.Values(errorStr),
		XcodeVersion:         runStats.XcodeVersion,
		ToolBuildNumber:      runStats.XcodeBuildNumber,
		WorkflowName:         commonMetadata.BitriseWorkflowName,
		ProviderID:           commonMetadata.CIProvider,
		CLIVersion:           commonMetadata.CLIVersion,
		Envs:                 redact.Envs(commonMetadata.Envs),
		OS:                   commonMetadata.HostMetadata.OS,
		HwCPUCores:           commonMetadata.HostMetadata.CPUCores,
		HwMemSize:            commonMetadata.HostMetadata.MemSize,
		Datacenter:           commonMetadata.Datacenter,
		DefaultCharset:       commonMetadata.HostMetadata.DefaultCharset,
		Locale:               commonMetadata.HostMetadata.Locale,
		ExternalAppID:        commonMetadata.ExternalAppID,
		ExternalBuildID:      commonMetadata.ExternalBuildID,
		ExternalWorkflowName: commonMetadata.ExternalWorkflowName,
		BenchmarkPhase:       commonMetadata.BenchmarkPhase,
		CacheBlobStats:       runStats.CacheBlobStats,
	}
}

func (c *Client) PutInvocation(inv Invocation) error {
	requestURL := fmt.Sprintf("%s/invocations/%s", c.baseURL, inv.InvocationID)
	c.logger.Debugf("Sending invocation data to: %s", requestURL)

	payload, err := json.Marshal(inv)
	if err != nil {
		return fmt.Errorf("failed to marshal invocation: %w", err)
	}

	// Session-routed fields stay out of logs: their placeholders are workspace-keyed. CI: assert_cache_blob_stats.sh greps this line for one-line JSON.
	logged := inv
	logged.Envs, logged.Command, logged.FullCommand, logged.RepositoryURL, logged.Error = nil, "", "", "", ""
	if loggedPayload, err := json.Marshal(logged); err == nil {
		c.logger.Debugf("Payload: %s", loggedPayload)
	}

	req, err := retryablehttp.NewRequest(http.MethodPut, requestURL, payload)
	if err != nil {
		return fmt.Errorf("failed to create HTTP request: %w", err)
	}
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", c.tokenSupplier()))
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to perform HTTP request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return unwrapError(resp)
	}

	return nil
}
