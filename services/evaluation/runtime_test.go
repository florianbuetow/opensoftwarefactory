package main

import (
	"path/filepath"
	"testing"
)

func TestWriterLockExcludesSecondProcessOwner(t *testing.T) {
	if _, err := acquireWriterLock(""); err == nil {
		t.Fatal("empty lock path accepted")
	}
	var nilLock *writerLock
	if err := nilLock.Close(); err != nil {
		t.Fatalf("nil lock close: %v", err)
	}
	path := filepath.Join(t.TempDir(), "writer.lock")
	first, err := acquireWriterLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, secondErr := acquireWriterLock(path); secondErr == nil {
		_ = second.Close()
		t.Fatal("second writer acquired lock")
	}
	if err = first.Close(); err != nil {
		t.Fatal(err)
	}
	third, err := acquireWriterLock(path)
	if err != nil {
		t.Fatalf("lock was not released: %v", err)
	}
	_ = third.Close()
}

func TestInitTelemetryAndEnv(t *testing.T) {
	t.Setenv("EVALUATION_TEST_ENV", "")
	if _, err := requiredEnv("EVALUATION_TEST_ENV"); err == nil {
		t.Fatal("expected error for unset requiredEnv")
	}
	t.Setenv("EVALUATION_TEST_ENV", "custom")
	var bound string
	if err := loadRequiredEnv([]envBinding{{&bound, "EVALUATION_TEST_ENV"}}); err != nil || bound != "custom" {
		t.Fatalf("loadRequiredEnv = (%q, %v)", bound, err)
	}
	if err := loadRequiredEnv([]envBinding{{&bound, "EVALUATION_TEST_MISSING"}}); err == nil {
		t.Fatal("expected error for missing envBinding")
	}

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	if _, err := initTelemetry(t.Context()); err == nil {
		t.Fatal("expected error for empty OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
	}

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:4318/v1/traces")
	shutdown, err := initTelemetry(t.Context())
	if err != nil {
		t.Fatalf("initTelemetry: %v", err)
	}
	if err := shutdown(t.Context()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}
