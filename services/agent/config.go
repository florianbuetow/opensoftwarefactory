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
	MaxChatBodyBytes           *int64  `yaml:"max_chat_body_bytes"`
	ChatTurnTimeout            *string `yaml:"chat_turn_timeout"`
	ChatSaveTimeout            *string `yaml:"chat_save_timeout"`
	MaxMCPResponseBytes        *int    `yaml:"max_mcp_response_bytes"`
	MaxMCPErrorBytes           *int64  `yaml:"max_mcp_error_bytes"`
	MCPCleanupTimeout          *string `yaml:"mcp_cleanup_timeout"`
	MaxSkillResponseBytes      *int    `yaml:"max_skill_response_bytes"`
	TeamRefusedSendsLimit      *int    `yaml:"team_refused_sends_limit"`
	HeartbeatInterval          *string `yaml:"heartbeat_interval"`
	MaxToolGatewayErrorBytes   *int64  `yaml:"max_tool_gateway_error_bytes"`
	MaxBlobListBytes           *int64  `yaml:"max_blob_list_bytes"`
	PolicyFetchTimeout         *string `yaml:"policy_fetch_timeout"`
	MaxPolicyResponseBytes     *int64  `yaml:"max_policy_response_bytes"`
	ExtractionDeliveryTimeout  *string `yaml:"extraction_delivery_timeout"`
	MaxExtractionResponseBytes *int64  `yaml:"max_extraction_response_bytes"`
	ExtractionReplayInterval   *string `yaml:"extraction_replay_interval"`
	ExtractionReplayTimeout    *string `yaml:"extraction_replay_timeout"`
	HTTPReadHeaderTimeout      *string `yaml:"http_read_header_timeout"`
	HTTPIdleTimeout            *string `yaml:"http_idle_timeout"`
	HTTPShutdownTimeout        *string `yaml:"http_shutdown_timeout"`
	TelemetryShutdownTimeout   *string `yaml:"telemetry_shutdown_timeout"`
	TemporalDialTimeout        *string `yaml:"temporal_dial_timeout"`
	TemporalDialRetryInterval  *string `yaml:"temporal_dial_retry_interval"`
}

