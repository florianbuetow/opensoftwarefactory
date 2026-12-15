package config_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

import "opensoftwarefactory/function-runner/internal/config"

func validYAML() string {
	return `go_proxy: https://proxy.golang.org,direct
go_sumdb: sum.golang.org
go_binary: go
http_read_timeout_seconds: 30
http_write_timeout_seconds: 120
http_idle_timeout_seconds: 120
http_shutdown_seconds: 15
blobstore_timeout_seconds: 15
registry_timeout_seconds: 15
sqldb_timeout_seconds: 15
temporal_dial_timeout_seconds: 30
temporal_dial_retry_seconds: 2
heartbeat_interval_seconds: 5
telemetry_shutdown_seconds: 5
build_concurrency: 2
build_timeout_seconds: 90
resolve_timeout_seconds: 45
format_timeout_seconds: 10
build_artifact_ttl_seconds: 1800
exec_concurrency: 4
exec_timeout_seconds: 30
test_timeout_seconds: 30
report_headroom_seconds: 2
max_memory_pages: 512
max_source_bytes: 262144
max_module_download_bytes: 33554432
max_wasm_bytes: 16777216
max_compiler_output_bytes: 131072
max_input_bytes: 2097152
max_file_count: 16
max_file_bytes: 2097152
max_total_input_bytes: 8388608
max_output_bytes: 2097152
max_log_entries: 128
max_log_bytes: 32768
max_stderr_bytes: 32768
max_diagnostic_bytes: 65536
diagnostic_retention_seconds: 86400
`
}

func TestConfigLoadAndValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(validYAML()), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load valid config: %v", err)
	}
	if config.Seconds(cfg.ExecTimeoutSeconds) != 30*time.Second {
		t.Fatalf("Seconds mismatch: %v", config.Seconds(cfg.ExecTimeoutSeconds))
	}

	// Invalid YAML fails fast.
	badPath := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(badPath, []byte(":::bad"), 0o600); err != nil {
		t.Fatalf("write bad: %v", err)
	}
	if _, err := config.Load(badPath); err == nil {
		t.Fatal("expected error for invalid YAML")
	}
	// Missing file fails fast.
	if _, err := config.Load(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Fatal("expected error for missing config file")
	}

	// Incompatible totals fail fast.
	bad := cfg
	bad.MaxTotalInputBytes = bad.MaxInputBytes - 1
	if err := bad.Validate(); err == nil {
		t.Fatal("expected error when max_total_input_bytes < max_input_bytes")
	}

	bad2 := cfg
	bad2.ExecTimeoutSeconds = bad2.ReportHeadroomSeconds
	if err := bad2.Validate(); err == nil {
		t.Fatal("expected error when exec_timeout_seconds <= report_headroom_seconds")
	}

	bad3 := cfg
	bad3.BuildConcurrency = 0
	if err := bad3.Validate(); err == nil {
		t.Fatal("expected error when build_concurrency == 0")
	}
	for _, mut := range []func(*config.Config){
		func(c *config.Config) { c.GoProxy = "" },
		func(c *config.Config) { c.GoSumDB = "" },
		func(c *config.Config) { c.GoBinary = "" },
		func(c *config.Config) { c.MaxTotalInputBytes = c.MaxFileBytes - 1 },
	} {
		copyCfg := cfg
		mut(&copyCfg)
		if err := copyCfg.Validate(); err == nil {
			t.Fatal("expected validation failure")
		}
	}
}
