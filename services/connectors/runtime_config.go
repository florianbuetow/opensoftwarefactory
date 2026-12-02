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
	WorkPort              *int    `yaml:"work_port"`
	HelperPort            *int    `yaml:"helper_port"`
	DefaultTimeoutSeconds *int    `yaml:"default_timeout_seconds"`
	DefaultTimeoutMode    *string `yaml:"default_timeout_mode"`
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
