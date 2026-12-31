package analytics

import (
	"fmt"
	"io"
	"net/http"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/bitrise-io/go-utils/v2/retryhttp"
	"github.com/hashicorp/go-retryablehttp"
)

const (
	maxHTTPClientRetries = 3
)

type Client struct {
	httpClient    *retryablehttp.Client
	baseURL       string
	tokenSupplier func() string
	logger        log.Logger
}

// NewClient wires a supplier so each request reads a freshly-resolved token.
func NewClient(baseURL string, tokenSupplier func() string, logger log.Logger) (*Client, error) {
	httpClient := retryhttp.NewClient(logger)
	httpClient.RetryMax = maxHTTPClientRetries
	// A followed 3xx re-sends the PUT elsewhere (as a body-less GET for 301-303) and its 2xx would pass as stored.
	httpClient.HTTPClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	if tokenSupplier == nil {
		tokenSupplier = func() string { return "" }
	}

	return &Client{
		httpClient:    httpClient,
		baseURL:       baseURL,
		tokenSupplier: tokenSupplier,
		logger:        logger,
	}, nil
}

func (c *Client) BaseURL() string { return c.baseURL }

func unwrapError(resp *http.Response) error {
	status := fmt.Sprintf("HTTP %d", resp.StatusCode)
	if location := resp.Header.Get("Location"); location != "" {
		status += " (Location: " + location + ")"
	}

	errorResp, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("%s: failed to read response body: %w", status, err)
	}

	return fmt.Errorf("%s: %s", status, errorResp)
}
