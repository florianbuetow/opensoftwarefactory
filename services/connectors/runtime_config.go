package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

type rawServerSettings struct {
	ReadHeaderTimeoutSeconds        *int   `yaml:"read_header_timeout_seconds"`
	IdleTimeoutSeconds              *int   `yaml:"idle_timeout_seconds"`
	ShutdownTimeoutSeconds          *int   `yaml:"shutdown_timeout_seconds"`
	TelemetryShutdownTimeoutSeconds *int   `yaml:"telemetry_shutdown_timeout_seconds"`
	HTTPClientTimeoutSeconds        *int   `yaml:"http_client_timeout_seconds"`
	KubeTimeoutSeconds              *int   `yaml:"kube_timeout_seconds"`
	MaxRequestBodyBytes             *int64 `yaml:"max_request_body_bytes"`
	BlobMaxBytes                    *int64 `yaml:"blob_max_bytes"`
	BlobListMaxBytes                *int64 `yaml:"blob_list_max_bytes"`
	KubeMaxResponseBytes            *int64 `yaml:"kube_max_response_bytes"`
	GitHostMaxResponseBytes         *int64 `yaml:"git_host_max_response_bytes"`
	SkillErrorMaxBytes              *int64 `yaml:"skill_error_max_bytes"`
	RetryIntervalSeconds            *int   `yaml:"retry_interval_seconds"`
	StreamWaitIntervalSeconds       *int   `yaml:"stream_wait_interval_seconds"`
	CommandRulesCacheTTLSeconds     *int   `yaml:"command_rules_cache_ttl_seconds"`
}

type connectorServerConfig struct {
	ReadHeaderTimeout        time.Duration
	IdleTimeout              time.Duration
	ShutdownTimeout          time.Duration
	TelemetryShutdownTimeout time.Duration
	HTTPClientTimeout        time.Duration
	KubeTimeout              time.Duration
	RetryInterval            time.Duration
	StreamWaitInterval       time.Duration
	CommandRulesCacheTTL     time.Duration
	MaxRequestBodyBytes      int64
	BlobMaxBytes             int64
	BlobListMaxBytes         int64
	KubeMaxResponseBytes     int64
	GitHostMaxResponseBytes  int64
	SkillErrorMaxBytes       int64
}

type rawEventViewerSettings struct {
	MaxRows                *int     `yaml:"max_rows"`
	MaxBytes               *int     `yaml:"max_bytes"`
	SessionTTLSeconds      *int     `yaml:"session_ttl_seconds"`
	CleanupIntervalSeconds *int     `yaml:"cleanup_interval_seconds"`
	FetchWaitSeconds       *float64 `yaml:"fetch_wait_seconds"`
}

const (
	timeoutModeAfterStart     = "after_start"
	timeoutModeSinceLastUsage = "since_last_usage"
)

func validTimeoutMode(mode string) bool {
	return mode == timeoutModeAfterStart || mode == timeoutModeSinceLastUsage
}

type rawDevPodSettings struct {
	WorkPort                     *int    `yaml:"work_port"`
	HelperPort                   *int    `yaml:"helper_port"`
	DefaultTimeoutSeconds        *int    `yaml:"default_timeout_seconds"`
	DefaultTimeoutMode           *string `yaml:"default_timeout_mode"`
	BindHost                     *string `yaml:"bind_host"`
	MaxBodyBytes                 *int    `yaml:"max_body_bytes"`
	WorkUID                      *int    `yaml:"work_uid"`
	GuardUID                     *int    `yaml:"guard_uid"`
	WorkGID                      *int    `yaml:"work_gid"`
	GitTimeoutSeconds            *int    `yaml:"git_timeout_seconds"`
	GitViewLimit                 *int    `yaml:"git_view_limit"`
	OutputLimit                  *int    `yaml:"output_limit"`
	CommandDefaultTimeoutSeconds *int    `yaml:"command_default_timeout_seconds"`
	CommandMaxTimeoutSeconds     *int    `yaml:"command_max_timeout_seconds"`
	SearchMaxMatches             *int    `yaml:"search_max_matches"`
	ListMaxEntries               *int    `yaml:"list_max_entries"`
	ReadLimit                    *int    `yaml:"read_limit"`
	MatchTextLimit               *int    `yaml:"match_text_limit"`
	SearchTimeoutSeconds         *int    `yaml:"search_timeout_seconds"`
	PollIntervalSeconds          *int    `yaml:"poll_interval_seconds"`
	MaxResponseBytes             *int64  `yaml:"max_response_bytes"`
	OpTimeoutSeconds             *int    `yaml:"op_timeout_seconds"`
	HelperTimeoutSeconds         *int    `yaml:"helper_timeout_seconds"`
	SaveTimeoutSeconds           *int    `yaml:"save_timeout_seconds"`
	CreateWaitGraceSeconds       *int    `yaml:"create_wait_grace_seconds"`
	DiscardTimeoutSeconds        *int    `yaml:"discard_timeout_seconds"`
	HealthTimeoutSeconds         *int    `yaml:"health_timeout_seconds"`
	StaleCreationGraceSeconds    *int    `yaml:"stale_creation_grace_seconds"`
}

