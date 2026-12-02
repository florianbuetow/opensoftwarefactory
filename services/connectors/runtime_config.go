package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

type rawEventViewerSettings struct {
	MaxRows  *int `yaml:"max_rows"`
	MaxBytes *int `yaml:"max_bytes"`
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
	PollIntervalSeconds     *int    `yaml:"poll_interval_seconds"`
	APITimeoutSeconds       *int    `yaml:"api_timeout_seconds"`
	TokenRefreshSkewSeconds *int    `yaml:"token_refresh_skew_seconds"`
	SyncLookbackSeconds     *int    `yaml:"sync_lookback_seconds"`
	IntentTTLSeconds        *int    `yaml:"intent_ttl_seconds"`
	MentionHandle           *string `yaml:"mention_handle"`
	MaxActiveIntents        *int    `yaml:"max_active_intents"`
	MaxUploadPackProbeBytes *int    `yaml:"max_upload_pack_probe_bytes"`
	MaxMCPBodyBytes         *int    `yaml:"max_mcp_body_bytes"`
}

type connectorFileConfig struct {
	EventViewer rawEventViewerSettings `yaml:"event_viewer"`
	DevPod      rawDevPodSettings      `yaml:"devpod"`
	GitHub      rawGitHubSettings      `yaml:"github"`
}

type connectorRuntimeConfig struct {
	DevPodDefaultTimeoutMode      string
	GitHubMentionHandle           string
	DevPodLimits                  devPodLimitsConfig
	ViewerMaxRows                 int
	ViewerMaxBytes                int
	WorkPort                      int
	HelperPort                    int
	DevPodDefaultTimeoutSeconds   int
	GitHubPollIntervalSeconds     int
	GitHubAPITimeoutSeconds       int
	GitHubTokenRefreshSkewSeconds int
	GitHubSyncLookbackSeconds     int
	GitHubIntentTTLSeconds        int
	GitHubMaxActiveIntents        int
	GitHubMaxUploadPackProbeBytes int
	GitHubMaxMCPBodyBytes         int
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
		val, valErr := requiredConnectorInt(spec.ptr, spec.key)
		if valErr != nil {
			return devPodLimitsConfig{}, valErr
		}
		if val <= 0 {
			return devPodLimitsConfig{}, fmt.Errorf("%s must be positive", spec.key)
		}
		*spec.dst = val
	}
	return out, nil
}

func (c *connectorFileConfig) resolve() (connectorRuntimeConfig, error) {
	viewerMaxRows, err := c.ViewerMaxRows()
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	viewerMaxBytes, err := c.ViewerMaxBytes()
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
	pollSeconds, err := requiredConnectorInt(c.GitHub.PollIntervalSeconds, "github.poll_interval_seconds")
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	apiTimeoutSeconds, err := requiredConnectorInt(c.GitHub.APITimeoutSeconds, "github.api_timeout_seconds")
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	skewSeconds, err := requiredConnectorInt(c.GitHub.TokenRefreshSkewSeconds, "github.token_refresh_skew_seconds")
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	lookbackSeconds, err := requiredConnectorInt(c.GitHub.SyncLookbackSeconds, "github.sync_lookback_seconds")
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	intentTTLSeconds, err := requiredConnectorInt(c.GitHub.IntentTTLSeconds, "github.intent_ttl_seconds")
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	mentionHandle, err := requiredConnectorString(c.GitHub.MentionHandle, "github.mention_handle")
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	maxActiveIntents, err := requiredConnectorInt(c.GitHub.MaxActiveIntents, "github.max_active_intents")
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	maxProbeBytes, err := requiredConnectorInt(c.GitHub.MaxUploadPackProbeBytes, "github.max_upload_pack_probe_bytes")
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	maxMCPBytes, err := requiredConnectorInt(c.GitHub.MaxMCPBodyBytes, "github.max_mcp_body_bytes")
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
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
	for _, item := range []struct {
		name string
		val  int
	}{
		{"github.poll_interval_seconds", pollSeconds},
		{"github.api_timeout_seconds", apiTimeoutSeconds},
		{"github.token_refresh_skew_seconds", skewSeconds},
		{"github.sync_lookback_seconds", lookbackSeconds},
		{"github.intent_ttl_seconds", intentTTLSeconds},
		{"github.max_active_intents", maxActiveIntents},
		{"github.max_upload_pack_probe_bytes", maxProbeBytes},
		{"github.max_mcp_body_bytes", maxMCPBytes},
	} {
		if item.val <= 0 {
			return connectorRuntimeConfig{}, fmt.Errorf("%s must be positive", item.name)
		}
	}
	if !strings.HasPrefix(mentionHandle, "@") || len(mentionHandle) < 2 || strings.ContainsAny(mentionHandle, " \t\n\r") {
		return connectorRuntimeConfig{}, fmt.Errorf("github.mention_handle must start with @ and contain no whitespace")
	}
	return connectorRuntimeConfig{
		ViewerMaxRows:                 viewerMaxRows,
		ViewerMaxBytes:                viewerMaxBytes,
		WorkPort:                      workPort,
		HelperPort:                    helperPort,
		DevPodDefaultTimeoutSeconds:   defaultTimeoutSeconds,
		DevPodDefaultTimeoutMode:      defaultTimeoutMode,
		DevPodLimits:                  devPodLimits,
		GitHubPollIntervalSeconds:     pollSeconds,
		GitHubAPITimeoutSeconds:       apiTimeoutSeconds,
		GitHubTokenRefreshSkewSeconds: skewSeconds,
		GitHubSyncLookbackSeconds:     lookbackSeconds,
		GitHubIntentTTLSeconds:        intentTTLSeconds,
		GitHubMentionHandle:           mentionHandle,
		GitHubMaxActiveIntents:        maxActiveIntents,
		GitHubMaxUploadPackProbeBytes: maxProbeBytes,
		GitHubMaxMCPBodyBytes:         maxMCPBytes,
	}, nil
}
