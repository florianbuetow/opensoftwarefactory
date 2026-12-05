package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func validYAML() string {
	return `listen_addr: ":8086"
blobstore_url: "http://blobstore:8082"
nats_url: "nats://jetstream:4222"
integration_stream: "INTEGRATION_EVENTS"
kube_api_url: "https://kubernetes.default.svc"
kube_token_file: "/var/run/secrets/kubernetes.io/serviceaccount/token"
pod_namespace: "opensoftwarefactory"
linear_mcp_url: "https://mcp.linear.app/mcp"
linear_api_url: "https://api.linear.app/graphql"
atlassian_mcp_url: "http://mcp-atlassian:9000/mcp"
slack_mcp_url: "https://mcp.slack.com/mcp"
slack_api_url: "https://slack.com/api"
discord_api_url: "https://discord.com/api/v10"
discord_gateway_url: "wss://gateway.discord.gg/?v=10&encoding=json"
telegram_api_url: "https://api.telegram.org"
twitch_api_url: "https://api.twitch.tv/helix"
twitch_token_url: "https://id.twitch.tv/oauth2/token"
twitch_eventsub_url: "wss://eventsub.wss.twitch.tv/ws"
mention_handle: "@factory"
api_timeout_seconds: 15
max_body_bytes: 1048576
max_response_bytes: 4194304
max_mcp_body_bytes: 2097152
max_webhook_body_bytes: 1048576
default_poll_interval_seconds: 60
sync_lookback_seconds: 600
reconnect_base_seconds: 1
reconnect_max_seconds: 30
token_refresh_skew_seconds: 300
default_cooldown_seconds: 15
`
}

func TestLoadValidAndErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(validYAML()), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load valid config failed: %v", err)
	}
	if cfg.ListenAddr != ":8086" || cfg.DefaultPollInterval != time.Minute || cfg.APITimeout != 15*time.Second {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}

	// Unknown field fails strictly.
	unknown := filepath.Join(dir, "unknown.yaml")
	_ = os.WriteFile(unknown, []byte(validYAML()+"unknown_key: 1\n"), 0o600)
	if _, err := Load(unknown); err == nil {
		t.Fatal("expected unknown field error")
	}

	// Multi-document fails.
	multi := filepath.Join(dir, "multi.yaml")
	_ = os.WriteFile(multi, []byte(validYAML()+"---\nlisten_addr: \":1\"\n"), 0o600)
	if _, err := Load(multi); err == nil {
		t.Fatal("expected multi-document error")
	}

	// Missing required key fails.
	missing := filepath.Join(dir, "missing.yaml")
	_ = os.WriteFile(missing, []byte("listen_addr: \":8086\"\n"), 0o600)
	if _, err := Load(missing); err == nil {
		t.Fatal("expected missing key error")
	}
	if _, err := Load(filepath.Join(dir, "nope.yaml")); err == nil {
		t.Fatal("expected missing file error")
	}
	// Invalid reconnect range fails.
	badReconnect := filepath.Join(dir, "bad-reconnect.yaml")
	_ = os.WriteFile(badReconnect, []byte(validYAML()+"reconnect_base_seconds: 99\n"), 0o600)
	if _, err := Load(badReconnect); err == nil {
		t.Fatal("expected reconnect mismatch error")
	}
	// Invalid URL fails.
	badURL := filepath.Join(dir, "bad-url.yaml")
	_ = os.WriteFile(badURL, []byte(strings.ReplaceAll(validYAML(), "https://discord.com/api/v10", "ftp://bad")), 0o600)
	if _, err := Load(badURL); err == nil {
		t.Fatal("expected invalid http url error")
	}
}
