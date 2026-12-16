package gradleconfig

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/bitrise-io/go-utils/v2/log"

	authpkg "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth/live"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common"
	machineconfig "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/machine"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/consts"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/envexport"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
)

const (
	errFmtInvalidCacheLevel        = "invalid cache validation level, valid options: none, warning, error"
	errFmtTestDistroPoolName       = "test distribution plugin was enabled but pool name must be non-blank (use --test-distribution-pool)"
	ErrFmtReadAuthConfig           = "resolve auth config: %w"
	errFmtCacheConfigCreation      = "couldn't create cache configuration: %w"
	errFmtTestDistroConfigCreation = "couldn't create test distribution configuration: %w"
	errFmtAnalyticsConfigCreation  = "couldn't create analytics configuration: %w"
	errFmtInvalidValidationLevel   = "invalid validation level: '%s'"
)

type CacheParams struct {
	Enabled         bool
	JustDependency  bool
	PushEnabled     bool
	ValidationLevel string
	Endpoint        string
}

type AnalyticsParams struct {
	Enabled        bool
	JustDependency bool
	// Endpoint (host:port), HTTPEndpoint and GRPCEndpoint replace the Bitrise analytics services when set.
	Endpoint     string
	HTTPEndpoint string
	GRPCEndpoint string
}

type TestDistroParams struct {
	Enabled         bool
	JustDependency  bool
	ShardSize       int
	TestSearchDepth int
	PoolName        string
}

type ActivateGradleParams struct {
	Cache      CacheParams
	Analytics  AnalyticsParams
	TestDistro TestDistroParams

	CLIPath string
}

func DefaultActivateGradleParams() ActivateGradleParams {
	return ActivateGradleParams{
		Cache: CacheParams{
			Enabled:         false,
			JustDependency:  false,
			PushEnabled:     true,
			ValidationLevel: string(CacheValidationLevelWarning),
		},
		Analytics: AnalyticsParams{
			Enabled:        true,
			JustDependency: false,
		},
		TestDistro: TestDistroParams{
			Enabled:         false,
			JustDependency:  false,
			ShardSize:       50,
			TestSearchDepth: 3,
		},
	}
}

func NormalizeParams(params *ActivateGradleParams) {
	if params.Cache.PushEnabled {
		params.Cache.Enabled = true
	}
}

// resolveProjectMode reads the machine-wide mode; failures fall back to
// ModeAlways so template rendering never blocks on a machine-config error.
func resolveProjectMode(osProxy utils.OsProxy, logger log.Logger) machineconfig.Mode {
	p, err := paths.Default()
	if err != nil {
		if logger != nil {
			logger.Debugf("Could not resolve home dir for machine config, defaulting to always: %s", err)
		}

		return machineconfig.ModeAlways
	}

	current, err := machineconfig.Read(osProxy, p, logger)
	if err != nil {
		if logger != nil {
			logger.Warnf("Could not read machine config, defaulting to always: %s", err)
		}

		return machineconfig.ModeAlways
	}

	return machineconfig.ResolvedProjectMode(current)
}

func (params ActivateGradleParams) TemplateInventory(
	ctx context.Context,
	logger log.Logger,
	envs map[string]string,
	isDebug bool,
	benchmarkProvider common.BenchmarkPhaseProvider,
	osProxy utils.OsProxy,
) (TemplateInventory, error) {
	NormalizeParams(&params)

	logger.Infof("(i) Checking parameters")

	// Read auth config and metadata upfront
	logger.Infof("(i) Check Auth Config")
	resolver := live.Default(nil)

	authConfig, authOrigin, err := resolver.Resolve(ctx, envs)
	if err != nil {
		return TemplateInventory{}, fmt.Errorf(ErrFmtReadAuthConfig, err)
	}

	username, _ := resolver.ResolveUsername(envs)
	metadata := common.NewMetadata(envs, username,
		func(name string, v ...string) (string, error) {
			output, err := exec.Command(name, v...).Output() //nolint:noctx

			return string(output), err
		},
		osProxy,
		logger)
	logger.Infof("(i) Cache Config: %+v", metadata)

	// Check benchmark phase and override params if needed (only on CI)
	if metadata.CIProvider != "" && benchmarkProvider != nil {
		logger.Debugf("Checking benchmark phase...CI Provider: %s", metadata.CIProvider)
		ApplyBenchmarkPhase(&params, logger, benchmarkProvider, metadata, envexport.New(envs, logger))
	}

	projectMode := resolveProjectMode(osProxy, logger)
	optedOut := machineconfig.ProjectOptedOut(osProxy, logger)

	commonInventory := params.commonTemplateInventory(authConfig, authOrigin, metadata, isDebug, projectMode)

	cacheInventory, err := params.cacheTemplateInventory(logger, envs)
	if err != nil {
		return TemplateInventory{}, fmt.Errorf(errFmtCacheConfigCreation, err)
	}

	analyticsInventory, err := params.analyticsTemplateInventory(logger, optedOut, envs)
	if err != nil {
		return TemplateInventory{}, fmt.Errorf(errFmtAnalyticsConfigCreation, err)
	}

	testDistroInventory, err := params.testDistroTemplateInventory(logger, isDebug)
	if err != nil {
		return TemplateInventory{}, fmt.Errorf(errFmtTestDistroConfigCreation, err)
	}

	return TemplateInventory{
		Common:                 commonInventory,
		Cache:                  cacheInventory,
		Analytics:              analyticsInventory,
		TestDistro:             testDistroInventory,
		GradlePluginsMirrorURL: GradlePluginsMirrorURL(envs),
	}, nil
}

