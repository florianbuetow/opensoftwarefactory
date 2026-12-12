package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

import (
	"opensoftwarefactory/integrations/internal/config"
	"opensoftwarefactory/integrations/internal/oauth"
	"opensoftwarefactory/integrations/internal/transport"
)

func TestRegisterProvidersAndEnvHelpers(t *testing.T) {
	cfg := config.Config{
		LinearAPIURL:        "https://api.linear.app/graphql",
		LinearMCPURL:        "https://mcp.linear.app/mcp",
		AtlassianMCPURL:     "https://mcp.atlassian.com/v2/mcp",
		SlackAPIURL:         "https://slack.com/api",
		SlackMCPURL:         "https://mcp.slack.com/mcp",
		DiscordAPIURL:       "https://discord.com/api/v10",
		DiscordGatewayURL:   "wss://gateway.discord.gg/?v=10&encoding=json",
		TelegramAPIURL:      "https://api.telegram.org",
		TwitchAPIURL:        "https://api.twitch.tv/helix",
		TwitchTokenURL:      "https://id.twitch.tv/oauth2/token",
		TwitchEventSubURL:   "wss://eventsub.wss.twitch.tv/ws",
		MentionHandle:       "@factory",
		DefaultPollInterval: time.Minute,
		DefaultCooldown:     15 * time.Second,
		SlackWebhookSkew:    5 * time.Minute,
	}
	tc := transport.NewClient(nil, time.Second, 1<<20)
	oauthMgr := oauth.NewManager(nil, func(id string) string { return id }, time.Minute)
	reg := registerProviders(&cfg, tc, oauthMgr)
	meta := reg.Metadata()
	if len(meta) != 8 {
		t.Fatalf("expected 8 registered providers, got %d", len(meta))
	}
	for _, kind := range []string{"linear", "jira", "confluence", "trello", "slack", "telegram", "discord", "twitch"} {
		if _, ok := reg.Get(kind); !ok {
			t.Fatalf("missing provider %q", kind)
		}
	}

	shut, err := initTelemetry(t.Context())
	if err != nil {
		t.Fatalf("initTelemetry err=%v", err)
	}
	_ = shut(t.Context())

	t.Setenv("TEST_REQ_ENV", "value")
	if v, envErr := requiredEnv("TEST_REQ_ENV"); envErr != nil || v != "value" {
		t.Fatalf("requiredEnv=%q err=%v", v, envErr)
	}
	t.Setenv("TEST_REQ_MISSING", "")
	if _, missErr := requiredEnv("TEST_REQ_MISSING"); missErr == nil {
		t.Fatal("expected missing env error")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:4318/v1/traces")
	shutOTLP, err := initTelemetry(t.Context())
	if err != nil {
		t.Fatalf("initTelemetry otlp err=%v", err)
	}
	_ = shutOTLP(t.Context())

	// run() fails fast on missing env or bad config or unreachable NATS.
	t.Setenv("INTEGRATIONS_CONFIG", "")
	if err := run(slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("expected run error without INTEGRATIONS_CONFIG")
	}
	cfgPath := filepath.Join(t.TempDir(), "cfg.yaml")
	_ = os.WriteFile(cfgPath, []byte(`listen_addr: ":0"
blobstore_url: "http://127.0.0.1:1"
nats_url: "nats://127.0.0.1:1"
integration_stream: "INTEGRATION_EVENTS"
kube_api_url: "https://127.0.0.1:1"
kube_token_file: "/tmp/absent"
pod_namespace: "osf"
linear_mcp_url: "https://mcp.linear.app/mcp"
linear_api_url: "https://api.linear.app/graphql"
atlassian_mcp_url: "https://mcp.atlassian.com/v2/mcp"
trello_mcp_url: "https://mcp.trello.com/v1"
trello_registration_url: "https://auth.atlassian.com/VCeDsk8ZHncYF1g234fKtc4lNipbBhu3/dcr/register"
trello_authorize_url: "https://auth.atlassian.com/authorize"
trello_token_url: "https://auth.atlassian.com/oauth/token"
trello_redirect_url: "http://localhost:8082/api/integrations/trello/callback"
trello_public_client_scopes: "offline_access read:board:trello write:board:trello read:organization:trello"
trello_scopes: "offline_access read:me read:account read:board:trello write:board:trello read:organization:trello write:organization:trello read:member:trello read:member.inbox:trello write:member.inbox:trello read:member.planner:trello write:member.planner:trello"
trello_consent_seconds: 600
slack_mcp_url: "https://mcp.slack.com/mcp"
slack_api_url: "https://slack.com/api"
discord_api_url: "https://discord.com/api/v10"
discord_gateway_url: "wss://gateway.discord.gg/?v=10&encoding=json"
telegram_api_url: "https://api.telegram.org"
twitch_api_url: "https://api.twitch.tv/helix"
twitch_token_url: "https://id.twitch.tv/oauth2/token"
twitch_eventsub_url: "wss://eventsub.wss.twitch.tv/ws"
mention_handle: "@factory"
api_timeout_seconds: 5
max_body_bytes: 1024
max_response_bytes: 1024
max_mcp_body_bytes: 1024
max_webhook_body_bytes: 1024
default_poll_interval_seconds: 60
sync_lookback_seconds: 60
reconnect_base_seconds: 1
reconnect_max_seconds: 5
token_refresh_skew_seconds: 30
default_cooldown_seconds: 10
read_header_timeout_seconds: 10
shutdown_timeout_seconds: 10
telemetry_shutdown_timeout_seconds: 5
kube_timeout_seconds: 30
max_blob_bytes: 16777216
stream_duplicates_seconds: 86400
stream_provision_retry_seconds: 1
slack_webhook_skew_seconds: 300
`), 0o600)
	t.Setenv("INTEGRATIONS_CONFIG", cfgPath)
	t.Setenv("NATS_INTEGRATIONS_USER", "")
	if err := run(slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("expected run error without NATS user")
	}
	t.Setenv("NATS_INTEGRATIONS_USER", "u")
	t.Setenv("NATS_INTEGRATIONS_PASSWORD", "p")
	if err := run(slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("expected NATS connect error")
	}
}
