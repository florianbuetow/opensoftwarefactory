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
max_skill_response_bytes: 262144
team_refused_sends_limit: 2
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
		settings.MaxSkillResponseBytes != 256<<10 || settings.TeamRefusedSendsLimit != 2 {
		t.Fatalf("settings = %+v", settings)
	}

	missing := strings.Replace(validAgentConfig, "chat_save_timeout: 10s\n", "", 1)
	if writeErr := os.WriteFile(path, []byte(missing), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	config, err = loadAgentConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = config.GetChatSaveTimeout(); err == nil || !strings.Contains(err.Error(), "chat_save_timeout") {
		t.Fatalf("missing chat_save_timeout error = %v", err)
	}

	missingSkill := strings.Replace(validAgentConfig, "max_skill_response_bytes: 262144\n", "", 1)
	if writeErr := os.WriteFile(path, []byte(missingSkill), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	config, err = loadAgentConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = config.GetMaxSkillResponseBytes(); err == nil || !strings.Contains(err.Error(), "max_skill_response_bytes") {
		t.Fatalf("missing max_skill_response_bytes error = %v", err)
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