func (params ActivateGradleParams) commonTemplateInventory(
	authConfig authpkg.Credential,
	authOrigin authpkg.Origin,
	metadata common.CacheConfigMetadata,
	isDebug bool,
	projectMode machineconfig.Mode,
) PluginCommonTemplateInventory {
	cliPath := params.CLIPath
	if cliPath == "" {
		cliPath = "bitrise-build-cache"
	}

	return PluginCommonTemplateInventory{
		AuthToken:   authpkg.GradleToken(authConfig, authOrigin),
		Debug:       isDebug,
		AppSlug:     metadata.BitriseAppID,
		CIProvider:  metadata.CIProvider,
		Version:     consts.GradleCommonPluginDepVersion,
		CLIPath:     cliPath,
		ProjectMode: string(projectMode),
	}
}

func (params ActivateGradleParams) cacheTemplateInventory(
	logger log.Logger,
	envs map[string]string,
) (CacheTemplateInventory, error) {
	if !params.Cache.JustDependency && !params.Cache.Enabled {
		logger.Infof("(i) Cache plugin usage: %+v", UsageLevelNone)

		return CacheTemplateInventory{
			Usage: UsageLevelNone,
		}, nil
	}

	if params.Cache.JustDependency && !params.Cache.Enabled {
		logger.Infof("(i) Cache plugin usage: %+v", UsageLevelDependency)

		return CacheTemplateInventory{
			Usage:   UsageLevelDependency,
			Version: consts.GradleRemoteBuildCachePluginDepVersion,
		}, nil
	}

	logger.Infof("(i) Cache plugin usage: %+v", UsageLevelEnabled)

	cacheEndpointURL := common.SelectCacheEndpointURL(params.Cache.Endpoint, envs)
	logger.Infof("(i) Build Cache Endpoint URL: %s", cacheEndpointURL)
	logger.Infof("(i) Push new cache entries: %t", params.Cache.PushEnabled)
	logger.Infof("(i) Cache entry validation level: %s", params.Cache.ValidationLevel)

	if params.Cache.ValidationLevel != string(CacheValidationLevelNone) &&
		params.Cache.ValidationLevel != string(CacheValidationLevelWarning) &&
		params.Cache.ValidationLevel != string(CacheValidationLevelError) {
		logger.Errorf(errFmtInvalidValidationLevel, params.Cache.ValidationLevel)

		return CacheTemplateInventory{}, errors.New(errFmtInvalidCacheLevel)
	}

	return CacheTemplateInventory{
		Usage:               UsageLevelEnabled,
		Version:             consts.GradleRemoteBuildCachePluginDepVersion,
		EndpointURLWithPort: cacheEndpointURL,
		IsPushEnabled:       params.Cache.PushEnabled,
		ValidationLevel:     params.Cache.ValidationLevel,
	}, nil
}

