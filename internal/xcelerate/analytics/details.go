package analytics

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"

	"github.com/hashicorp/go-retryablehttp"
)

const (
	invocationDetailsPath = "details"
	detailsAPIVersion     = "1"
	detailsSchemaVersion  = 1
)

// jsonStreamer writes the bytes json.Marshal would without holding them all.
type jsonStreamer interface {
	WriteJSON(w io.Writer) error
}

type detailsEnvelope struct {
	SchemaVersion int `json:"schemaVersion"`
	Report        any `json:"report"`
}

// PutInvocationDetails sends report as the invocation's details; ctx bounds the encode, every attempt and the waits between them.
func (c *Client) PutInvocationDetails(ctx context.Context, invocationID string, report any) error {
	requestURL := fmt.Sprintf("%s/invocations/%s/%s", c.baseURL, invocationID, invocationDetailsPath)

	body, err := gzipDetailsEnvelope(ctx, report)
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

func gzipDetailsEnvelope(ctx context.Context, report any) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)

	if err := writeDetailsEnvelope(ctxWriter{ctx: ctx, w: zw}, report); err != nil {
		return nil, err
	}

	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("gzip: %w", err)
	}

	return buf.Bytes(), nil
}

// ctxWriter ends an encode once ctx does, which can save a large report seconds of CPU.
type ctxWriter struct {
	ctx context.Context //nolint:containedctx
	w   io.Writer
}

func (c ctxWriter) Write(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err //nolint:wrapcheck
	}

	return c.w.Write(p) //nolint:wrapcheck
}

// writeDetailsEnvelope writes what json.NewEncoder(w).Encode(detailsEnvelope{…}) would.
func writeDetailsEnvelope(w io.Writer, report any) error {
	streamer, ok := report.(jsonStreamer)
	if !ok || isNilPointer(report) {
		if err := json.NewEncoder(w).Encode(detailsEnvelope{SchemaVersion: detailsSchemaVersion, Report: report}); err != nil {
			return fmt.Errorf("encode: %w", err)
		}

		return nil
	}

	if _, err := fmt.Fprintf(w, `{"schemaVersion":%d,"report":`, detailsSchemaVersion); err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	if err := streamer.WriteJSON(w); err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	if _, err := io.WriteString(w, "}\n"); err != nil {
		return fmt.Errorf("encode: %w", err)
	}

	return nil
}

// isNilPointer catches a typed nil, whose value-receiver WriteJSON would panic where encoding/json writes null.
func isNilPointer(v any) bool {
	rv := reflect.ValueOf(v)

	return rv.Kind() == reflect.Pointer && rv.IsNil()
}
