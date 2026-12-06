package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const validAgentConfig = `max_chat_body_bytes: 4194304
chat_turn_timeout: 10m
chat_save_timeout: 10s
max_mcp_response_bytes: 16777216
max_mcp_error_bytes: 1048576
mcp_cleanup_timeout: 1s
max_skill_response_bytes: 262144
team_refused_sends_limit: 2
heartbeat_interval: 5s
max_tool_gateway_error_bytes: 512
max_blob_list_bytes: 4194304
policy_fetch_timeout: 5s
max_policy_response_bytes: 16777216
extraction_delivery_timeout: 10s
max_extraction_response_bytes: 65536
extraction_replay_interval: 30s
extraction_replay_timeout: 20s
http_read_header_timeout: 10s
http_idle_timeout: 60s
http_shutdown_timeout: 20s
telemetry_shutdown_timeout: 5s
temporal_dial_timeout: 2m
temporal_dial_retry_interval: 2s
`

func TestAgentConfigRequiresEveryKeyAndReturnsTypedSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(validAgentConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	config, err := loadAgentConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := config.settings()
	if err != nil {
		t.Fatal(err)
	}
	if settings.MaxChatBodyBytes != 4<<20 || settings.ChatTurnTimeout != 10*time.Minute ||
		settings.ChatSaveTimeout != 10*time.Second || settings.MaxMCPResponseBytes != 16<<20 ||
		settings.MaxMCPErrorBytes != 1<<20 || settings.MCPCleanupTimeout != time.Second ||
		settings.MaxSkillResponseBytes != 256<<10 || settings.TeamRefusedSendsLimit != 2 ||
		settings.HeartbeatInterval != 5*time.Second || settings.MaxToolGatewayErrorBytes != 512 ||
		settings.MaxBlobListBytes != 4<<20 || settings.PolicyFetchTimeout != 5*time.Second ||
		settings.MaxPolicyResponseBytes != 16<<20 || settings.ExtractionDeliveryTimeout != 10*time.Second ||
		settings.MaxExtractionResponseBytes != 64<<10 || settings.ExtractionReplayInterval != 30*time.Second ||
		settings.ExtractionReplayTimeout != 20*time.Second || settings.HTTPReadHeaderTimeout != 10*time.Second ||
		settings.HTTPIdleTimeout != 60*time.Second || settings.HTTPShutdownTimeout != 20*time.Second ||
		settings.TelemetryShutdownTimeout != 5*time.Second || settings.TemporalDialTimeout != 2*time.Minute ||
		settings.TemporalDialRetryInterval != 2*time.Second {
		t.Fatalf("settings = %+v", settings)
	}

	for _, line := range strings.Split(strings.TrimSpace(validAgentConfig), "\n") {
		key, _, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		missing := strings.Replace(validAgentConfig, line+"\n", "", 1)
		if writeErr := os.WriteFile(path, []byte(missing), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
		config, err = loadAgentConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = config.settings(); err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("missing %s error = %v", key, err)
		}
	}
}

func TestAgentConfigRejectsUnknownFieldsAndExtraDocuments(t *testing.T) {
	for name, data := range map[string]string{
		"unknown":           validAgentConfig + "unknown: 1\n",
		"max_answer_tokens": validAgentConfig + "max_answer_tokens: 6000\n",
		"extra":             validAgentConfig + "---\nmax_chat_body_bytes: 1\n",
	} {
		path := filepath.Join(t.TempDir(), name+".yaml")
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadAgentConfig(path); err == nil {
			t.Errorf("%s config accepted", name)
		}
	}
}