func (params ActivateGradleParams) analyticsTemplateInventory(
	logger log.Logger,
	optedOut bool,
	envs map[string]string,
) (AnalyticsTemplateInventory, error) {
	// Checked in every mode, so a bad value can't pass locally and fail once a CI benchmark turns analytics on.
	endpoints, overridden, err := params.Analytics.endpoints(envs)
	if err != nil {
		return AnalyticsTemplateInventory{}, err
	}

	if optedOut {
		logger.Infof("(i) Analytics plugin usage: %+v (project opted out)", UsageLevelNone)

		return AnalyticsTemplateInventory{
			Usage: UsageLevelNone,
		}, nil
	}

	if !params.Analytics.JustDependency && !params.Analytics.Enabled {
		logger.Infof("(i) Analytics plugin usage: %+v", UsageLevelNone)

		return AnalyticsTemplateInventory{
			Usage: UsageLevelNone,
		}, nil
	}

	if params.Analytics.JustDependency && !params.Analytics.Enabled {
		logger.Infof("(i) Analytics plugin usage: %+v", UsageLevelDependency)

		return AnalyticsTemplateInventory{
			Usage:   UsageLevelDependency,
			Version: consts.GradleAnalyticsPluginDepVersion,
		}, nil
	}

	logger.Infof("(i) Analytics plugin usage: %+v", UsageLevelEnabled)

	endpoints.Usage = UsageLevelEnabled
	endpoints.Version = consts.GradleAnalyticsPluginDepVersion

	if overridden {
		logger.Infof("(i) Analytics endpoints: %s:%d, %s, %s", endpoints.Endpoint, endpoints.Port, endpoints.HTTPEndpoint, endpoints.GRPCEndpoint)
	}

	return endpoints, nil
}

// endpoints returns the Bitrise analytics endpoints with the given overrides applied, and whether any was given.
func (analytics AnalyticsParams) endpoints(envs map[string]string) (AnalyticsTemplateInventory, bool, error) {
	inventory := AnalyticsTemplateInventory{
		Endpoint:     common.ServicesURL(consts.GradleAnalyticsEndpoint, envs),
		Port:         consts.GradleAnalyticsPort,
		HTTPEndpoint: common.ServicesURL(consts.GradleAnalyticsHTTPEndpoint, envs),
		GRPCEndpoint: common.ServicesURL(consts.GradleAnalyticsGRPCEndpoint, envs),
	}

	endpoint := strings.TrimSpace(analytics.Endpoint)
	httpEndpoint := strings.TrimSpace(analytics.HTTPEndpoint)
	grpcEndpoint := strings.TrimSpace(analytics.GRPCEndpoint)

	if endpoint != "" {
		host, port, err := parseHostPort(endpoint)
		if err != nil {
			return AnalyticsTemplateInventory{}, false, fmt.Errorf("analytics endpoint: %w", err)
		}

		inventory.Endpoint, inventory.Port = host, port
	}

	if httpEndpoint != "" {
		httpEndpoint = strings.TrimRight(httpEndpoint, "/")
		if err := validateHTTPEndpoint(httpEndpoint); err != nil {
			return AnalyticsTemplateInventory{}, false, fmt.Errorf("analytics HTTP endpoint: %w", err)
		}

		inventory.HTTPEndpoint = httpEndpoint
	}

	if grpcEndpoint != "" {
		if err := validateGRPCEndpoint(grpcEndpoint); err != nil {
			return AnalyticsTemplateInventory{}, false, fmt.Errorf("analytics gRPC endpoint: %w", err)
		}

		inventory.GRPCEndpoint = grpcEndpoint
	}

	return inventory, endpoint != "" || httpEndpoint != "" || grpcEndpoint != "", nil
}

// parseHostPort reads the plugin's event endpoint, which it splits on ':', so IPv6 literals can't work.
func parseHostPort(endpoint string) (string, int, error) {
	if err := checkKotlinSafe(endpoint); err != nil {
		return "", 0, err
	}

	host, portText, err := net.SplitHostPort(endpoint)
	if err != nil {
		return "", 0, fmt.Errorf("%q isn't host:port: %w", endpoint, err)
	}

	if host == "" || strings.ContainsAny(host, ":/@ \t") {
		return "", 0, fmt.Errorf("%q needs a host name or IPv4 address before the port", endpoint)
	}

	port, err := parsePort(portText)
	if err != nil {
		return "", 0, fmt.Errorf("%q: %w", endpoint, err)
	}

	return host, port, nil
}

func validateHTTPEndpoint(endpoint string) error {
	if err := checkKotlinSafe(endpoint); err != nil {
		return err
	}

	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("%q isn't a URL: %w", endpoint, err)
	}

	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return fmt.Errorf("%q isn't an http:// or https:// URL with a host", endpoint)
	}

	// Activation logs the endpoints, so credentials in them would end up in build logs.
	if u.User != nil {
		return errEndpointCredentials
	}

	// The plugin appends a path, which a query or fragment would swallow.
	if strings.ContainsAny(endpoint, "?#") {
		return fmt.Errorf("%q can't have a query or fragment", endpoint)
	}

	if _, port, err := net.SplitHostPort(u.Host); err == nil {
		if _, err := parsePort(port); err != nil {
			return fmt.Errorf("%q: %w", endpoint, err)
		}
	}

	return nil
}

