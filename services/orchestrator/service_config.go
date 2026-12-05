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

type httpConfig struct {
	MaxBodyBytes *int64 `yaml:"max_body_bytes"`
}

type metadataConfig struct {
	SchemaVersion *int `yaml:"schema_version"`
}

type recalculationConfig struct {
	BatchSize *int `yaml:"batch_size"`
}

type schedulerConfig struct {
	TickInterval      *int `yaml:"tick_interval"`
	DueGraceWindow    *int `yaml:"due_grace_window"`
	MaxHistoryEntries *int `yaml:"max_history_entries"`
}

type intakeConfig struct {
	TickInterval   *int `yaml:"tick_interval"`
	AckWaitSeconds *int `yaml:"ack_wait_seconds"`
	FetchBatchSize *int `yaml:"fetch_batch_size"`
}

type teamCommsConfig struct {
	MaxAge            *int   `yaml:"max_age"`
	MaxMsgsPerSubject *int64 `yaml:"max_msgs_per_subject"`
	MaxMessageBytes   *int   `yaml:"max_message_bytes"`
	DefaultPullLimit  *int   `yaml:"default_pull_limit"`
	MaxPullLimit      *int   `yaml:"max_pull_limit"`
	PullBatchSize     *int   `yaml:"pull_batch_size"`
}

type pipelineConfig struct {
	DefaultMaxTurns       *int `yaml:"default_max_turns"`
	MaxDepth              *int `yaml:"max_depth"`
	DefaultMaxRejections  *int `yaml:"default_max_rejections"`
	DefaultTurnTimeout    *int `yaml:"default_turn_timeout"`
	MaxNudges             *int `yaml:"max_nudges"`
	DefaultCapacity       *int `yaml:"default_capacity"`
	DefaultInputTimeout   *int `yaml:"default_input_timeout"`
	DefaultCommandTimeout *int `yaml:"default_command_timeout"`
	MaxCommandTimeout     *int `yaml:"max_command_timeout"`
	MaxGroupLabel         *int `yaml:"max_group_label"`
}

type serviceConfig struct {
	Metadata      metadataConfig      `yaml:"metadata"`
	HTTP          httpConfig          `yaml:"http"`
	Pipeline      pipelineConfig      `yaml:"pipeline"`
	Recalculation recalculationConfig `yaml:"recalculation"`
	Scheduler     schedulerConfig     `yaml:"scheduler"`
	Intake        intakeConfig        `yaml:"intake"`
	TeamComms     teamCommsConfig     `yaml:"team_comms"`
}

type intakeSettings struct {
	TickInterval   time.Duration
	AckWait        time.Duration
	FetchBatchSize int
}

type schedulerSettings struct {
	TickInterval      time.Duration
	DueGraceWindow    time.Duration
	MaxHistoryEntries int
}

type teamCommsSettings struct {
	MaxAge            time.Duration
	MaxMsgsPerSubject int64
	MaxMessageBytes   int
	DefaultPullLimit  int
	MaxPullLimit      int
	PullBatchSize     int
}

type pipelineSettings struct {
	DefaultMaxTurns       int
	MaxDepth              int
	DefaultMaxRejections  int
	DefaultTurnTimeout    time.Duration
	MaxNudges             int
	DefaultCapacity       int
	DefaultInputTimeout   int
	DefaultCommandTimeout time.Duration
	MaxCommandTimeout     time.Duration
	MaxGroupLabel         int
}

type serviceSettings struct {
	Scheduler              schedulerSettings
	Intake                 intakeSettings
	TeamComms              teamCommsSettings
	Pipeline               pipelineSettings
	MetadataSchemaVersion  int
	MaxBodyBytes           int64
	RecalculationBatchSize int
}