type devPodLimitsConfig struct {
	BindHost                     string
	MaxBodyBytes                 int
	WorkUID                      int
	GuardUID                     int
	WorkGID                      int
	GitTimeoutSeconds            int
	GitViewLimit                 int
	OutputLimit                  int
	CommandDefaultTimeoutSeconds int
	CommandMaxTimeoutSeconds     int
	SearchMaxMatches             int
	ListMaxEntries               int
	ReadLimit                    int
	MatchTextLimit               int
	SearchTimeoutSeconds         int
}

type rawGitHubSettings struct {
	PollIntervalSeconds         *int    `yaml:"poll_interval_seconds"`
	APITimeoutSeconds           *int    `yaml:"api_timeout_seconds"`
	TokenRefreshSkewSeconds     *int    `yaml:"token_refresh_skew_seconds"`
	SyncLookbackSeconds         *int    `yaml:"sync_lookback_seconds"`
	IntentTTLSeconds            *int    `yaml:"intent_ttl_seconds"`
	MentionHandle               *string `yaml:"mention_handle"`
	MaxActiveIntents            *int    `yaml:"max_active_intents"`
	MaxUploadPackProbeBytes     *int    `yaml:"max_upload_pack_probe_bytes"`
	MaxMCPBodyBytes             *int    `yaml:"max_mcp_body_bytes"`
	JWTClockSkewSeconds         *int    `yaml:"jwt_clock_skew_seconds"`
	JWTTTLSeconds               *int    `yaml:"jwt_ttl_seconds"`
	TokenDefaultTTLSeconds      *int    `yaml:"token_default_ttl_seconds"`
	EventDedupeWindowSeconds    *int    `yaml:"event_dedupe_window_seconds"`
	RateLimitDefaultWaitSeconds *int    `yaml:"rate_limit_default_wait_seconds"`
	MaxAPIResponseBytes         *int64  `yaml:"max_api_response_bytes"`
	MaxRepoMetadataBytes        *int64  `yaml:"max_repo_metadata_bytes"`
	MaxBranchResponseBytes      *int64  `yaml:"max_branch_response_bytes"`
	MaxWebhookBodyBytes         *int64  `yaml:"max_webhook_body_bytes"`
	MaxMCPErrorBytes            *int64  `yaml:"max_mcp_error_bytes"`
}

type connectorFileConfig struct {
	Server      rawServerSettings      `yaml:"server"`
	EventViewer rawEventViewerSettings `yaml:"event_viewer"`
	DevPod      rawDevPodSettings      `yaml:"devpod"`
	GitHub      rawGitHubSettings      `yaml:"github"`
}

