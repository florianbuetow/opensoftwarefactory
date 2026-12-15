package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadServiceConfig(t *testing.T) {
	config, err := loadServiceConfig("../../infra/kubernetes/base/orchestrator/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	settings, err := config.settings()
	if err != nil {
		t.Fatal(err)
	}
	if settings.MetadataSchemaVersion != 1 || settings.HTTP.MaxBodyBytes != 64<<20 || settings.HTTP.ReadHeaderTimeout != 10*time.Second || settings.HTTP.IdleTimeout != 60*time.Second || settings.HTTP.ShutdownTimeout != 10*time.Second || settings.HTTP.TelemetryShutdownTimeout != 5*time.Second || settings.HTTP.SQLDBTimeout != 5*time.Second || settings.HTTP.RegistryTimeout != 10*time.Second || settings.HTTP.StoreRetryInterval != 2*time.Second {
		t.Fatalf("http/service settings = %+v", settings)
	}
	if settings.Temporal.DialTimeout != 2*time.Minute || settings.Temporal.DialRetryInterval != 2*time.Second || settings.Temporal.DescribeTimeout != 5*time.Second {
		t.Fatalf("temporal settings = %+v", settings.Temporal)
	}
	if settings.Events.PollInterval != 5*time.Second || settings.Events.StreamSetupTimeout != 10*time.Second {
		t.Fatalf("events settings = %+v", settings.Events)
	}
	if settings.Pipeline.DefaultMaxTurns != 40 || settings.Pipeline.MaxDepth != 8 || settings.Pipeline.DefaultMaxRejections != 5 || settings.Pipeline.DefaultTurnTimeout != 15*time.Minute || settings.Pipeline.MaxNudges != 3 {
		t.Fatalf("pipeline control settings = %+v", settings.Pipeline)
	}
	if settings.Pipeline.DefaultCapacity != 16 || settings.Pipeline.DefaultInputTimeout != 300 || settings.Pipeline.DefaultCommandTimeout != 10*time.Minute || settings.Pipeline.MaxCommandTimeout != 10*time.Minute || settings.Pipeline.MaxGroupLabel != 80 {
		t.Fatalf("pipeline execution settings = %+v", settings.Pipeline)
	}
	if settings.Pipeline.DefaultStepTimeout != 10*time.Minute || settings.Pipeline.ActivityTimeout != time.Minute || settings.Pipeline.ActivityMaxAttempts != 3 || settings.Pipeline.ActivityTimeoutBuffer != time.Minute || settings.Pipeline.HeartbeatTimeout != 30*time.Second || settings.Pipeline.TeamTurnMaxAttempts != 1 {
		t.Fatalf("pipeline activity settings = %+v", settings.Pipeline)
	}
	if settings.Recalculation.BatchSize != 100 || settings.Recalculation.BatchTimeout != time.Minute || settings.Recalculation.RetryInitialInterval != time.Second || settings.Recalculation.RetryMaxInterval != time.Minute || settings.Recalculation.RetrySleep != 5*time.Second {
		t.Fatalf("recalculation settings = %+v", settings.Recalculation)
	}
	if settings.Scheduler.TickInterval != 10*time.Second || settings.Scheduler.DueGraceWindow != time.Minute || settings.Scheduler.MaxHistoryEntries != 50 {
		t.Fatalf("scheduler settings = %+v", settings.Scheduler)
	}
	if settings.Intake.TickInterval != time.Second || settings.Intake.AckWait != 30*time.Second || settings.Intake.FetchBatchSize != 32 || settings.Intake.FetchMaxWait != 100*time.Millisecond {
		t.Fatalf("intake settings = %+v", settings.Intake)
	}
	if settings.TeamComms.MaxAge != 168*time.Hour || settings.TeamComms.MaxMsgsPerSubject != 10000 || settings.TeamComms.MaxMessageBytes != 100000 || settings.TeamComms.DefaultPullLimit != 10 || settings.TeamComms.MaxPullLimit != 100 || settings.TeamComms.PullBatchSize != 64 || settings.TeamComms.AckWait != 30*time.Second {
		t.Fatalf("team_comms settings = %+v", settings.TeamComms)
	}
}

func TestServiceConfigGettersDistinguishMissingAndInvalidValues(t *testing.T) {
	config, err := loadServiceConfig("../../infra/kubernetes/base/orchestrator/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	zeroInt, zeroInt32, zeroInt64 := 0, int32(0), int64(0)
	tests := []struct {
		name    string
		missing func(serviceConfig) serviceConfig
		invalid func(serviceConfig) serviceConfig
		get     func(serviceConfig) error
		path    string
	}{
		{"metadata schema", func(c serviceConfig) serviceConfig { c.Metadata.SchemaVersion = nil; return c }, func(c serviceConfig) serviceConfig { c.Metadata.SchemaVersion = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.metadataSchemaVersion(); return err }, "metadata.schema_version"},
		{"body limit", func(c serviceConfig) serviceConfig { c.HTTP.MaxBodyBytes = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.MaxBodyBytes = &zeroInt64; return c }, func(c serviceConfig) error { _, err := c.maxBodyBytes(); return err }, "http.max_body_bytes"},
		{"read header timeout", func(c serviceConfig) serviceConfig { c.HTTP.ReadHeaderTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.ReadHeaderTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.readHeaderTimeout(); return err }, "http.read_header_timeout"},
		{"idle timeout", func(c serviceConfig) serviceConfig { c.HTTP.IdleTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.IdleTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.idleTimeout(); return err }, "http.idle_timeout"},
		{"shutdown timeout", func(c serviceConfig) serviceConfig { c.HTTP.ShutdownTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.ShutdownTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.shutdownTimeout(); return err }, "http.shutdown_timeout"},
		{"telemetry shutdown timeout", func(c serviceConfig) serviceConfig { c.HTTP.TelemetryShutdownTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.TelemetryShutdownTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.telemetryShutdownTimeout(); return err }, "http.telemetry_shutdown_timeout"},
		{"sqldb timeout", func(c serviceConfig) serviceConfig { c.HTTP.SQLDBTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.SQLDBTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.sqldbTimeout(); return err }, "http.sqldb_timeout"},
		{"registry timeout", func(c serviceConfig) serviceConfig { c.HTTP.RegistryTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.RegistryTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.registryTimeout(); return err }, "http.registry_timeout"},
		{"store retry interval", func(c serviceConfig) serviceConfig { c.HTTP.StoreRetryInterval = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.StoreRetryInterval = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.storeRetryInterval(); return err }, "http.store_retry_interval"},
		{"temporal dial timeout", func(c serviceConfig) serviceConfig { c.Temporal.DialTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.Temporal.DialTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.temporalDialTimeout(); return err }, "temporal.dial_timeout"},
		{"temporal dial retry interval", func(c serviceConfig) serviceConfig { c.Temporal.DialRetryInterval = nil; return c }, func(c serviceConfig) serviceConfig { c.Temporal.DialRetryInterval = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.temporalDialRetryInterval(); return err }, "temporal.dial_retry_interval"},
		{"temporal describe timeout", func(c serviceConfig) serviceConfig { c.Temporal.DescribeTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.Temporal.DescribeTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.temporalDescribeTimeout(); return err }, "temporal.describe_timeout"},
		{"events poll interval", func(c serviceConfig) serviceConfig { c.Events.PollInterval = nil; return c }, func(c serviceConfig) serviceConfig { c.Events.PollInterval = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.eventsPollInterval(); return err }, "events.poll_interval"},
		{"events stream setup timeout", func(c serviceConfig) serviceConfig { c.Events.StreamSetupTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.Events.StreamSetupTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.eventsStreamSetupTimeout(); return err }, "events.stream_setup_timeout"},
		{"turn limit", func(c serviceConfig) serviceConfig { c.Pipeline.DefaultMaxTurns = nil; return c }, func(c serviceConfig) serviceConfig { c.Pipeline.DefaultMaxTurns = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.defaultMaxTurns(); return err }, "pipeline.default_max_turns"},
		{"depth limit", func(c serviceConfig) serviceConfig { c.Pipeline.MaxDepth = nil; return c }, func(c serviceConfig) serviceConfig { c.Pipeline.MaxDepth = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.maxDepth(); return err }, "pipeline.max_depth"},
		{"rejection limit", func(c serviceConfig) serviceConfig { c.Pipeline.DefaultMaxRejections = nil; return c }, func(c serviceConfig) serviceConfig { c.Pipeline.DefaultMaxRejections = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.defaultMaxRejections(); return err }, "pipeline.default_max_rejections"},
		{"turn timeout", func(c serviceConfig) serviceConfig { c.Pipeline.DefaultTurnTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.Pipeline.DefaultTurnTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.defaultTurnTimeout(); return err }, "pipeline.default_turn_timeout"},
		{"nudge limit", func(c serviceConfig) serviceConfig { c.Pipeline.MaxNudges = nil; return c }, func(c serviceConfig) serviceConfig { c.Pipeline.MaxNudges = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.maxNudges(); return err }, "pipeline.max_nudges"},
		{"capacity", func(c serviceConfig) serviceConfig { c.Pipeline.DefaultCapacity = nil; return c }, func(c serviceConfig) serviceConfig { c.Pipeline.DefaultCapacity = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.defaultCapacity(); return err }, "pipeline.default_capacity"},
		{"input timeout", func(c serviceConfig) serviceConfig { c.Pipeline.DefaultInputTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.Pipeline.DefaultInputTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.defaultInputTimeout(); return err }, "pipeline.default_input_timeout"},
		{"command timeout", func(c serviceConfig) serviceConfig { c.Pipeline.DefaultCommandTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.Pipeline.DefaultCommandTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.defaultCommandTimeout(); return err }, "pipeline.default_command_timeout"},
		{"maximum command timeout", func(c serviceConfig) serviceConfig { c.Pipeline.MaxCommandTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.Pipeline.MaxCommandTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.maxCommandTimeout(); return err }, "pipeline.max_command_timeout"},
		{"group label limit", func(c serviceConfig) serviceConfig { c.Pipeline.MaxGroupLabel = nil; return c }, func(c serviceConfig) serviceConfig { c.Pipeline.MaxGroupLabel = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.maxGroupLabel(); return err }, "pipeline.max_group_label"},
		{"default step timeout", func(c serviceConfig) serviceConfig { c.Pipeline.DefaultStepTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.Pipeline.DefaultStepTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.defaultStepTimeout(); return err }, "pipeline.default_step_timeout"},
		{"activity timeout", func(c serviceConfig) serviceConfig { c.Pipeline.ActivityTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.Pipeline.ActivityTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.activityTimeout(); return err }, "pipeline.activity_timeout"},
		{"activity max attempts", func(c serviceConfig) serviceConfig { c.Pipeline.ActivityMaxAttempts = nil; return c }, func(c serviceConfig) serviceConfig { c.Pipeline.ActivityMaxAttempts = &zeroInt32; return c }, func(c serviceConfig) error { _, err := c.activityMaxAttempts(); return err }, "pipeline.activity_max_attempts"},
		{"activity timeout buffer", func(c serviceConfig) serviceConfig { c.Pipeline.ActivityTimeoutBuffer = nil; return c }, func(c serviceConfig) serviceConfig { c.Pipeline.ActivityTimeoutBuffer = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.activityTimeoutBuffer(); return err }, "pipeline.activity_timeout_buffer"},
		{"heartbeat timeout", func(c serviceConfig) serviceConfig { c.Pipeline.HeartbeatTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.Pipeline.HeartbeatTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.heartbeatTimeout(); return err }, "pipeline.heartbeat_timeout"},
		{"team turn max attempts", func(c serviceConfig) serviceConfig { c.Pipeline.TeamTurnMaxAttempts = nil; return c }, func(c serviceConfig) serviceConfig { c.Pipeline.TeamTurnMaxAttempts = &zeroInt32; return c }, func(c serviceConfig) error { _, err := c.teamTurnMaxAttempts(); return err }, "pipeline.team_turn_max_attempts"},
		{"recalculation batch size", func(c serviceConfig) serviceConfig { c.Recalculation.BatchSize = nil; return c }, func(c serviceConfig) serviceConfig { c.Recalculation.BatchSize = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.recalculationBatchSize(); return err }, "recalculation.batch_size"},
		{"recalculation batch timeout", func(c serviceConfig) serviceConfig { c.Recalculation.BatchTimeout = nil; return c }, func(c serviceConfig) serviceConfig { c.Recalculation.BatchTimeout = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.recalculationBatchTimeout(); return err }, "recalculation.batch_timeout"},
		{"recalculation retry initial interval", func(c serviceConfig) serviceConfig { c.Recalculation.RetryInitialInterval = nil; return c }, func(c serviceConfig) serviceConfig { c.Recalculation.RetryInitialInterval = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.recalculationRetryInitialInterval(); return err }, "recalculation.retry_initial_interval"},
		{"recalculation retry max interval", func(c serviceConfig) serviceConfig { c.Recalculation.RetryMaxInterval = nil; return c }, func(c serviceConfig) serviceConfig { c.Recalculation.RetryMaxInterval = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.recalculationRetryMaxInterval(); return err }, "recalculation.retry_max_interval"},
		{"recalculation retry sleep", func(c serviceConfig) serviceConfig { c.Recalculation.RetrySleep = nil; return c }, func(c serviceConfig) serviceConfig { c.Recalculation.RetrySleep = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.recalculationRetrySleep(); return err }, "recalculation.retry_sleep"},
		{"scheduler tick interval", func(c serviceConfig) serviceConfig { c.Scheduler.TickInterval = nil; return c }, func(c serviceConfig) serviceConfig { c.Scheduler.TickInterval = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.schedulerTickInterval(); return err }, "scheduler.tick_interval"},
		{"scheduler grace window", func(c serviceConfig) serviceConfig { c.Scheduler.DueGraceWindow = nil; return c }, func(c serviceConfig) serviceConfig { c.Scheduler.DueGraceWindow = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.schedulerDueGraceWindow(); return err }, "scheduler.due_grace_window"},
		{"scheduler history entries", func(c serviceConfig) serviceConfig { c.Scheduler.MaxHistoryEntries = nil; return c }, func(c serviceConfig) serviceConfig { c.Scheduler.MaxHistoryEntries = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.schedulerMaxHistoryEntries(); return err }, "scheduler.max_history_entries"},
		{"intake tick interval", func(c serviceConfig) serviceConfig { c.Intake.TickInterval = nil; return c }, func(c serviceConfig) serviceConfig { c.Intake.TickInterval = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.intakeTickInterval(); return err }, "intake.tick_interval"},
		{"intake ack wait", func(c serviceConfig) serviceConfig { c.Intake.AckWaitSeconds = nil; return c }, func(c serviceConfig) serviceConfig { c.Intake.AckWaitSeconds = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.intakeAckWait(); return err }, "intake.ack_wait_seconds"},
		{"intake fetch batch size", func(c serviceConfig) serviceConfig { c.Intake.FetchBatchSize = nil; return c }, func(c serviceConfig) serviceConfig { c.Intake.FetchBatchSize = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.intakeFetchBatchSize(); return err }, "intake.fetch_batch_size"},
		{"intake fetch max wait", func(c serviceConfig) serviceConfig { c.Intake.FetchMaxWaitMS = nil; return c }, func(c serviceConfig) serviceConfig { c.Intake.FetchMaxWaitMS = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.intakeFetchMaxWait(); return err }, "intake.fetch_max_wait_ms"},
		{"team comms max age", func(c serviceConfig) serviceConfig { c.TeamComms.MaxAge = nil; return c }, func(c serviceConfig) serviceConfig { c.TeamComms.MaxAge = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.teamCommsMaxAge(); return err }, "team_comms.max_age"},
		{"team comms max msgs per subject", func(c serviceConfig) serviceConfig { c.TeamComms.MaxMsgsPerSubject = nil; return c }, func(c serviceConfig) serviceConfig { c.TeamComms.MaxMsgsPerSubject = &zeroInt64; return c }, func(c serviceConfig) error { _, err := c.teamCommsMaxMsgsPerSubject(); return err }, "team_comms.max_msgs_per_subject"},
		{"team comms max message bytes", func(c serviceConfig) serviceConfig { c.TeamComms.MaxMessageBytes = nil; return c }, func(c serviceConfig) serviceConfig { c.TeamComms.MaxMessageBytes = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.teamCommsMaxMessageBytes(); return err }, "team_comms.max_message_bytes"},
		{"team comms default pull limit", func(c serviceConfig) serviceConfig { c.TeamComms.DefaultPullLimit = nil; return c }, func(c serviceConfig) serviceConfig { c.TeamComms.DefaultPullLimit = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.teamCommsDefaultPullLimit(); return err }, "team_comms.default_pull_limit"},
		{"team comms max pull limit", func(c serviceConfig) serviceConfig { c.TeamComms.MaxPullLimit = nil; return c }, func(c serviceConfig) serviceConfig { c.TeamComms.MaxPullLimit = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.teamCommsMaxPullLimit(); return err }, "team_comms.max_pull_limit"},
		{"team comms pull batch size", func(c serviceConfig) serviceConfig { c.TeamComms.PullBatchSize = nil; return c }, func(c serviceConfig) serviceConfig { c.TeamComms.PullBatchSize = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.teamCommsPullBatchSize(); return err }, "team_comms.pull_batch_size"},
		{"team comms ack wait", func(c serviceConfig) serviceConfig { c.TeamComms.AckWaitSeconds = nil; return c }, func(c serviceConfig) serviceConfig { c.TeamComms.AckWaitSeconds = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.teamCommsAckWait(); return err }, "team_comms.ack_wait_seconds"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := test.get(test.missing(config)); err == nil || !strings.Contains(err.Error(), test.path+" is required") {
				t.Fatalf("missing error = %v", err)
			}
			missingCfg := test.missing(config)
			if _, err := missingCfg.settings(); err == nil || !strings.Contains(err.Error(), test.path+" is required") {
				t.Fatalf("settings() missing error = %v", err)
			}
			if err := test.get(test.invalid(config)); err == nil || !strings.Contains(err.Error(), test.path) || strings.Contains(err.Error(), "is required") {
				t.Fatalf("invalid error = %v", err)
			}
		})
	}
}

func TestServiceConfigRejectsInvalidDocuments(t *testing.T) {
	valid, err := os.ReadFile("../../infra/kubernetes/base/orchestrator/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]string{
		"empty":                        "",
		"unknown":                      string(valid) + "unknown: true\n",
		"multiple documents":           string(valid) + "---\nhttp: {}\n",
		"inverted command timeouts":    strings.Replace(string(valid), "default_command_timeout: 600", "default_command_timeout: 660", 1),
		"inverted recalc retry bounds": strings.Replace(string(valid), "retry_initial_interval: 1", "retry_initial_interval: 120", 1),
		"duration string turn timeout": strings.Replace(string(valid), "default_turn_timeout: 900", "default_turn_timeout: 15m", 1),
		"inverted team pull limits":    strings.Replace(string(valid), "default_pull_limit: 10", "default_pull_limit: 200", 1),
		"bad team max_age":             strings.Replace(string(valid), "max_age: 604800", "max_age: 0", 1),
		"bad team max_msgs":            strings.Replace(string(valid), "max_msgs_per_subject: 10000", "max_msgs_per_subject: 0", 1),
		"bad team max_message_bytes":   strings.Replace(string(valid), "max_message_bytes: 100000", "max_message_bytes: 0", 1),
		"bad team max_pull_limit":      strings.Replace(string(valid), "max_pull_limit: 100", "max_pull_limit: 0", 1),
		"bad team pull_batch_size":     strings.Replace(string(valid), "pull_batch_size: 64", "pull_batch_size: 0", 1),
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadServiceConfig(path); err == nil {
				t.Fatal("loadServiceConfig unexpectedly succeeded")
			}
		})
	}
}
