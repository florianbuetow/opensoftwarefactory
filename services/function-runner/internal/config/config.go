// Package config loads and validates host-mapped function-runner settings.
package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Config holds all operational timeouts and resource ceilings for function-runner.
// Every duration is configured in seconds and must be positive.
type Config struct {
	GoProxy                  string `yaml:"go_proxy"`
	GoSumDB                  string `yaml:"go_sumdb"`
	GoBinary                 string `yaml:"go_binary"`
	HTTPReadTimeoutSeconds   int    `yaml:"http_read_timeout_seconds"`
	HTTPWriteTimeoutSeconds  int    `yaml:"http_write_timeout_seconds"`
	HTTPIdleTimeoutSeconds   int    `yaml:"http_idle_timeout_seconds"`
	HTTPShutdownSeconds      int    `yaml:"http_shutdown_seconds"`
	BlobstoreTimeoutSeconds  int    `yaml:"blobstore_timeout_seconds"`
	RegistryTimeoutSeconds   int    `yaml:"registry_timeout_seconds"`
	SQLDBTimeoutSeconds      int    `yaml:"sqldb_timeout_seconds"`
	TemporalDialSeconds      int    `yaml:"temporal_dial_timeout_seconds"`
	TemporalRetrySeconds     int    `yaml:"temporal_dial_retry_seconds"`
	HeartbeatIntervalSeconds int    `yaml:"heartbeat_interval_seconds"`
	TelemetryShutdownSeconds int    `yaml:"telemetry_shutdown_seconds"`
	BuildConcurrency         int    `yaml:"build_concurrency"`
	BuildTimeoutSeconds      int    `yaml:"build_timeout_seconds"`
	ResolveTimeoutSeconds    int    `yaml:"resolve_timeout_seconds"`
	FormatTimeoutSeconds     int    `yaml:"format_timeout_seconds"`
	BuildArtifactTTLSeconds  int    `yaml:"build_artifact_ttl_seconds"`
	ExecConcurrency          int    `yaml:"exec_concurrency"`
	ExecTimeoutSeconds       int    `yaml:"exec_timeout_seconds"`
	TestTimeoutSeconds       int    `yaml:"test_timeout_seconds"`
	ReportHeadroomSeconds    int    `yaml:"report_headroom_seconds"`
	MaxMemoryPages           int    `yaml:"max_memory_pages"`
	MaxSourceBytes           int    `yaml:"max_source_bytes"`
	MaxModuleDownloadBytes   int    `yaml:"max_module_download_bytes"`
	MaxWASMBytes             int    `yaml:"max_wasm_bytes"`
	MaxCompilerOutputBytes   int    `yaml:"max_compiler_output_bytes"`
	MaxInputBytes            int    `yaml:"max_input_bytes"`
	MaxFileCount             int    `yaml:"max_file_count"`
	MaxFileBytes             int    `yaml:"max_file_bytes"`
	MaxTotalInputBytes       int    `yaml:"max_total_input_bytes"`
	MaxOutputBytes           int    `yaml:"max_output_bytes"`
	MaxLogEntries            int    `yaml:"max_log_entries"`
	MaxLogBytes              int    `yaml:"max_log_bytes"`
	MaxStderrBytes           int    `yaml:"max_stderr_bytes"`
	MaxDiagnosticBytes       int    `yaml:"max_diagnostic_bytes"`
	DiagnosticRetentionSecs  int    `yaml:"diagnostic_retention_seconds"`
}

