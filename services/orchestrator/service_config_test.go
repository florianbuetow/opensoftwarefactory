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
	if settings.MetadataSchemaVersion != 1 || settings.MaxBodyBytes != 64<<20 {
		t.Fatalf("service settings = %+v", settings)
	}
	if settings.Pipeline.DefaultMaxTurns != 40 || settings.Pipeline.MaxDepth != 8 || settings.Pipeline.DefaultMaxRejections != 5 || settings.Pipeline.DefaultTurnTimeout != 15*time.Minute || settings.Pipeline.MaxNudges != 3 {
		t.Fatalf("pipeline control settings = %+v", settings.Pipeline)
	}
	if settings.Pipeline.DefaultCapacity != 16 || settings.Pipeline.DefaultInputTimeout != 300 || settings.Pipeline.DefaultCommandTimeout != 2*time.Minute || settings.Pipeline.MaxCommandTimeout != 10*time.Minute || settings.Pipeline.MaxGroupLabel != 80 {
		t.Fatalf("pipeline execution settings = %+v", settings.Pipeline)
	}
	if settings.RecalculationBatchSize != 100 {
		t.Fatalf("recalculation batch size = %d", settings.RecalculationBatchSize)
	}
	if settings.Scheduler.TickInterval != 10*time.Second || settings.Scheduler.DueGraceWindow != time.Minute || settings.Scheduler.MaxHistoryEntries != 50 {
		t.Fatalf("scheduler settings = %+v", settings.Scheduler)
	}
	if settings.Intake.TickInterval != time.Second || settings.Intake.AckWait != 30*time.Second || settings.Intake.FetchBatchSize != 32 {
		t.Fatalf("intake settings = %+v", settings.Intake)
	}
	if settings.TeamComms.MaxAge != 168*time.Hour || settings.TeamComms.MaxMsgsPerSubject != 10000 || settings.TeamComms.MaxMessageBytes != 100000 || settings.TeamComms.DefaultPullLimit != 10 || settings.TeamComms.MaxPullLimit != 100 || settings.TeamComms.PullBatchSize != 64 {
		t.Fatalf("team_comms settings = %+v", settings.TeamComms)
	}
}

func TestServiceConfigGettersDistinguishMissingAndInvalidValues(t *testing.T) {
	config, err := loadServiceConfig("../../infra/kubernetes/base/orchestrator/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	zeroInt, zeroInt64 := 0, int64(0)
	tests := []struct {
		name    string
		missing func(serviceConfig) serviceConfig
		invalid func(serviceConfig) serviceConfig
		get     func(serviceConfig) error
		path    string
	}{
		{"metadata schema", func(c serviceConfig) serviceConfig { c.Metadata.SchemaVersion = nil; return c }, func(c serviceConfig) serviceConfig { c.Metadata.SchemaVersion = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.metadataSchemaVersion(); return err }, "metadata.schema_version"},
		{"body limit", func(c serviceConfig) serviceConfig { c.HTTP.MaxBodyBytes = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.MaxBodyBytes = &zeroInt64; return c }, func(c serviceConfig) error { _, err := c.maxBodyBytes(); return err }, "http.max_body_bytes"},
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
		{"recalculation batch size", func(c serviceConfig) serviceConfig { c.Recalculation.BatchSize = nil; return c }, func(c serviceConfig) serviceConfig { c.Recalculation.BatchSize = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.recalculationBatchSize(); return err }, "recalculation.batch_size"},
		{"scheduler tick interval", func(c serviceConfig) serviceConfig { c.Scheduler.TickInterval = nil; return c }, func(c serviceConfig) serviceConfig { c.Scheduler.TickInterval = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.schedulerTickInterval(); return err }, "scheduler.tick_interval"},
		{"scheduler grace window", func(c serviceConfig) serviceConfig { c.Scheduler.DueGraceWindow = nil; return c }, func(c serviceConfig) serviceConfig { c.Scheduler.DueGraceWindow = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.schedulerDueGraceWindow(); return err }, "scheduler.due_grace_window"},
		{"scheduler history entries", func(c serviceConfig) serviceConfig { c.Scheduler.MaxHistoryEntries = nil; return c }, func(c serviceConfig) serviceConfig { c.Scheduler.MaxHistoryEntries = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.schedulerMaxHistoryEntries(); return err }, "scheduler.max_history_entries"},
		{"intake tick interval", func(c serviceConfig) serviceConfig { c.Intake.TickInterval = nil; return c }, func(c serviceConfig) serviceConfig { c.Intake.TickInterval = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.intakeTickInterval(); return err }, "intake.tick_interval"},
		{"intake ack wait", func(c serviceConfig) serviceConfig { c.Intake.AckWaitSeconds = nil; return c }, func(c serviceConfig) serviceConfig { c.Intake.AckWaitSeconds = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.intakeAckWait(); return err }, "intake.ack_wait_seconds"},
		{"intake fetch batch size", func(c serviceConfig) serviceConfig { c.Intake.FetchBatchSize = nil; return c }, func(c serviceConfig) serviceConfig { c.Intake.FetchBatchSize = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.intakeFetchBatchSize(); return err }, "intake.fetch_batch_size"},
		{"team comms max age", func(c serviceConfig) serviceConfig { c.TeamComms.MaxAge = nil; return c }, func(c serviceConfig) serviceConfig { c.TeamComms.MaxAge = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.teamCommsMaxAge(); return err }, "team_comms.max_age"},
		{"team comms max msgs per subject", func(c serviceConfig) serviceConfig { c.TeamComms.MaxMsgsPerSubject = nil; return c }, func(c serviceConfig) serviceConfig { c.TeamComms.MaxMsgsPerSubject = &zeroInt64; return c }, func(c serviceConfig) error { _, err := c.teamCommsMaxMsgsPerSubject(); return err }, "team_comms.max_msgs_per_subject"},
		{"team comms max message bytes", func(c serviceConfig) serviceConfig { c.TeamComms.MaxMessageBytes = nil; return c }, func(c serviceConfig) serviceConfig { c.TeamComms.MaxMessageBytes = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.teamCommsMaxMessageBytes(); return err }, "team_comms.max_message_bytes"},
		{"team comms default pull limit", func(c serviceConfig) serviceConfig { c.TeamComms.DefaultPullLimit = nil; return c }, func(c serviceConfig) serviceConfig { c.TeamComms.DefaultPullLimit = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.teamCommsDefaultPullLimit(); return err }, "team_comms.default_pull_limit"},
		{"team comms max pull limit", func(c serviceConfig) serviceConfig { c.TeamComms.MaxPullLimit = nil; return c }, func(c serviceConfig) serviceConfig { c.TeamComms.MaxPullLimit = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.teamCommsMaxPullLimit(); return err }, "team_comms.max_pull_limit"},
		{"team comms pull batch size", func(c serviceConfig) serviceConfig { c.TeamComms.PullBatchSize = nil; return c }, func(c serviceConfig) serviceConfig { c.TeamComms.PullBatchSize = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.teamCommsPullBatchSize(); return err }, "team_comms.pull_batch_size"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := test.get(test.missing(config)); err == nil || !strings.Contains(err.Error(), test.path+" is required") {
				t.Fatalf("missing error = %v", err)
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
		"inverted command timeouts":    strings.Replace(string(valid), "default_command_timeout: 120", "default_command_timeout: 660", 1),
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
