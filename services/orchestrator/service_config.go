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
	MaxBodyBytes             *int64 `yaml:"max_body_bytes"`
	ReadHeaderTimeout        *int   `yaml:"read_header_timeout"`
	IdleTimeout              *int   `yaml:"idle_timeout"`
	ShutdownTimeout          *int   `yaml:"shutdown_timeout"`
	TelemetryShutdownTimeout *int   `yaml:"telemetry_shutdown_timeout"`
	SQLDBTimeout             *int   `yaml:"sqldb_timeout"`
	RegistryTimeout          *int   `yaml:"registry_timeout"`
	StoreRetryInterval       *int   `yaml:"store_retry_interval"`
}

type temporalConfig struct {
	DialTimeout       *int `yaml:"dial_timeout"`
	DialRetryInterval *int `yaml:"dial_retry_interval"`
	DescribeTimeout   *int `yaml:"describe_timeout"`
}

type eventsConfig struct {
	PollInterval       *int `yaml:"poll_interval"`
	StreamSetupTimeout *int `yaml:"stream_setup_timeout"`
}

type metadataConfig struct {
	SchemaVersion *int `yaml:"schema_version"`
}

type recalculationConfig struct {
	BatchSize            *int `yaml:"batch_size"`
	BatchTimeout         *int `yaml:"batch_timeout"`
	RetryInitialInterval *int `yaml:"retry_initial_interval"`
	RetryMaxInterval     *int `yaml:"retry_max_interval"`
	RetrySleep           *int `yaml:"retry_sleep"`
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
	FetchMaxWaitMS *int `yaml:"fetch_max_wait_ms"`
}

type teamCommsConfig struct {
	MaxAge            *int   `yaml:"max_age"`
	MaxMsgsPerSubject *int64 `yaml:"max_msgs_per_subject"`
	MaxMessageBytes   *int   `yaml:"max_message_bytes"`
	DefaultPullLimit  *int   `yaml:"default_pull_limit"`
	MaxPullLimit      *int   `yaml:"max_pull_limit"`
	PullBatchSize     *int   `yaml:"pull_batch_size"`
	AckWaitSeconds    *int   `yaml:"ack_wait_seconds"`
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
	DefaultStepTimeout    *int `yaml:"default_step_timeout"`
	ActivityTimeout       *int `yaml:"activity_timeout"`
	ActivityMaxAttempts   *int `yaml:"activity_max_attempts"`
	ActivityTimeoutBuffer *int `yaml:"activity_timeout_buffer"`
	HeartbeatTimeout      *int `yaml:"heartbeat_timeout"`
	TeamTurnMaxAttempts   *int `yaml:"team_turn_max_attempts"`
}

type serviceConfig struct {
	Metadata      metadataConfig      `yaml:"metadata"`
	HTTP          httpConfig          `yaml:"http"`
	Temporal      temporalConfig      `yaml:"temporal"`
	Events        eventsConfig        `yaml:"events"`
	Pipeline      pipelineConfig      `yaml:"pipeline"`
	Recalculation recalculationConfig `yaml:"recalculation"`
	Scheduler     schedulerConfig     `yaml:"scheduler"`
	Intake        intakeConfig        `yaml:"intake"`
	TeamComms     teamCommsConfig     `yaml:"team_comms"`
}

type httpSettings struct {
	MaxBodyBytes             int64
	ReadHeaderTimeout        time.Duration
	IdleTimeout              time.Duration
	ShutdownTimeout          time.Duration
	TelemetryShutdownTimeout time.Duration
	SQLDBTimeout             time.Duration
	RegistryTimeout          time.Duration
	StoreRetryInterval       time.Duration
}

type temporalSettings struct {
	DialTimeout       time.Duration
	DialRetryInterval time.Duration
	DescribeTimeout   time.Duration
}

type eventsSettings struct {
	PollInterval       time.Duration
	StreamSetupTimeout time.Duration
}

type recalculationSettings struct {
	BatchSize            int
	BatchTimeout         time.Duration
	RetryInitialInterval time.Duration
	RetryMaxInterval     time.Duration
	RetrySleep           time.Duration
}

type intakeSettings struct {
	TickInterval   time.Duration
	AckWait        time.Duration
	FetchBatchSize int
	FetchMaxWait   time.Duration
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
	AckWait           time.Duration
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
	DefaultStepTimeout    time.Duration
	ActivityTimeout       time.Duration
	ActivityMaxAttempts   int32
	ActivityTimeoutBuffer time.Duration
	HeartbeatTimeout      time.Duration
	TeamTurnMaxAttempts   int32
}

