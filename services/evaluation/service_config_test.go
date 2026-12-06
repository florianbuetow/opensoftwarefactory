package main

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadServiceConfig(t *testing.T) {
	config, err := loadServiceConfig("../../infra/kubernetes/base/evaluation/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	settings, err := config.settings()
	if err != nil {
		t.Fatal(err)
	}
	if settings != testServiceSettings() {
		t.Fatalf("settings = %+v", settings)
	}
}

func TestServiceConfigGettersDistinguishMissingAndInvalidValues(t *testing.T) {
	config, err := loadServiceConfig("../../infra/kubernetes/base/evaluation/config.yaml")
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
		{"run default", func(c serviceConfig) serviceConfig { c.Runs.Default = nil; return c }, func(c serviceConfig) serviceConfig { c.Runs.Default = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.runDefaultLimit(); return err }, "runs.default_limit"},
		{"run maximum", func(c serviceConfig) serviceConfig { c.Runs.Maximum = nil; return c }, func(c serviceConfig) serviceConfig { c.Runs.Maximum = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.runMaxLimit(); return err }, "runs.max_limit"},
		{"measurement default", func(c serviceConfig) serviceConfig { c.Measurements.Default = nil; return c }, func(c serviceConfig) serviceConfig { c.Measurements.Default = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.measurementDefaultLimit(); return err }, "measurements.default_limit"},
		{"measurement maximum", func(c serviceConfig) serviceConfig { c.Measurements.Maximum = nil; return c }, func(c serviceConfig) serviceConfig { c.Measurements.Maximum = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.measurementMaxLimit(); return err }, "measurements.max_limit"},
		{"artifact preview", func(c serviceConfig) serviceConfig { c.ArtifactPreview.MaxBytes = nil; return c }, func(c serviceConfig) serviceConfig { c.ArtifactPreview.MaxBytes = &zeroInt64; return c }, func(c serviceConfig) error { _, err := c.artifactPreviewMaxBytes(); return err }, "artifact_preview.max_bytes"},
		{"evidence default", func(c serviceConfig) serviceConfig { c.Evidence.Default = nil; return c }, func(c serviceConfig) serviceConfig { c.Evidence.Default = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.evidenceDefaultLimit(); return err }, "evidence.default_limit"},
		{"evidence maximum", func(c serviceConfig) serviceConfig { c.Evidence.Maximum = nil; return c }, func(c serviceConfig) serviceConfig { c.Evidence.Maximum = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.evidenceMaxLimit(); return err }, "evidence.max_limit"},
		{"evidence padding", func(c serviceConfig) serviceConfig { c.Evidence.WindowPaddingSeconds = nil; return c }, func(c serviceConfig) serviceConfig { c.Evidence.WindowPaddingSeconds = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.evidenceWindowPadding(); return err }, "evidence.window_padding_seconds"},
		{"hour buckets", func(c serviceConfig) serviceConfig { c.Series.MaxHourBuckets = nil; return c }, func(c serviceConfig) serviceConfig { c.Series.MaxHourBuckets = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.seriesMaxHourBuckets(); return err }, "series.max_hour_buckets"},
		{"snapshot size", func(c serviceConfig) serviceConfig { c.Projection.SnapshotChunkSize = nil; return c }, func(c serviceConfig) serviceConfig { c.Projection.SnapshotChunkSize = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.snapshotChunkSize(); return err }, "projection.snapshot_chunk_size"},
		{"projection poll", func(c serviceConfig) serviceConfig { c.Projection.PollIntervalSeconds = nil; return c }, func(c serviceConfig) serviceConfig { c.Projection.PollIntervalSeconds = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.projectionPollInterval(); return err }, "projection.poll_interval_seconds"},
		{"http read header", func(c serviceConfig) serviceConfig { c.HTTP.ReadHeaderTimeoutSeconds = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.ReadHeaderTimeoutSeconds = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.httpReadHeaderTimeout(); return err }, "http.read_header_timeout_seconds"},
		{"http idle", func(c serviceConfig) serviceConfig { c.HTTP.IdleTimeoutSeconds = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.IdleTimeoutSeconds = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.httpIdleTimeout(); return err }, "http.idle_timeout_seconds"},
		{"http shutdown", func(c serviceConfig) serviceConfig { c.HTTP.ShutdownTimeoutSeconds = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.ShutdownTimeoutSeconds = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.httpShutdownTimeout(); return err }, "http.shutdown_timeout_seconds"},
		{"telemetry shutdown", func(c serviceConfig) serviceConfig { c.HTTP.TelemetryShutdownTimeoutSeconds = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.TelemetryShutdownTimeoutSeconds = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.telemetryShutdownTimeout(); return err }, "http.telemetry_shutdown_timeout_seconds"},
		{"http client", func(c serviceConfig) serviceConfig { c.HTTP.ClientTimeoutSeconds = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.ClientTimeoutSeconds = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.httpClientTimeout(); return err }, "http.client_timeout_seconds"},
		{"sqldb timeout", func(c serviceConfig) serviceConfig { c.HTTP.SQLDBTimeoutSeconds = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.SQLDBTimeoutSeconds = &zeroInt; return c }, func(c serviceConfig) error { _, err := c.sqldbTimeout(); return err }, "http.sqldb_timeout_seconds"},
		{"set body bytes", func(c serviceConfig) serviceConfig { c.HTTP.MaxSetBodyBytes = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.MaxSetBodyBytes = &zeroInt64; return c }, func(c serviceConfig) error { _, err := c.maxSetBodyBytes(); return err }, "http.max_set_body_bytes"},
		{"request body bytes", func(c serviceConfig) serviceConfig { c.HTTP.MaxRequestBodyBytes = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.MaxRequestBodyBytes = &zeroInt64; return c }, func(c serviceConfig) error { _, err := c.maxRequestBodyBytes(); return err }, "http.max_request_body_bytes"},
		{"blob bytes", func(c serviceConfig) serviceConfig { c.HTTP.MaxBlobBytes = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.MaxBlobBytes = &zeroInt64; return c }, func(c serviceConfig) error { _, err := c.maxBlobBytes(); return err }, "http.max_blob_bytes"},
		{"json response bytes", func(c serviceConfig) serviceConfig { c.HTTP.MaxJSONResponseBytes = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.MaxJSONResponseBytes = &zeroInt64; return c }, func(c serviceConfig) error { _, err := c.maxJSONResponseBytes(); return err }, "http.max_json_response_bytes"},
		{"openobserve response bytes", func(c serviceConfig) serviceConfig { c.HTTP.MaxOpenObserveResponseBytes = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.MaxOpenObserveResponseBytes = &zeroInt64; return c }, func(c serviceConfig) error { _, err := c.maxOpenObserveResponseBytes(); return err }, "http.max_openobserve_response_bytes"},
		{"orchestrator response bytes", func(c serviceConfig) serviceConfig { c.HTTP.MaxOrchestratorResponseBytes = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.MaxOrchestratorResponseBytes = &zeroInt64; return c }, func(c serviceConfig) error { _, err := c.maxOrchestratorResponseBytes(); return err }, "http.max_orchestrator_response_bytes"},
		{"error body bytes", func(c serviceConfig) serviceConfig { c.HTTP.MaxErrorBodyBytes = nil; return c }, func(c serviceConfig) serviceConfig { c.HTTP.MaxErrorBodyBytes = &zeroInt64; return c }, func(c serviceConfig) error { _, err := c.maxErrorBodyBytes(); return err }, "http.max_error_body_bytes"},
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
	valid, err := os.ReadFile("../../infra/kubernetes/base/evaluation/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]string{
		"empty":                       "",
		"unknown":                     string(valid) + "unknown: true\n",
		"multiple documents":          string(valid) + "---\nruns: {}\n",
		"inverted run limits":         strings.Replace(string(valid), "default_limit: 50", "default_limit: 201", 1),
		"inverted measurement limits": strings.Replace(string(valid), "default_limit: 100", "default_limit: 1001", 1),
		"inverted evidence limits":    strings.Replace(string(valid), "  default_limit: 100\n  max_limit: 1000\n  window_padding_seconds: 300\nseries:", "  default_limit: 1001\n  max_limit: 1000\n  window_padding_seconds: 300\nseries:", 1),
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

func TestArtifactPreviewLimitReservesOverflowProbeByte(t *testing.T) {
	config, err := loadServiceConfig("../../infra/kubernetes/base/evaluation/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	maximum := int64(math.MaxInt64)
	config.ArtifactPreview.MaxBytes = &maximum
	if _, err := config.artifactPreviewMaxBytes(); err == nil || !strings.Contains(err.Error(), "artifact_preview.max_bytes") {
		t.Fatalf("maximum limit error = %v", err)
	}
}