type connectorRuntimeConfig struct {
	Server                        connectorServerConfig
	DevPodDefaultTimeoutMode      string
	GitHubMentionHandle           string
	DevPodLimits                  devPodLimitsConfig
	ViewerMaxRows                 int
	ViewerMaxBytes                int
	ViewerSessionTTLSeconds       int
	ViewerCleanupIntervalSeconds  int
	ViewerFetchWaitSeconds        float64
	WorkPort                      int
	HelperPort                    int
	DevPodDefaultTimeoutSeconds   int
	DevPodPollIntervalSeconds     int
	DevPodMaxResponseBytes        int64
	DevPodOpTimeoutSeconds        int
	DevPodHelperTimeoutSeconds    int
	DevPodSaveTimeoutSeconds      int
	DevPodCreateWaitGraceSeconds  int
	DevPodDiscardTimeoutSeconds   int
	DevPodHealthTimeoutSeconds    int
	DevPodStaleCreationGraceSecs  int
	GitHubPollIntervalSeconds     int
	GitHubAPITimeoutSeconds       int
	GitHubTokenRefreshSkewSeconds int
	GitHubSyncLookbackSeconds     int
	GitHubIntentTTLSeconds        int
	GitHubMaxActiveIntents        int
	GitHubMaxUploadPackProbeBytes int
	GitHubMaxMCPBodyBytes         int
	GitHubJWTClockSkewSeconds     int
	GitHubJWTTTLSeconds           int
	GitHubTokenDefaultTTLSeconds  int
	GitHubEventDedupeWindowSecs   int
	GitHubRateLimitDefaultWaitSec int
	GitHubMaxAPIResponseBytes     int64
	GitHubMaxRepoMetadataBytes    int64
	GitHubMaxBranchResponseBytes  int64
	GitHubMaxWebhookBodyBytes     int64
	GitHubMaxMCPErrorBytes        int64
}

