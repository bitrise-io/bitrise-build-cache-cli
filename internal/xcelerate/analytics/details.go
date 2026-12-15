package analytics

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/hashicorp/go-retryablehttp"
)

const (
	invocationDetailsPath = "details"
	detailsAPIVersion     = "1"
	detailsSchemaVersion  = 1
)

type detailsEnvelope struct {
	SchemaVersion int `json:"schemaVersion"`
	Report        any `json:"report"`
}

// PutInvocationDetails sends report as the invocation's details; ctx bounds every attempt and the waits between them.
func (c *Client) PutInvocationDetails(ctx context.Context, invocationID string, report any) error {
	requestURL := fmt.Sprintf("%s/invocations/%s/%s", c.baseURL, invocationID, invocationDetailsPath)

	// Built once as bytes, so every retry replays the same body.
	body, err := gzipDetailsEnvelope(report)
	if err != nil {
		return fmt.Errorf("encode invocation details: %w", err)
	}

	c.logger.Debugf("Sending invocation details (%d bytes gzipped) to: %s", len(body), requestURL)

	req, err := retryablehttp.NewRequestWithContext(ctx, http.MethodPut, requestURL, body)
	if err != nil {
		return fmt.Errorf("failed to create HTTP request: %w", err)
	}
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", c.tokenSupplier()))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Version", detailsAPIVersion)

	resp, err := c.httpClient.Do(req)
	// A ctx ending after the response arrives returns it with the error.
	if resp != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("failed to perform HTTP request: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return unwrapError(resp)
	}

	return nil
}

func gzipDetailsEnvelope(report any) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)

	if err := json.NewEncoder(zw).Encode(detailsEnvelope{SchemaVersion: detailsSchemaVersion, Report: report}); err != nil {
		return nil, fmt.Errorf("encode: %w", err)
	}

	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("gzip: %w", err)
	}

	return buf.Bytes(), nil
}
