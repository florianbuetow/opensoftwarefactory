package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
)

func TestInitTelemetryAndRequiredEnv(t *testing.T) {
	t.Setenv("AGENT_TEST_ENV", "")
	if _, err := requiredEnv("AGENT_TEST_ENV"); err == nil {
		t.Fatal("expected error for unset requiredEnv")
	}
	t.Setenv("AGENT_TEST_ENV", "  configured  ")
	var bound string
	if err := loadRequiredEnv([]envBinding{{&bound, "AGENT_TEST_ENV"}}); err != nil || bound != "configured" {
		t.Fatalf("loadRequiredEnv = (%q, %v), want (configured, nil)", bound, err)
	}
	if err := loadRequiredEnv([]envBinding{{&bound, "AGENT_TEST_MISSING"}}); err == nil {
		t.Fatal("expected error for missing envBinding")
	}

	previousProvider := otel.GetTracerProvider()
	previousPropagator := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(previousProvider)
		otel.SetTextMapPropagator(previousPropagator)
	})

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	if _, initErr := initTelemetry(t.Context(), "agent-test"); initErr == nil {
		t.Fatal("expected error for empty OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
	}

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "https://user:pass@collector.example/v1/traces")
	if _, initErr := initTelemetry(t.Context(), "agent-test"); initErr == nil {
		t.Fatal("expected error for credentialed OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
	}

	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(collector.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", collector.URL)
	shutdown, err := initTelemetry(context.Background(), "agent-test")
	if err != nil {
		t.Fatalf("initTelemetry: %v", err)
	}
	if shutdownErr := shutdown(context.Background()); shutdownErr != nil {
		t.Fatalf("shutdown: %v", shutdownErr)
	}
}