func loadConnectorConfig(path string) (_ connectorFileConfig, err error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return connectorFileConfig{}, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	var c connectorFileConfig
	decoder := yaml.NewDecoder(f)
	decoder.KnownFields(true)
	if err := decoder.Decode(&c); err != nil {
		return connectorFileConfig{}, fmt.Errorf("invalid YAML configuration: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return connectorFileConfig{}, fmt.Errorf("configuration must contain one YAML document")
	}
	return c, nil
}

func requiredConnectorInt(value *int, key string) (int, error) {
	if value == nil {
		return 0, fmt.Errorf("missing required configuration key %s", key)
	}
	return *value, nil
}

func requiredPositiveInt(value *int, key string) (int, error) {
	v, err := requiredConnectorInt(value, key)
	if err != nil {
		return 0, err
	}
	if v <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return v, nil
}

func requiredPositiveInt64(value *int64, key string) (int64, error) {
	if value == nil {
		return 0, fmt.Errorf("missing required configuration key %s", key)
	}
	if *value <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return *value, nil
}

func requiredPositiveFloat64(value *float64, key string) (float64, error) {
	if value == nil {
		return 0, fmt.Errorf("missing required configuration key %s", key)
	}
	if *value <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return *value, nil
}

func requiredConnectorString(value *string, key string) (string, error) {
	if value == nil {
		return "", fmt.Errorf("missing required configuration key %s", key)
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return "", fmt.Errorf("%s must not be empty", key)
	}
	return trimmed, nil
}

func (c *connectorFileConfig) ViewerMaxRows() (int, error) {
	return requiredConnectorInt(c.EventViewer.MaxRows, "event_viewer.max_rows")
}

func (c *connectorFileConfig) ViewerMaxBytes() (int, error) {
	return requiredConnectorInt(c.EventViewer.MaxBytes, "event_viewer.max_bytes")
}

func (c *connectorFileConfig) WorkPort() (int, error) {
	return requiredConnectorInt(c.DevPod.WorkPort, "devpod.work_port")
}

func (c *connectorFileConfig) HelperPort() (int, error) {
	return requiredConnectorInt(c.DevPod.HelperPort, "devpod.helper_port")
}

func (c *connectorFileConfig) DevPodDefaultTimeoutSeconds() (int, error) {
	return requiredConnectorInt(c.DevPod.DefaultTimeoutSeconds, "devpod.default_timeout_seconds")
}

func (c *connectorFileConfig) DevPodDefaultTimeoutMode() (string, error) {
	return requiredConnectorString(c.DevPod.DefaultTimeoutMode, "devpod.default_timeout_mode")
}

func (c *connectorFileConfig) resolveServer() (connectorServerConfig, error) {
	var out connectorServerConfig
	for _, spec := range []struct {
		ptr *int
		dst *time.Duration
		key string
	}{
		{c.Server.ReadHeaderTimeoutSeconds, &out.ReadHeaderTimeout, "server.read_header_timeout_seconds"},
		{c.Server.IdleTimeoutSeconds, &out.IdleTimeout, "server.idle_timeout_seconds"},
		{c.Server.ShutdownTimeoutSeconds, &out.ShutdownTimeout, "server.shutdown_timeout_seconds"},
		{c.Server.TelemetryShutdownTimeoutSeconds, &out.TelemetryShutdownTimeout, "server.telemetry_shutdown_timeout_seconds"},
		{c.Server.HTTPClientTimeoutSeconds, &out.HTTPClientTimeout, "server.http_client_timeout_seconds"},
		{c.Server.KubeTimeoutSeconds, &out.KubeTimeout, "server.kube_timeout_seconds"},
		{c.Server.RetryIntervalSeconds, &out.RetryInterval, "server.retry_interval_seconds"},
		{c.Server.StreamWaitIntervalSeconds, &out.StreamWaitInterval, "server.stream_wait_interval_seconds"},
		{c.Server.CommandRulesCacheTTLSeconds, &out.CommandRulesCacheTTL, "server.command_rules_cache_ttl_seconds"},
	} {
		secs, err := requiredPositiveInt(spec.ptr, spec.key)
		if err != nil {
			return connectorServerConfig{}, err
		}
		*spec.dst = time.Duration(secs) * time.Second
	}
	for _, spec := range []struct {
		ptr *int64
		dst *int64
		key string
	}{
		{c.Server.MaxRequestBodyBytes, &out.MaxRequestBodyBytes, "server.max_request_body_bytes"},
		{c.Server.BlobMaxBytes, &out.BlobMaxBytes, "server.blob_max_bytes"},
		{c.Server.BlobListMaxBytes, &out.BlobListMaxBytes, "server.blob_list_max_bytes"},
		{c.Server.KubeMaxResponseBytes, &out.KubeMaxResponseBytes, "server.kube_max_response_bytes"},
		{c.Server.GitHostMaxResponseBytes, &out.GitHostMaxResponseBytes, "server.git_host_max_response_bytes"},
		{c.Server.SkillErrorMaxBytes, &out.SkillErrorMaxBytes, "server.skill_error_max_bytes"},
	} {
		val, err := requiredPositiveInt64(spec.ptr, spec.key)
		if err != nil {
			return connectorServerConfig{}, err
		}
		*spec.dst = val
	}
	return out, nil
}

func (c *connectorFileConfig) resolveDevPodLimits() (devPodLimitsConfig, error) {
	bindHost, err := requiredConnectorString(c.DevPod.BindHost, "devpod.bind_host")
	if err != nil {
		return devPodLimitsConfig{}, err
	}
	type intSpec struct {
		ptr *int
		dst *int
		key string
	}
	var out devPodLimitsConfig
	out.BindHost = bindHost
	for _, spec := range []intSpec{
		{c.DevPod.MaxBodyBytes, &out.MaxBodyBytes, "devpod.max_body_bytes"},
		{c.DevPod.WorkUID, &out.WorkUID, "devpod.work_uid"},
		{c.DevPod.GuardUID, &out.GuardUID, "devpod.guard_uid"},
		{c.DevPod.WorkGID, &out.WorkGID, "devpod.work_gid"},
		{c.DevPod.GitTimeoutSeconds, &out.GitTimeoutSeconds, "devpod.git_timeout_seconds"},
		{c.DevPod.GitViewLimit, &out.GitViewLimit, "devpod.git_view_limit"},
		{c.DevPod.OutputLimit, &out.OutputLimit, "devpod.output_limit"},
		{c.DevPod.CommandDefaultTimeoutSeconds, &out.CommandDefaultTimeoutSeconds, "devpod.command_default_timeout_seconds"},
		{c.DevPod.CommandMaxTimeoutSeconds, &out.CommandMaxTimeoutSeconds, "devpod.command_max_timeout_seconds"},
		{c.DevPod.SearchMaxMatches, &out.SearchMaxMatches, "devpod.search_max_matches"},
		{c.DevPod.ListMaxEntries, &out.ListMaxEntries, "devpod.list_max_entries"},
		{c.DevPod.ReadLimit, &out.ReadLimit, "devpod.read_limit"},
		{c.DevPod.MatchTextLimit, &out.MatchTextLimit, "devpod.match_text_limit"},
		{c.DevPod.SearchTimeoutSeconds, &out.SearchTimeoutSeconds, "devpod.search_timeout_seconds"},
	} {
		val, valErr := requiredPositiveInt(spec.ptr, spec.key)
		if valErr != nil {
			return devPodLimitsConfig{}, valErr
		}
		*spec.dst = val
	}
	return out, nil
}

func (c *connectorFileConfig) resolve() (connectorRuntimeConfig, error) {
	serverCfg, err := c.resolveServer()
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	viewerMaxRows, err := c.ViewerMaxRows()
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	viewerMaxBytes, err := c.ViewerMaxBytes()
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	viewerSessionTTL, err := requiredPositiveInt(c.EventViewer.SessionTTLSeconds, "event_viewer.session_ttl_seconds")
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	viewerCleanupInterval, err := requiredPositiveInt(c.EventViewer.CleanupIntervalSeconds, "event_viewer.cleanup_interval_seconds")
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	viewerFetchWait, err := requiredPositiveFloat64(c.EventViewer.FetchWaitSeconds, "event_viewer.fetch_wait_seconds")
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	workPort, err := c.WorkPort()
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	helperPort, err := c.HelperPort()
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	defaultTimeoutSeconds, err := c.DevPodDefaultTimeoutSeconds()
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	defaultTimeoutMode, err := c.DevPodDefaultTimeoutMode()
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	devPodLimits, err := c.resolveDevPodLimits()
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	out := connectorRuntimeConfig{
		Server:                       serverCfg,
		ViewerMaxRows:                viewerMaxRows,
		ViewerMaxBytes:               viewerMaxBytes,
		ViewerSessionTTLSeconds:      viewerSessionTTL,
		ViewerCleanupIntervalSeconds: viewerCleanupInterval,
		ViewerFetchWaitSeconds:       viewerFetchWait,
		WorkPort:                     workPort,
		HelperPort:                   helperPort,
		DevPodDefaultTimeoutSeconds:  defaultTimeoutSeconds,
		DevPodDefaultTimeoutMode:     defaultTimeoutMode,
		DevPodLimits:                 devPodLimits,
	}
	for _, spec := range []struct {
		ptr *int
		dst *int
		key string
	}{
		{c.DevPod.PollIntervalSeconds, &out.DevPodPollIntervalSeconds, "devpod.poll_interval_seconds"},
		{c.DevPod.OpTimeoutSeconds, &out.DevPodOpTimeoutSeconds, "devpod.op_timeout_seconds"},
		{c.DevPod.HelperTimeoutSeconds, &out.DevPodHelperTimeoutSeconds, "devpod.helper_timeout_seconds"},
		{c.DevPod.SaveTimeoutSeconds, &out.DevPodSaveTimeoutSeconds, "devpod.save_timeout_seconds"},
		{c.DevPod.CreateWaitGraceSeconds, &out.DevPodCreateWaitGraceSeconds, "devpod.create_wait_grace_seconds"},
		{c.DevPod.DiscardTimeoutSeconds, &out.DevPodDiscardTimeoutSeconds, "devpod.discard_timeout_seconds"},
		{c.DevPod.HealthTimeoutSeconds, &out.DevPodHealthTimeoutSeconds, "devpod.health_timeout_seconds"},
		{c.DevPod.StaleCreationGraceSeconds, &out.DevPodStaleCreationGraceSecs, "devpod.stale_creation_grace_seconds"},
		{c.GitHub.PollIntervalSeconds, &out.GitHubPollIntervalSeconds, "github.poll_interval_seconds"},
		{c.GitHub.APITimeoutSeconds, &out.GitHubAPITimeoutSeconds, "github.api_timeout_seconds"},
		{c.GitHub.TokenRefreshSkewSeconds, &out.GitHubTokenRefreshSkewSeconds, "github.token_refresh_skew_seconds"},
		{c.GitHub.SyncLookbackSeconds, &out.GitHubSyncLookbackSeconds, "github.sync_lookback_seconds"},
		{c.GitHub.IntentTTLSeconds, &out.GitHubIntentTTLSeconds, "github.intent_ttl_seconds"},
		{c.GitHub.MaxActiveIntents, &out.GitHubMaxActiveIntents, "github.max_active_intents"},
		{c.GitHub.MaxUploadPackProbeBytes, &out.GitHubMaxUploadPackProbeBytes, "github.max_upload_pack_probe_bytes"},
		{c.GitHub.MaxMCPBodyBytes, &out.GitHubMaxMCPBodyBytes, "github.max_mcp_body_bytes"},
		{c.GitHub.JWTClockSkewSeconds, &out.GitHubJWTClockSkewSeconds, "github.jwt_clock_skew_seconds"},
		{c.GitHub.JWTTTLSeconds, &out.GitHubJWTTTLSeconds, "github.jwt_ttl_seconds"},
		{c.GitHub.TokenDefaultTTLSeconds, &out.GitHubTokenDefaultTTLSeconds, "github.token_default_ttl_seconds"},
		{c.GitHub.EventDedupeWindowSeconds, &out.GitHubEventDedupeWindowSecs, "github.event_dedupe_window_seconds"},
		{c.GitHub.RateLimitDefaultWaitSeconds, &out.GitHubRateLimitDefaultWaitSec, "github.rate_limit_default_wait_seconds"},
	} {
		val, valErr := requiredPositiveInt(spec.ptr, spec.key)
		if valErr != nil {
			return connectorRuntimeConfig{}, valErr
		}
		*spec.dst = val
	}
	for _, spec := range []struct {
		ptr *int64
		dst *int64
		key string
	}{
		{c.DevPod.MaxResponseBytes, &out.DevPodMaxResponseBytes, "devpod.max_response_bytes"},
		{c.GitHub.MaxAPIResponseBytes, &out.GitHubMaxAPIResponseBytes, "github.max_api_response_bytes"},
		{c.GitHub.MaxRepoMetadataBytes, &out.GitHubMaxRepoMetadataBytes, "github.max_repo_metadata_bytes"},
		{c.GitHub.MaxBranchResponseBytes, &out.GitHubMaxBranchResponseBytes, "github.max_branch_response_bytes"},
		{c.GitHub.MaxWebhookBodyBytes, &out.GitHubMaxWebhookBodyBytes, "github.max_webhook_body_bytes"},
		{c.GitHub.MaxMCPErrorBytes, &out.GitHubMaxMCPErrorBytes, "github.max_mcp_error_bytes"},
	} {
		val, valErr := requiredPositiveInt64(spec.ptr, spec.key)
		if valErr != nil {
			return connectorRuntimeConfig{}, valErr
		}
		*spec.dst = val
	}
	mentionHandle, err := requiredConnectorString(c.GitHub.MentionHandle, "github.mention_handle")
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	out.GitHubMentionHandle = mentionHandle
	if viewerMaxRows <= 0 {
		return connectorRuntimeConfig{}, fmt.Errorf("event_viewer.max_rows must be positive")
	}
	if viewerMaxBytes <= 0 {
		return connectorRuntimeConfig{}, fmt.Errorf("event_viewer.max_bytes must be positive")
	}
	if workPort < 1 || workPort > 65535 {
		return connectorRuntimeConfig{}, fmt.Errorf("devpod.work_port must be between 1 and 65535")
	}
	if helperPort < 1 || helperPort > 65535 {
		return connectorRuntimeConfig{}, fmt.Errorf("devpod.helper_port must be between 1 and 65535")
	}
	if workPort == helperPort {
		return connectorRuntimeConfig{}, fmt.Errorf("devpod.work_port and devpod.helper_port must differ")
	}
	if defaultTimeoutSeconds <= 0 {
		return connectorRuntimeConfig{}, fmt.Errorf("devpod.default_timeout_seconds must be positive")
	}
	if !validTimeoutMode(defaultTimeoutMode) {
		return connectorRuntimeConfig{}, fmt.Errorf("devpod.default_timeout_mode must be %q or %q", timeoutModeAfterStart, timeoutModeSinceLastUsage)
	}
	if !strings.HasPrefix(mentionHandle, "@") || len(mentionHandle) < 2 || strings.ContainsAny(mentionHandle, " \t\n\r") {
		return connectorRuntimeConfig{}, fmt.Errorf("github.mention_handle must start with @ and contain no whitespace")
	}
	return out, nil
}