type serviceSettings struct {
	HTTP                  httpSettings
	Temporal              temporalSettings
	Events                eventsSettings
	Recalculation         recalculationSettings
	Scheduler             schedulerSettings
	Intake                intakeSettings
	TeamComms             teamCommsSettings
	Pipeline              pipelineSettings
	MetadataSchemaVersion int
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

func requiredMilliseconds(path string, value *int) (time.Duration, error) {
	ms, err := requiredPositive(path, value)
	if err != nil {
		return 0, err
	}
	return time.Duration(ms) * time.Millisecond, nil
}

func requiredPositiveInt32(path string, value *int) (int32, error) {
	v, err := requiredPositive(path, value)
	if err != nil {
		return 0, err
	}
	return int32(v), nil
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

func (c *serviceConfig) readHeaderTimeout() (time.Duration, error) {
	return requiredSeconds("http.read_header_timeout", c.HTTP.ReadHeaderTimeout)
}

func (c *serviceConfig) idleTimeout() (time.Duration, error) {
	return requiredSeconds("http.idle_timeout", c.HTTP.IdleTimeout)
}

func (c *serviceConfig) shutdownTimeout() (time.Duration, error) {
	return requiredSeconds("http.shutdown_timeout", c.HTTP.ShutdownTimeout)
}

func (c *serviceConfig) telemetryShutdownTimeout() (time.Duration, error) {
	return requiredSeconds("http.telemetry_shutdown_timeout", c.HTTP.TelemetryShutdownTimeout)
}

func (c *serviceConfig) sqldbTimeout() (time.Duration, error) {
	return requiredSeconds("http.sqldb_timeout", c.HTTP.SQLDBTimeout)
}

func (c *serviceConfig) registryTimeout() (time.Duration, error) {
	return requiredSeconds("http.registry_timeout", c.HTTP.RegistryTimeout)
}

func (c *serviceConfig) storeRetryInterval() (time.Duration, error) {
	return requiredSeconds("http.store_retry_interval", c.HTTP.StoreRetryInterval)
}

func (c *serviceConfig) temporalDialTimeout() (time.Duration, error) {
	return requiredSeconds("temporal.dial_timeout", c.Temporal.DialTimeout)
}

func (c *serviceConfig) temporalDialRetryInterval() (time.Duration, error) {
	return requiredSeconds("temporal.dial_retry_interval", c.Temporal.DialRetryInterval)
}

func (c *serviceConfig) temporalDescribeTimeout() (time.Duration, error) {
	return requiredSeconds("temporal.describe_timeout", c.Temporal.DescribeTimeout)
}

func (c *serviceConfig) eventsPollInterval() (time.Duration, error) {
	return requiredSeconds("events.poll_interval", c.Events.PollInterval)
}

func (c *serviceConfig) eventsStreamSetupTimeout() (time.Duration, error) {
	return requiredSeconds("events.stream_setup_timeout", c.Events.StreamSetupTimeout)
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

func (c *serviceConfig) defaultStepTimeout() (time.Duration, error) {
	return requiredSeconds("pipeline.default_step_timeout", c.Pipeline.DefaultStepTimeout)
}

func (c *serviceConfig) activityTimeout() (time.Duration, error) {
	return requiredSeconds("pipeline.activity_timeout", c.Pipeline.ActivityTimeout)
}

func (c *serviceConfig) activityMaxAttempts() (int32, error) {
	return requiredPositiveInt32("pipeline.activity_max_attempts", c.Pipeline.ActivityMaxAttempts)
}

func (c *serviceConfig) activityTimeoutBuffer() (time.Duration, error) {
	return requiredSeconds("pipeline.activity_timeout_buffer", c.Pipeline.ActivityTimeoutBuffer)
}

func (c *serviceConfig) heartbeatTimeout() (time.Duration, error) {
	return requiredSeconds("pipeline.heartbeat_timeout", c.Pipeline.HeartbeatTimeout)
}

func (c *serviceConfig) teamTurnMaxAttempts() (int32, error) {
	return requiredPositiveInt32("pipeline.team_turn_max_attempts", c.Pipeline.TeamTurnMaxAttempts)
}

func (c *serviceConfig) recalculationBatchSize() (int, error) {
	return requiredPositive("recalculation.batch_size", c.Recalculation.BatchSize)
}

func (c *serviceConfig) recalculationBatchTimeout() (time.Duration, error) {
	return requiredSeconds("recalculation.batch_timeout", c.Recalculation.BatchTimeout)
}

func (c *serviceConfig) recalculationRetryInitialInterval() (time.Duration, error) {
	return requiredSeconds("recalculation.retry_initial_interval", c.Recalculation.RetryInitialInterval)
}

func (c *serviceConfig) recalculationRetryMaxInterval() (time.Duration, error) {
	return requiredSeconds("recalculation.retry_max_interval", c.Recalculation.RetryMaxInterval)
}

func (c *serviceConfig) recalculationRetrySleep() (time.Duration, error) {
	return requiredSeconds("recalculation.retry_sleep", c.Recalculation.RetrySleep)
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

func (c *serviceConfig) intakeFetchMaxWait() (time.Duration, error) {
	return requiredMilliseconds("intake.fetch_max_wait_ms", c.Intake.FetchMaxWaitMS)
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

func (c *serviceConfig) teamCommsAckWait() (time.Duration, error) {
	return requiredSeconds("team_comms.ack_wait_seconds", c.TeamComms.AckWaitSeconds)
}

func (c *serviceConfig) settings() (serviceSettings, error) {
	var settings serviceSettings
	var err error
	if settings.MetadataSchemaVersion, err = c.metadataSchemaVersion(); err != nil {
		return serviceSettings{}, err
	}
	if settings.HTTP.MaxBodyBytes, err = c.maxBodyBytes(); err != nil {
		return serviceSettings{}, err
	}
	if settings.HTTP.ReadHeaderTimeout, err = c.readHeaderTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.HTTP.IdleTimeout, err = c.idleTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.HTTP.ShutdownTimeout, err = c.shutdownTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.HTTP.TelemetryShutdownTimeout, err = c.telemetryShutdownTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.HTTP.SQLDBTimeout, err = c.sqldbTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.HTTP.RegistryTimeout, err = c.registryTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.HTTP.StoreRetryInterval, err = c.storeRetryInterval(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Temporal.DialTimeout, err = c.temporalDialTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Temporal.DialRetryInterval, err = c.temporalDialRetryInterval(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Temporal.DescribeTimeout, err = c.temporalDescribeTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Events.PollInterval, err = c.eventsPollInterval(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Events.StreamSetupTimeout, err = c.eventsStreamSetupTimeout(); err != nil {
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
	if settings.Pipeline.DefaultStepTimeout, err = c.defaultStepTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Pipeline.ActivityTimeout, err = c.activityTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Pipeline.ActivityMaxAttempts, err = c.activityMaxAttempts(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Pipeline.ActivityTimeoutBuffer, err = c.activityTimeoutBuffer(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Pipeline.HeartbeatTimeout, err = c.heartbeatTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Pipeline.TeamTurnMaxAttempts, err = c.teamTurnMaxAttempts(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Recalculation.BatchSize, err = c.recalculationBatchSize(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Recalculation.BatchTimeout, err = c.recalculationBatchTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Recalculation.RetryInitialInterval, err = c.recalculationRetryInitialInterval(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Recalculation.RetryMaxInterval, err = c.recalculationRetryMaxInterval(); err != nil {
		return serviceSettings{}, err
	}
	if settings.Recalculation.RetrySleep, err = c.recalculationRetrySleep(); err != nil {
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
	if settings.Intake.FetchMaxWait, err = c.intakeFetchMaxWait(); err != nil {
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
	if settings.TeamComms.AckWait, err = c.teamCommsAckWait(); err != nil {
		return serviceSettings{}, err
	}
	if settings.TeamComms.DefaultPullLimit > settings.TeamComms.MaxPullLimit {
		return serviceSettings{}, errors.New("team_comms.default_pull_limit must not exceed team_comms.max_pull_limit")
	}
	if settings.Pipeline.DefaultCommandTimeout > settings.Pipeline.MaxCommandTimeout {
		return serviceSettings{}, errors.New("pipeline.default_command_timeout must not exceed pipeline.max_command_timeout")
	}
	if settings.Recalculation.RetryInitialInterval > settings.Recalculation.RetryMaxInterval {
		return serviceSettings{}, errors.New("recalculation.retry_initial_interval must not exceed recalculation.retry_max_interval")
	}
	return settings, nil
}
