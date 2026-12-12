// Package config loads and validates the integrations service YAML configuration.
package config

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

type rawConfig struct {
	TrelloConsentSeconds            *int    `yaml:"trello_consent_seconds"`
	ListenAddr                      *string `yaml:"listen_addr"`
	BlobstoreURL                    *string `yaml:"blobstore_url"`
	NATSURL                         *string `yaml:"nats_url"`
	IntegrationStream               *string `yaml:"integration_stream"`
	KubeAPIURL                      *string `yaml:"kube_api_url"`
	KubeTokenFile                   *string `yaml:"kube_token_file"`
	PodNamespace                    *string `yaml:"pod_namespace"`
	LinearMCPURL                    *string `yaml:"linear_mcp_url"`
	LinearAPIURL                    *string `yaml:"linear_api_url"`
	AtlassianMCPURL                 *string `yaml:"atlassian_mcp_url"`
	TrelloMCPURL                    *string `yaml:"trello_mcp_url"`
	TrelloRegistrationURL           *string `yaml:"trello_registration_url"`
	TrelloAuthorizeURL              *string `yaml:"trello_authorize_url"`
	TrelloTokenURL                  *string `yaml:"trello_token_url"`
	TrelloRedirectURL               *string `yaml:"trello_redirect_url"`
	TrelloScopes                    *string `yaml:"trello_scopes"`
	TrelloPublicClientScopes        *string `yaml:"trello_public_client_scopes"`
	SlackMCPURL                     *string `yaml:"slack_mcp_url"`
	SlackAPIURL                     *string `yaml:"slack_api_url"`
	DiscordAPIURL                   *string `yaml:"discord_api_url"`
	DiscordGatewayURL               *string `yaml:"discord_gateway_url"`
	TelegramAPIURL                  *string `yaml:"telegram_api_url"`
	TwitchAPIURL                    *string `yaml:"twitch_api_url"`
	TwitchTokenURL                  *string `yaml:"twitch_token_url"`
	TwitchEventSubURL               *string `yaml:"twitch_eventsub_url"`
	MentionHandle                   *string `yaml:"mention_handle"`
	APITimeoutSeconds               *int    `yaml:"api_timeout_seconds"`
	MaxBodyBytes                    *int64  `yaml:"max_body_bytes"`
	MaxResponseBytes                *int64  `yaml:"max_response_bytes"`
	MaxMCPBodyBytes                 *int64  `yaml:"max_mcp_body_bytes"`
	MaxWebhookBodyBytes             *int64  `yaml:"max_webhook_body_bytes"`
	DefaultPollIntervalSeconds      *int    `yaml:"default_poll_interval_seconds"`
	SyncLookbackSeconds             *int    `yaml:"sync_lookback_seconds"`
	ReconnectBaseSeconds            *int    `yaml:"reconnect_base_seconds"`
	ReconnectMaxSeconds             *int    `yaml:"reconnect_max_seconds"`
	TokenRefreshSkewSeconds         *int    `yaml:"token_refresh_skew_seconds"`
	DefaultCooldownSeconds          *int    `yaml:"default_cooldown_seconds"`
	ReadHeaderTimeoutSeconds        *int    `yaml:"read_header_timeout_seconds"`
	ShutdownTimeoutSeconds          *int    `yaml:"shutdown_timeout_seconds"`
	TelemetryShutdownTimeoutSeconds *int    `yaml:"telemetry_shutdown_timeout_seconds"`
	KubeTimeoutSeconds              *int    `yaml:"kube_timeout_seconds"`
	MaxBlobBytes                    *int64  `yaml:"max_blob_bytes"`
	StreamDuplicatesSeconds         *int    `yaml:"stream_duplicates_seconds"`
	StreamProvisionRetrySeconds     *int    `yaml:"stream_provision_retry_seconds"`
	SlackWebhookSkewSeconds         *int    `yaml:"slack_webhook_skew_seconds"`
}

// Config holds the validated runtime settings loaded strictly from YAML.
type Config struct {
	ListenAddr               string
	BlobstoreURL             string
	NATSURL                  string
	IntegrationStream        string
	KubeAPIURL               string
	KubeTokenFile            string
	PodNamespace             string
	LinearMCPURL             string
	LinearAPIURL             string
	AtlassianMCPURL          string
	TrelloMCPURL             string
	TrelloRegistrationURL    string
	TrelloAuthorizeURL       string
	TrelloTokenURL           string
	TrelloRedirectURL        string
	TrelloScopes             string
	TrelloPublicClientScopes string
	SlackMCPURL              string
	SlackAPIURL              string
	DiscordAPIURL            string
	DiscordGatewayURL        string
	TelegramAPIURL           string
	TwitchAPIURL             string
	TwitchTokenURL           string
	TwitchEventSubURL        string
	MentionHandle            string
	TrelloConsent            time.Duration
	APITimeout               time.Duration
	MaxBodyBytes             int64
	MaxResponseBytes         int64
	MaxMCPBodyBytes          int64
	MaxWebhookBodyBytes      int64
	DefaultPollInterval      time.Duration
	SyncLookback             time.Duration
	ReconnectBase            time.Duration
	ReconnectMax             time.Duration
	TokenRefreshSkew         time.Duration
	DefaultCooldown          time.Duration
	ReadHeaderTimeout        time.Duration
	ShutdownTimeout          time.Duration
	TelemetryShutdownTimeout time.Duration
	KubeTimeout              time.Duration
	MaxBlobBytes             int64
	StreamDuplicates         time.Duration
	StreamProvisionRetry     time.Duration
	SlackWebhookSkew         time.Duration
}

