package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"go.yaml.in/yaml/v3"
)

type rawAgentConfig struct {
	MaxAnswerTokens       *int    `yaml:"max_answer_tokens"`
	MaxChatBodyBytes      *int64  `yaml:"max_chat_body_bytes"`
	ChatTurnTimeout       *string `yaml:"chat_turn_timeout"`
	ChatSaveTimeout       *string `yaml:"chat_save_timeout"`
	MaxMCPResponseBytes   *int    `yaml:"max_mcp_response_bytes"`
	MaxSkillResponseBytes *int    `yaml:"max_skill_response_bytes"`
	TeamRefusedSendsLimit *int    `yaml:"team_refused_sends_limit"`
}

type agentSettings struct {
	MaxAnswerTokens       int
	MaxChatBodyBytes      int64
	ChatTurnTimeout       time.Duration
	ChatSaveTimeout       time.Duration
	MaxMCPResponseBytes   int
	MaxSkillResponseBytes int
	TeamRefusedSendsLimit int
}

func loadAgentConfig(path string) (_ rawAgentConfig, err error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return rawAgentConfig{}, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	var config rawAgentConfig
	decoder := yaml.NewDecoder(file)
	decoder.KnownFields(true)
	if err := decoder.Decode(&config); err != nil {
		return rawAgentConfig{}, fmt.Errorf("invalid agent configuration: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return rawAgentConfig{}, errors.New("agent configuration must contain one YAML document")
	}
	return config, nil
}

func requiredPositive[T ~int | ~int64](key string, value *T) (T, error) {
	if value == nil {
		return 0, fmt.Errorf("%s is required", key)
	}
	if *value <= 0 {
		return 0, fmt.Errorf("%s must be greater than zero", key)
	}
	return *value, nil
}

func requiredDuration(key string, value *string) (time.Duration, error) {
	if value == nil {
		return 0, fmt.Errorf("%s is required", key)
	}
	parsed, err := time.ParseDuration(*value)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration", key)
	}
	return parsed, nil
}

func (c rawAgentConfig) GetMaxAnswerTokens() (int, error) {
	return requiredPositive("max_answer_tokens", c.MaxAnswerTokens)
}

func (c rawAgentConfig) GetMaxChatBodyBytes() (int64, error) {
	return requiredPositive("max_chat_body_bytes", c.MaxChatBodyBytes)
}

func (c rawAgentConfig) GetChatTurnTimeout() (time.Duration, error) {
	return requiredDuration("chat_turn_timeout", c.ChatTurnTimeout)
}

func (c rawAgentConfig) GetChatSaveTimeout() (time.Duration, error) {
	return requiredDuration("chat_save_timeout", c.ChatSaveTimeout)
}

func (c rawAgentConfig) GetMaxMCPResponseBytes() (int, error) {
	return requiredPositive("max_mcp_response_bytes", c.MaxMCPResponseBytes)
}

func (c rawAgentConfig) GetMaxSkillResponseBytes() (int, error) {
	return requiredPositive("max_skill_response_bytes", c.MaxSkillResponseBytes)
}

func (c rawAgentConfig) GetTeamRefusedSendsLimit() (int, error) {
	return requiredPositive("team_refused_sends_limit", c.TeamRefusedSendsLimit)
}

func (c rawAgentConfig) settings() (agentSettings, error) {
	var settings agentSettings
	var err error
	if settings.MaxAnswerTokens, err = c.GetMaxAnswerTokens(); err != nil {
		return agentSettings{}, err
	}
	if settings.MaxChatBodyBytes, err = c.GetMaxChatBodyBytes(); err != nil {
		return agentSettings{}, err
	}
	if settings.ChatTurnTimeout, err = c.GetChatTurnTimeout(); err != nil {
		return agentSettings{}, err
	}
	if settings.ChatSaveTimeout, err = c.GetChatSaveTimeout(); err != nil {
		return agentSettings{}, err
	}
	if settings.MaxMCPResponseBytes, err = c.GetMaxMCPResponseBytes(); err != nil {
		return agentSettings{}, err
	}
	if settings.MaxSkillResponseBytes, err = c.GetMaxSkillResponseBytes(); err != nil {
		return agentSettings{}, err
	}
	if settings.TeamRefusedSendsLimit, err = c.GetTeamRefusedSendsLimit(); err != nil {
		return agentSettings{}, err
	}
	return settings, nil
}
