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

// HTTPError is a non-2xx response; Body is the server's response verbatim, so it can echo anything.
type HTTPError struct {
	StatusCode int
	Body       []byte
	readErr    error
}

func (e *HTTPError) Error() string {
	if e.readErr != nil {
		return fmt.Sprintf("HTTP %d: failed to read response body: %s", e.StatusCode, e.readErr)
	}

	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Body)
}

func (e *HTTPError) Unwrap() error { return e.readErr }

func unwrapError(resp *http.Response) error {
	errorResp, err := io.ReadAll(resp.Body)
	if err != nil {
		return &HTTPError{StatusCode: resp.StatusCode, readErr: err}
	}

	return &HTTPError{StatusCode: resp.StatusCode, Body: errorResp}
}
