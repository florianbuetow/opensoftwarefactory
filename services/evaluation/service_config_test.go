package main

import (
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
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadServiceConfig(path); err == nil {
				t.Fatalf("%s accepted", name)
			}
		})
	}
}