// Load reads and validates a YAML configuration file, failing fast on missing or invalid values.
func Load(path string) (_ Config, err error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return Config{}, fmt.Errorf("reading config %q: %w", path, err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	data, err := io.ReadAll(f)
	if err != nil {
		return Config{}, fmt.Errorf("reading config %q: %w", path, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parsing config %q: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("invalid config %q: %w", path, err)
	}
	return cfg, nil
}

// Validate enforces positive values and compatible totals for all required settings.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.GoProxy) == "" {
		return fmt.Errorf("go_proxy is required")
	}
	if strings.TrimSpace(c.GoSumDB) == "" {
		return fmt.Errorf("go_sumdb is required")
	}
	if strings.TrimSpace(c.GoBinary) == "" {
		return fmt.Errorf("go_binary is required")
	}
	checks := []struct {
		name string
		val  int
	}{
		{"http_read_timeout_seconds", c.HTTPReadTimeoutSeconds},
		{"http_write_timeout_seconds", c.HTTPWriteTimeoutSeconds},
		{"http_idle_timeout_seconds", c.HTTPIdleTimeoutSeconds},
		{"http_shutdown_seconds", c.HTTPShutdownSeconds},
		{"blobstore_timeout_seconds", c.BlobstoreTimeoutSeconds},
		{"registry_timeout_seconds", c.RegistryTimeoutSeconds},
		{"sqldb_timeout_seconds", c.SQLDBTimeoutSeconds},
		{"temporal_dial_timeout_seconds", c.TemporalDialSeconds},
		{"temporal_dial_retry_seconds", c.TemporalRetrySeconds},
		{"heartbeat_interval_seconds", c.HeartbeatIntervalSeconds},
		{"telemetry_shutdown_seconds", c.TelemetryShutdownSeconds},
		{"build_concurrency", c.BuildConcurrency},
		{"build_timeout_seconds", c.BuildTimeoutSeconds},
		{"resolve_timeout_seconds", c.ResolveTimeoutSeconds},
		{"format_timeout_seconds", c.FormatTimeoutSeconds},
		{"build_artifact_ttl_seconds", c.BuildArtifactTTLSeconds},
		{"exec_concurrency", c.ExecConcurrency},
		{"exec_timeout_seconds", c.ExecTimeoutSeconds},
		{"test_timeout_seconds", c.TestTimeoutSeconds},
		{"report_headroom_seconds", c.ReportHeadroomSeconds},
		{"max_memory_pages", c.MaxMemoryPages},
		{"max_source_bytes", c.MaxSourceBytes},
		{"max_module_download_bytes", c.MaxModuleDownloadBytes},
		{"max_wasm_bytes", c.MaxWASMBytes},
		{"max_compiler_output_bytes", c.MaxCompilerOutputBytes},
		{"max_input_bytes", c.MaxInputBytes},
		{"max_file_count", c.MaxFileCount},
		{"max_file_bytes", c.MaxFileBytes},
		{"max_total_input_bytes", c.MaxTotalInputBytes},
		{"max_output_bytes", c.MaxOutputBytes},
		{"max_log_entries", c.MaxLogEntries},
		{"max_log_bytes", c.MaxLogBytes},
		{"max_stderr_bytes", c.MaxStderrBytes},
		{"max_diagnostic_bytes", c.MaxDiagnosticBytes},
		{"diagnostic_retention_seconds", c.DiagnosticRetentionSecs},
	}
	for _, chk := range checks {
		if chk.val <= 0 {
			return fmt.Errorf("%s must be greater than zero", chk.name)
		}
	}
	if c.MaxTotalInputBytes < c.MaxInputBytes {
		return fmt.Errorf("max_total_input_bytes (%d) must be >= max_input_bytes (%d)", c.MaxTotalInputBytes, c.MaxInputBytes)
	}
	if c.MaxTotalInputBytes < c.MaxFileBytes {
		return fmt.Errorf("max_total_input_bytes (%d) must be >= max_file_bytes (%d)", c.MaxTotalInputBytes, c.MaxFileBytes)
	}
	if c.ExecTimeoutSeconds <= c.ReportHeadroomSeconds {
		return fmt.Errorf("exec_timeout_seconds (%d) must be > report_headroom_seconds (%d)", c.ExecTimeoutSeconds, c.ReportHeadroomSeconds)
	}
	return nil
}

// Seconds converts a configured integer second value to time.Duration.
func Seconds(n int) time.Duration {
	return time.Duration(n) * time.Second
}
