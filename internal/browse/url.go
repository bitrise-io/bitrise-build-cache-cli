package browse

import (
	"errors"
	"fmt"
	"net/url"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/consts"
)

var ErrMissingWorkspace = errors.New("BuildURL: WorkspaceID is required")

type BuildURLParams struct {
	WorkspaceID      string
	InvocationID     string
	BuildTool        string
	CIProviderFilter string
	BaseURL          string
}

func BuildURL(p BuildURLParams) (string, error) {
	if p.WorkspaceID == "" {
		return "", ErrMissingWorkspace
	}

	base := p.BaseURL
	if base == "" {
		base = consts.BitriseWebsiteBaseURL
	}

	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("parse base URL %q: %w", base, err)
	}

	// PathEscape per segment + RawPath so a stray `/` or `#` in a workspace/invocation slug can't break the URL.
	ws := url.PathEscape(p.WorkspaceID)
	inv := url.PathEscape(p.InvocationID)

	if p.InvocationID != "" {
		toolPath, toolRawPath := "", ""
		if p.BuildTool != "" {
			toolPath, toolRawPath = p.BuildTool+"/", url.PathEscape(p.BuildTool)+"/"
		}
		u.Path = "/build-cache/" + p.WorkspaceID + "/invocations/" + toolPath + p.InvocationID
		u.RawPath = "/build-cache/" + ws + "/invocations/" + toolRawPath + inv

		return u.String(), nil
	}

	u.Path = "/build-cache/" + p.WorkspaceID + "/invocations"
	u.RawPath = "/build-cache/" + ws + "/invocations"

	if p.CIProviderFilter != "" {
		q := u.Query()
		q.Set("ci_provider", p.CIProviderFilter)
		u.RawQuery = q.Encode()
	}

	return u.String(), nil
}