type agentSettings struct {
	MaxChatBodyBytes           int64
	ChatTurnTimeout            time.Duration
	ChatSaveTimeout            time.Duration
	MaxMCPResponseBytes        int
	MaxMCPErrorBytes           int64
	MCPCleanupTimeout          time.Duration
	MaxSkillResponseBytes      int
	TeamRefusedSendsLimit      int
	HeartbeatInterval          time.Duration
	MaxToolGatewayErrorBytes   int64
	MaxBlobListBytes           int64
	PolicyFetchTimeout         time.Duration
	MaxPolicyResponseBytes     int64
	ExtractionDeliveryTimeout  time.Duration
	MaxExtractionResponseBytes int64
	ExtractionReplayInterval   time.Duration
	ExtractionReplayTimeout    time.Duration
	HTTPReadHeaderTimeout      time.Duration
	HTTPIdleTimeout            time.Duration
	HTTPShutdownTimeout        time.Duration
	TelemetryShutdownTimeout   time.Duration
	TemporalDialTimeout        time.Duration
	TemporalDialRetryInterval  time.Duration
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

func (c *rawAgentConfig) GetMaxChatBodyBytes() (int64, error) {
	return requiredPositive("max_chat_body_bytes", c.MaxChatBodyBytes)
}

func (c *rawAgentConfig) GetChatTurnTimeout() (time.Duration, error) {
	return requiredDuration("chat_turn_timeout", c.ChatTurnTimeout)
}

func (c *rawAgentConfig) GetChatSaveTimeout() (time.Duration, error) {
	return requiredDuration("chat_save_timeout", c.ChatSaveTimeout)
}

func (c *rawAgentConfig) GetMaxMCPResponseBytes() (int, error) {
	return requiredPositive("max_mcp_response_bytes", c.MaxMCPResponseBytes)
}

func (c *rawAgentConfig) GetMaxMCPErrorBytes() (int64, error) {
	return requiredPositive("max_mcp_error_bytes", c.MaxMCPErrorBytes)
}

func (c *rawAgentConfig) GetMCPCleanupTimeout() (time.Duration, error) {
	return requiredDuration("mcp_cleanup_timeout", c.MCPCleanupTimeout)
}

func (c *rawAgentConfig) GetMaxSkillResponseBytes() (int, error) {
	return requiredPositive("max_skill_response_bytes", c.MaxSkillResponseBytes)
}

func (c *rawAgentConfig) GetTeamRefusedSendsLimit() (int, error) {
	return requiredPositive("team_refused_sends_limit", c.TeamRefusedSendsLimit)
}

func (c *rawAgentConfig) GetHeartbeatInterval() (time.Duration, error) {
	return requiredDuration("heartbeat_interval", c.HeartbeatInterval)
}

func (c *rawAgentConfig) GetMaxToolGatewayErrorBytes() (int64, error) {
	return requiredPositive("max_tool_gateway_error_bytes", c.MaxToolGatewayErrorBytes)
}

func (c *rawAgentConfig) GetMaxBlobListBytes() (int64, error) {
	return requiredPositive("max_blob_list_bytes", c.MaxBlobListBytes)
}

func (c *rawAgentConfig) GetPolicyFetchTimeout() (time.Duration, error) {
	return requiredDuration("policy_fetch_timeout", c.PolicyFetchTimeout)
}

func (c *rawAgentConfig) GetMaxPolicyResponseBytes() (int64, error) {
	return requiredPositive("max_policy_response_bytes", c.MaxPolicyResponseBytes)
}

func (c *rawAgentConfig) GetExtractionDeliveryTimeout() (time.Duration, error) {
	return requiredDuration("extraction_delivery_timeout", c.ExtractionDeliveryTimeout)
}

func (c *rawAgentConfig) GetMaxExtractionResponseBytes() (int64, error) {
	return requiredPositive("max_extraction_response_bytes", c.MaxExtractionResponseBytes)
}

func (c *rawAgentConfig) GetExtractionReplayInterval() (time.Duration, error) {
	return requiredDuration("extraction_replay_interval", c.ExtractionReplayInterval)
}

func (c *rawAgentConfig) GetExtractionReplayTimeout() (time.Duration, error) {
	return requiredDuration("extraction_replay_timeout", c.ExtractionReplayTimeout)
}

func (c *rawAgentConfig) GetHTTPReadHeaderTimeout() (time.Duration, error) {
	return requiredDuration("http_read_header_timeout", c.HTTPReadHeaderTimeout)
}

func (c *rawAgentConfig) GetHTTPIdleTimeout() (time.Duration, error) {
	return requiredDuration("http_idle_timeout", c.HTTPIdleTimeout)
}

func (c *rawAgentConfig) GetHTTPShutdownTimeout() (time.Duration, error) {
	return requiredDuration("http_shutdown_timeout", c.HTTPShutdownTimeout)
}

func (c *rawAgentConfig) GetTelemetryShutdownTimeout() (time.Duration, error) {
	return requiredDuration("telemetry_shutdown_timeout", c.TelemetryShutdownTimeout)
}

func (c *rawAgentConfig) GetTemporalDialTimeout() (time.Duration, error) {
	return requiredDuration("temporal_dial_timeout", c.TemporalDialTimeout)
}

func (c *rawAgentConfig) GetTemporalDialRetryInterval() (time.Duration, error) {
	return requiredDuration("temporal_dial_retry_interval", c.TemporalDialRetryInterval)
}

func (c *rawAgentConfig) settings() (agentSettings, error) {
	var settings agentSettings
	var err error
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
	if settings.MaxMCPErrorBytes, err = c.GetMaxMCPErrorBytes(); err != nil {
		return agentSettings{}, err
	}
	if settings.MCPCleanupTimeout, err = c.GetMCPCleanupTimeout(); err != nil {
		return agentSettings{}, err
	}
	if settings.MaxSkillResponseBytes, err = c.GetMaxSkillResponseBytes(); err != nil {
		return agentSettings{}, err
	}
	if settings.TeamRefusedSendsLimit, err = c.GetTeamRefusedSendsLimit(); err != nil {
		return agentSettings{}, err
	}
	if settings.HeartbeatInterval, err = c.GetHeartbeatInterval(); err != nil {
		return agentSettings{}, err
	}
	if settings.MaxToolGatewayErrorBytes, err = c.GetMaxToolGatewayErrorBytes(); err != nil {
		return agentSettings{}, err
	}
	if settings.MaxBlobListBytes, err = c.GetMaxBlobListBytes(); err != nil {
		return agentSettings{}, err
	}
	if settings.PolicyFetchTimeout, err = c.GetPolicyFetchTimeout(); err != nil {
		return agentSettings{}, err
	}
	if settings.MaxPolicyResponseBytes, err = c.GetMaxPolicyResponseBytes(); err != nil {
		return agentSettings{}, err
	}
	if settings.ExtractionDeliveryTimeout, err = c.GetExtractionDeliveryTimeout(); err != nil {
		return agentSettings{}, err
	}
	if settings.MaxExtractionResponseBytes, err = c.GetMaxExtractionResponseBytes(); err != nil {
		return agentSettings{}, err
	}
	if settings.ExtractionReplayInterval, err = c.GetExtractionReplayInterval(); err != nil {
		return agentSettings{}, err
	}
	if settings.ExtractionReplayTimeout, err = c.GetExtractionReplayTimeout(); err != nil {
		return agentSettings{}, err
	}
	if settings.HTTPReadHeaderTimeout, err = c.GetHTTPReadHeaderTimeout(); err != nil {
		return agentSettings{}, err
	}
	if settings.HTTPIdleTimeout, err = c.GetHTTPIdleTimeout(); err != nil {
		return agentSettings{}, err
	}
	if settings.HTTPShutdownTimeout, err = c.GetHTTPShutdownTimeout(); err != nil {
		return agentSettings{}, err
	}
	if settings.TelemetryShutdownTimeout, err = c.GetTelemetryShutdownTimeout(); err != nil {
		return agentSettings{}, err
	}
	if settings.TemporalDialTimeout, err = c.GetTemporalDialTimeout(); err != nil {
		return agentSettings{}, err
	}
	if settings.TemporalDialRetryInterval, err = c.GetTemporalDialRetryInterval(); err != nil {
		return agentSettings{}, err
	}
	return settings, nil
}