func validateGRPCEndpoint(endpoint string) error {
	if err := checkKotlinSafe(endpoint); err != nil {
		return err
	}

	withScheme := endpoint
	if !strings.Contains(endpoint, "://") {
		// The plugin prepends grpc:// itself.
		withScheme = "grpc://" + endpoint
	}

	u, err := url.Parse(withScheme)
	if err != nil {
		return fmt.Errorf("%q isn't a URL: %w", endpoint, err)
	}

	if (u.Scheme != "grpc" && u.Scheme != "grpcs") || u.Hostname() == "" {
		return fmt.Errorf("%q isn't host:port or a grpc:// or grpcs:// URL with a host", endpoint)
	}

	if u.User != nil {
		return errEndpointCredentials
	}

	if !javaURIHost(u) {
		return fmt.Errorf("%q needs a host name java.net.URI accepts, and an IPv6 address in brackets", endpoint)
	}

	if _, err := parsePort(u.Port()); err != nil {
		return fmt.Errorf("%q: %w", endpoint, err)
	}

	return nil
}

// Echoing the URL would print the password into build logs.
var errEndpointCredentials = errors.New("an analytics endpoint can't have credentials")

// hostLabel is an RFC 2396 domain label, the only kind java.net.URI reads a host from.
var hostLabel = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?$`)

// javaURIHost reports whether java.net.URI, which the plugin parses the gRPC endpoint with, finds a host in u.
func javaURIHost(u *url.URL) bool {
	host := u.Hostname()
	if strings.Contains(host, ":") {
		return strings.HasPrefix(u.Host, "[")
	}

	if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
		return true
	}

	labels := strings.Split(strings.TrimSuffix(host, "."), ".")
	for _, label := range labels {
		if !hostLabel.MatchString(label) {
			return false
		}
	}

	top := labels[len(labels)-1]

	return top[0] >= 'A' && top[0] <= 'Z' || top[0] >= 'a' && top[0] <= 'z'
}

func parsePort(text string) (int, error) {
	port, err := strconv.Atoi(text)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("needs a port from 1 to 65535, got %q", text)
	}

	return port, nil
}

// checkKotlinSafe rejects what would break the Kotlin string literal the init script renders the value into.
func checkKotlinSafe(value string) error {
	if strings.ContainsAny(value, "\"\\$\r\n") {
		return fmt.Errorf("%q can't contain \", \\, $ or a line break", value)
	}

	return nil
}

func (params ActivateGradleParams) testDistroTemplateInventory(
	logger log.Logger,
	isDebug bool,
) (TestDistroTemplateInventory, error) {
	if !params.TestDistro.JustDependency && !params.TestDistro.Enabled {
		logger.Infof("(i) Test distribution plugin usage: %+v", UsageLevelNone)

		return TestDistroTemplateInventory{
			Usage: UsageLevelNone,
		}, nil
	}

	if params.TestDistro.JustDependency && !params.TestDistro.Enabled {
		logger.Infof("(i) Test distribution plugin usage: %+v", UsageLevelDependency)

		return TestDistroTemplateInventory{
			Usage:   UsageLevelDependency,
			Version: consts.GradleTestDistributionPluginDepVersion,
		}, nil
	}

	if strings.TrimSpace(params.TestDistro.PoolName) == "" {
		return TestDistroTemplateInventory{}, errors.New(errFmtTestDistroPoolName)
	}

	logger.Infof("(i) Test distribution plugin usage: %+v", UsageLevelEnabled)

	logLevel := "warning"
	if isDebug {
		logLevel = "debug"
	}

	return TestDistroTemplateInventory{
		Usage:           UsageLevelEnabled,
		Version:         consts.GradleTestDistributionPluginDepVersion,
		Endpoint:        consts.GradleTestDistributionEndpoint,
		KvEndpoint:      consts.GradleTestDistributionKvEndpoint,
		Port:            consts.GradleTestDistributionPort,
		LogLevel:        logLevel,
		ShardSize:       params.TestDistro.ShardSize,
		TestSearchDepth: params.TestDistro.TestSearchDepth,
		PoolName:        strings.TrimSpace(params.TestDistro.PoolName),
	}, nil
}