// Load reads and strictly validates the YAML file at path.
func Load(path string) (Config, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return Config{}, fmt.Errorf("opening integrations config: %w", err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()

	var raw rawConfig
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil && err != io.EOF {
		return Config{}, fmt.Errorf("decoding integrations config: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return Config{}, errors.New("integrations config must contain one YAML document")
	}
	return raw.resolve()
}

func (r *rawConfig) resolve() (Config, error) {
	var cfg Config
	var err error
	for _, item := range []struct {
		target *string
		val    *string
		key    string
	}{
		{&cfg.ListenAddr, r.ListenAddr, "listen_addr"},
		{&cfg.BlobstoreURL, r.BlobstoreURL, "blobstore_url"},
		{&cfg.NATSURL, r.NATSURL, "nats_url"},
		{&cfg.IntegrationStream, r.IntegrationStream, "integration_stream"},
		{&cfg.KubeAPIURL, r.KubeAPIURL, "kube_api_url"},
		{&cfg.KubeTokenFile, r.KubeTokenFile, "kube_token_file"},
		{&cfg.PodNamespace, r.PodNamespace, "pod_namespace"},
		{&cfg.LinearMCPURL, r.LinearMCPURL, "linear_mcp_url"},
		{&cfg.LinearAPIURL, r.LinearAPIURL, "linear_api_url"},
		{&cfg.AtlassianMCPURL, r.AtlassianMCPURL, "atlassian_mcp_url"},
		{&cfg.TrelloMCPURL, r.TrelloMCPURL, "trello_mcp_url"},
		{&cfg.TrelloRegistrationURL, r.TrelloRegistrationURL, "trello_registration_url"},
		{&cfg.TrelloAuthorizeURL, r.TrelloAuthorizeURL, "trello_authorize_url"},
		{&cfg.TrelloTokenURL, r.TrelloTokenURL, "trello_token_url"},
		{&cfg.TrelloRedirectURL, r.TrelloRedirectURL, "trello_redirect_url"},
		{&cfg.TrelloScopes, r.TrelloScopes, "trello_scopes"},
		{&cfg.TrelloPublicClientScopes, r.TrelloPublicClientScopes, "trello_public_client_scopes"},
		{&cfg.SlackMCPURL, r.SlackMCPURL, "slack_mcp_url"},
		{&cfg.SlackAPIURL, r.SlackAPIURL, "slack_api_url"},
		{&cfg.DiscordAPIURL, r.DiscordAPIURL, "discord_api_url"},
		{&cfg.DiscordGatewayURL, r.DiscordGatewayURL, "discord_gateway_url"},
		{&cfg.TelegramAPIURL, r.TelegramAPIURL, "telegram_api_url"},
		{&cfg.TwitchAPIURL, r.TwitchAPIURL, "twitch_api_url"},
		{&cfg.TwitchTokenURL, r.TwitchTokenURL, "twitch_token_url"},
		{&cfg.TwitchEventSubURL, r.TwitchEventSubURL, "twitch_eventsub_url"},
		{&cfg.MentionHandle, r.MentionHandle, "mention_handle"},
	} {
		if *item.target, err = requiredString(item.key, item.val); err != nil {
			return Config{}, err
		}
	}
	for _, item := range []struct {
		val string
		key string
	}{
		{cfg.BlobstoreURL, "blobstore_url"},
		{cfg.KubeAPIURL, "kube_api_url"},
		{cfg.LinearMCPURL, "linear_mcp_url"},
		{cfg.LinearAPIURL, "linear_api_url"},
		{cfg.AtlassianMCPURL, "atlassian_mcp_url"},
		{cfg.TrelloMCPURL, "trello_mcp_url"},
		{cfg.TrelloRegistrationURL, "trello_registration_url"},
		{cfg.TrelloAuthorizeURL, "trello_authorize_url"},
		{cfg.TrelloTokenURL, "trello_token_url"},
		{cfg.TrelloRedirectURL, "trello_redirect_url"},
		{cfg.SlackMCPURL, "slack_mcp_url"},
		{cfg.SlackAPIURL, "slack_api_url"},
		{cfg.DiscordAPIURL, "discord_api_url"},
		{cfg.TelegramAPIURL, "telegram_api_url"},
		{cfg.TwitchAPIURL, "twitch_api_url"},
		{cfg.TwitchTokenURL, "twitch_token_url"},
	} {
		if urlErr := validateHTTPURL(item.key, item.val); urlErr != nil {
			return Config{}, urlErr
		}
	}
	for _, item := range []struct {
		val string
		key string
	}{
		{cfg.DiscordGatewayURL, "discord_gateway_url"},
		{cfg.TwitchEventSubURL, "twitch_eventsub_url"},
	} {
		if wsErr := validateWSURL(item.key, item.val); wsErr != nil {
			return Config{}, wsErr
		}
	}
	for _, item := range []struct {
		target *time.Duration
		val    *int
		key    string
	}{
		{&cfg.TrelloConsent, r.TrelloConsentSeconds, "trello_consent_seconds"},
		{&cfg.APITimeout, r.APITimeoutSeconds, "api_timeout_seconds"},
		{&cfg.DefaultPollInterval, r.DefaultPollIntervalSeconds, "default_poll_interval_seconds"},
		{&cfg.SyncLookback, r.SyncLookbackSeconds, "sync_lookback_seconds"},
		{&cfg.ReconnectBase, r.ReconnectBaseSeconds, "reconnect_base_seconds"},
		{&cfg.ReconnectMax, r.ReconnectMaxSeconds, "reconnect_max_seconds"},
		{&cfg.TokenRefreshSkew, r.TokenRefreshSkewSeconds, "token_refresh_skew_seconds"},
		{&cfg.DefaultCooldown, r.DefaultCooldownSeconds, "default_cooldown_seconds"},
		{&cfg.ReadHeaderTimeout, r.ReadHeaderTimeoutSeconds, "read_header_timeout_seconds"},
		{&cfg.ShutdownTimeout, r.ShutdownTimeoutSeconds, "shutdown_timeout_seconds"},
		{&cfg.TelemetryShutdownTimeout, r.TelemetryShutdownTimeoutSeconds, "telemetry_shutdown_timeout_seconds"},
		{&cfg.KubeTimeout, r.KubeTimeoutSeconds, "kube_timeout_seconds"},
		{&cfg.StreamDuplicates, r.StreamDuplicatesSeconds, "stream_duplicates_seconds"},
		{&cfg.StreamProvisionRetry, r.StreamProvisionRetrySeconds, "stream_provision_retry_seconds"},
		{&cfg.SlackWebhookSkew, r.SlackWebhookSkewSeconds, "slack_webhook_skew_seconds"},
	} {
		if *item.target, err = requiredSeconds(item.key, item.val); err != nil {
			return Config{}, err
		}
	}
	for _, item := range []struct {
		target *int64
		val    *int64
		key    string
	}{
		{&cfg.MaxBodyBytes, r.MaxBodyBytes, "max_body_bytes"},
		{&cfg.MaxResponseBytes, r.MaxResponseBytes, "max_response_bytes"},
		{&cfg.MaxMCPBodyBytes, r.MaxMCPBodyBytes, "max_mcp_body_bytes"},
		{&cfg.MaxWebhookBodyBytes, r.MaxWebhookBodyBytes, "max_webhook_body_bytes"},
		{&cfg.MaxBlobBytes, r.MaxBlobBytes, "max_blob_bytes"},
	} {
		if *item.target, err = requiredPositive64(item.key, item.val); err != nil {
			return Config{}, err
		}
	}
	if cfg.ReconnectBase > cfg.ReconnectMax {
		return Config{}, errors.New("reconnect_base_seconds must not exceed reconnect_max_seconds")
	}
	return cfg, nil
}

func requiredString(key string, v *string) (string, error) {
	if v == nil {
		return "", fmt.Errorf("%s is required", key)
	}
	trimmed := strings.TrimSpace(*v)
	if trimmed == "" {
		return "", fmt.Errorf("%s must not be empty", key)
	}
	return trimmed, nil
}

func requiredSeconds(key string, v *int) (time.Duration, error) {
	if v == nil {
		return 0, fmt.Errorf("%s is required", key)
	}
	if *v <= 0 {
		return 0, fmt.Errorf("%s must be greater than zero", key)
	}
	return time.Duration(*v) * time.Second, nil
}

func requiredPositive64(key string, v *int64) (int64, error) {
	if v == nil {
		return 0, fmt.Errorf("%s is required", key)
	}
	if *v <= 0 {
		return 0, fmt.Errorf("%s must be greater than zero", key)
	}
	return *v, nil
}

func validateHTTPURL(key, raw string) error {
	u, err := url.ParseRequestURI(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("%s must be an http or https URL", key)
	}
	return nil
}

func validateWSURL(key, raw string) error {
	u, err := url.ParseRequestURI(raw)
	if err != nil || u.Host == "" || (u.Scheme != "ws" && u.Scheme != "wss" && u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("%s must be a ws, wss, http, or https URL", key)
	}
	return nil
}