func loadServiceConfig(path string) (_ serviceConfig, err error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return serviceConfig{}, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()

	var config serviceConfig
	decoder := yaml.NewDecoder(f)
	decoder.KnownFields(true)
	if err := decoder.Decode(&config); err != nil && err != io.EOF {
		return serviceConfig{}, fmt.Errorf("invalid YAML service configuration: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return serviceConfig{}, errors.New("service configuration must contain one YAML document")
	}
	if _, err := config.settings(); err != nil {
		return serviceConfig{}, err
	}
	return config, nil
}

func requiredPositive[T ~int | ~int64](path string, value *T) (T, error) {
	if value == nil {
		return 0, fmt.Errorf("%s is required", path)
	}
	if *value <= 0 {
		return 0, fmt.Errorf("%s must be greater than zero", path)
	}
	return *value, nil
}

func requiredSeconds(path string, value *int) (time.Duration, error) {
	seconds, err := requiredPositive(path, value)
	if err != nil {
		return 0, err
	}
	return time.Duration(seconds) * time.Second, nil
}

func (c *serviceConfig) metadataSchemaVersion() (int, error) {
	if c.Metadata.SchemaVersion == nil {
		return 0, errors.New("metadata.schema_version is required")
	}
	if *c.Metadata.SchemaVersion != 1 {
		return 0, errors.New("metadata.schema_version must be 1")
	}
	return *c.Metadata.SchemaVersion, nil
}

func (c *serviceConfig) maxBodyBytes() (int64, error) {
	return requiredPositive("http.max_body_bytes", c.HTTP.MaxBodyBytes)
}

func (c *serviceConfig) defaultMaxTurns() (int, error) {
	return requiredPositive("pipeline.default_max_turns", c.Pipeline.DefaultMaxTurns)
}

func (c *serviceConfig) maxDepth() (int, error) {
	return requiredPositive("pipeline.max_depth", c.Pipeline.MaxDepth)
}

func (c *serviceConfig) defaultMaxRejections() (int, error) {
	return requiredPositive("pipeline.default_max_rejections", c.Pipeline.DefaultMaxRejections)
}

func (c *serviceConfig) defaultTurnTimeout() (time.Duration, error) {
	return requiredSeconds("pipeline.default_turn_timeout", c.Pipeline.DefaultTurnTimeout)
}

func (c *serviceConfig) maxNudges() (int, error) {
	return requiredPositive("pipeline.max_nudges", c.Pipeline.MaxNudges)
}

func (c *serviceConfig) defaultCapacity() (int, error) {
	return requiredPositive("pipeline.default_capacity", c.Pipeline.DefaultCapacity)
}

func (c *serviceConfig) defaultInputTimeout() (int, error) {
	return requiredPositive("pipeline.default_input_timeout", c.Pipeline.DefaultInputTimeout)
}

func (c *serviceConfig) defaultCommandTimeout() (time.Duration, error) {
	return requiredSeconds("pipeline.default_command_timeout", c.Pipeline.DefaultCommandTimeout)
}

func (c *serviceConfig) maxCommandTimeout() (time.Duration, error) {
	return requiredSeconds("pipeline.max_command_timeout", c.Pipeline.MaxCommandTimeout)
}

func (c *serviceConfig) maxGroupLabel() (int, error) {
	return requiredPositive("pipeline.max_group_label", c.Pipeline.MaxGroupLabel)
}

func (c *serviceConfig) recalculationBatchSize() (int, error) {
	return requiredPositive("recalculation.batch_size", c.Recalculation.BatchSize)
}

func (c *serviceConfig) schedulerTickInterval() (time.Duration, error) {
	return requiredSeconds("scheduler.tick_interval", c.Scheduler.TickInterval)
}

func (c *serviceConfig) schedulerDueGraceWindow() (time.Duration, error) {
	return requiredSeconds("scheduler.due_grace_window", c.Scheduler.DueGraceWindow)
}

func (c *serviceConfig) schedulerMaxHistoryEntries() (int, error) {
	return requiredPositive("scheduler.max_history_entries", c.Scheduler.MaxHistoryEntries)
}

func (c *serviceConfig) intakeTickInterval() (time.Duration, error) {
	return requiredSeconds("intake.tick_interval", c.Intake.TickInterval)
}

func (c *serviceConfig) intakeAckWait() (time.Duration, error) {
	return requiredSeconds("intake.ack_wait_seconds", c.Intake.AckWaitSeconds)
}

func (c *serviceConfig) intakeFetchBatchSize() (int, error) {
	return requiredPositive("intake.fetch_batch_size", c.Intake.FetchBatchSize)
}

func (c *serviceConfig) teamCommsMaxAge() (time.Duration, error) {
	return requiredSeconds("team_comms.max_age", c.TeamComms.MaxAge)
}

func (c *serviceConfig) teamCommsMaxMsgsPerSubject() (int64, error) {
	return requiredPositive("team_comms.max_msgs_per_subject", c.TeamComms.MaxMsgsPerSubject)
}

func (c *serviceConfig) teamCommsMaxMessageBytes() (int, error) {
	return requiredPositive("team_comms.max_message_bytes", c.TeamComms.MaxMessageBytes)
}

func (c *serviceConfig) teamCommsDefaultPullLimit() (int, error) {
	return requiredPositive("team_comms.default_pull_limit", c.TeamComms.DefaultPullLimit)
}

func (c *serviceConfig) teamCommsMaxPullLimit() (int, error) {
	return requiredPositive("team_comms.max_pull_limit", c.TeamComms.MaxPullLimit)
}

func (c *serviceConfig) teamCommsPullBatchSize() (int, error) {
	return requiredPositive("team_comms.pull_batch_size", c.TeamComms.PullBatchSize)
}

func (c *serviceConfig) settings() (serviceSettings, error) {
	var settings serviceSettings
	var err error
	if settings.MetadataSchemaVersion, err = c.metadataSchemaVersion(); err != nil {
		return serviceSettings{}, err
	}
	if settings.MaxBodyBytes, err = c.maxBodyBytes(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Pipeline.DefaultMaxTurns, err = c.defaultMaxTurns(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Pipeline.MaxDepth, err = c.maxDepth(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Pipeline.DefaultMaxRejections, err = c.defaultMaxRejections(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Pipeline.DefaultTurnTimeout, err = c.defaultTurnTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Pipeline.MaxNudges, err = c.maxNudges(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Pipeline.DefaultCapacity, err = c.defaultCapacity(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Pipeline.DefaultInputTimeout, err = c.defaultInputTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Pipeline.DefaultCommandTimeout, err = c.defaultCommandTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Pipeline.MaxCommandTimeout, err = c.maxCommandTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Pipeline.MaxGroupLabel, err = c.maxGroupLabel(); err != nil {
		return serviceSettings{}, err
	}
	if settings.RecalculationBatchSize, err = c.recalculationBatchSize(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Scheduler.TickInterval, err = c.schedulerTickInterval(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Scheduler.DueGraceWindow, err = c.schedulerDueGraceWindow(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Scheduler.MaxHistoryEntries, err = c.schedulerMaxHistoryEntries(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Intake.TickInterval, err = c.intakeTickInterval(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Intake.AckWait, err = c.intakeAckWait(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Intake.FetchBatchSize, err = c.intakeFetchBatchSize(); err != nil {
		return serviceSettings{}, err
	}
	if settings.TeamComms.MaxAge, err = c.teamCommsMaxAge(); err != nil {
		return serviceSettings{}, err
	}
	if settings.TeamComms.MaxMsgsPerSubject, err = c.teamCommsMaxMsgsPerSubject(); err != nil {
		return serviceSettings{}, err
	}
	if settings.TeamComms.MaxMessageBytes, err = c.teamCommsMaxMessageBytes(); err != nil {
		return serviceSettings{}, err
	}
	if settings.TeamComms.DefaultPullLimit, err = c.teamCommsDefaultPullLimit(); err != nil {
		return serviceSettings{}, err
	}
	if settings.TeamComms.MaxPullLimit, err = c.teamCommsMaxPullLimit(); err != nil {
		return serviceSettings{}, err
	}
	if settings.TeamComms.PullBatchSize, err = c.teamCommsPullBatchSize(); err != nil {
		return serviceSettings{}, err
	}
	if settings.TeamComms.DefaultPullLimit > settings.TeamComms.MaxPullLimit {
		return serviceSettings{}, errors.New("team_comms.default_pull_limit must not exceed team_comms.max_pull_limit")
	}
	if settings.Pipeline.DefaultCommandTimeout > settings.Pipeline.MaxCommandTimeout {
		return serviceSettings{}, errors.New("pipeline.default_command_timeout must not exceed pipeline.max_command_timeout")
	}
	return settings, nil
}
