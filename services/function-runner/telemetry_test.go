package main

import (
	"context"
	"testing"
)

func TestValidateTelemetryEndpointAndRequiredEnv(t *testing.T) {
	if err := validateTelemetryEndpoint("http://telemetry-collector:4318/v1/traces"); err != nil {
		t.Fatalf("expected valid endpoint, got %v", err)
	}
	for _, bad := range []string{"", "not-a-url", "ftp://host/x", "http://user:pass@host/x", "http://host/x?q=1"} {
		if err := validateTelemetryEndpoint(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	if _, err := initTelemetry(context.Background(), "fn-test"); err == nil {
		t.Fatal("expected error for missing OTLP endpoint")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:4318/v1/traces")
	shutdown, err := initTelemetry(context.Background(), "fn-test")
	if err != nil {
		t.Fatalf("initTelemetry: %v", err)
	}
	_ = shutdown(context.Background())

	t.Setenv("TEST_FN_REQUIRED_VAR", "ok")
	if v, err := requiredEnv("TEST_FN_REQUIRED_VAR"); err != nil || v != "ok" {
		t.Fatalf("requiredEnv: %q, %v", v, err)
	}
	t.Setenv("TEST_FN_REQUIRED_VAR", "")
	if _, err := requiredEnv("TEST_FN_REQUIRED_VAR"); err == nil {
		t.Fatal("expected error for empty required env")
	}
	// dialTemporal fails fast when address is unreachable and timeout is tiny.
	if _, err := dialTemporal("127.0.0.1:1", "default", 1, 1); err == nil {
		t.Fatal("expected dialTemporal error on closed port")
	}
	// run() fails fast on invalid flags, missing config, missing required env vars, and invalid OTLP endpoint.
	if err := run([]string{"-unknown-flag"}); err == nil {
		t.Fatal("expected error for unknown flag")
	}
	if err := run([]string{"-config", "/nonexistent/config.yaml"}); err == nil {
		t.Fatal("expected error for missing config")
	}
	cfgPath := "../../infra/kubernetes/base/function-runner/config.yaml"
	envs := []string{"OTEL_SERVICE_NAME", "BLOBSTORE_URL", "FUNCTION_REGISTRY_URL", "FACTORY_REGISTRY_KEY", "SQLDB_URL", "TEMPORAL_ADDRESS", "TEMPORAL_NAMESPACE"}
	for i := range envs {
		for j := 0; j < i; j++ {
			t.Setenv(envs[j], "val")
		}
		t.Setenv(envs[i], "")
		if err := run([]string{"-config", cfgPath}); err == nil {
			t.Fatalf("expected error when %s is empty", envs[i])
		}
	}
	for _, env := range envs {
		t.Setenv(env, "val")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	if err := run([]string{"-config", cfgPath}); err == nil {
		t.Fatal("expected error when OTLP endpoint is empty")
	}
}
