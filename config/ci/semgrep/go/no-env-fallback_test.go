package test

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// ruleid: go.no-env-fallback
func env(key, fallback string) string {
	// ruleid: go.no-env-fallback
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// ruleid: go.no-env-fallback
func envString(key string, fallback string) string {
	// ruleid: go.no-env-fallback
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func useHelpers() (string, string) {
	// ruleid: go.no-env-fallback
	a := env("BLOB_URL", "http://blobstore:8080")
	// ruleid: go.no-env-fallback
	b := envString("NATS_STREAM", "FACTORY_WORKFLOW_EVENTS")
	return a, b
}

func inlineGetenvFallback() string {
	// ruleid: go.no-env-fallback
	base := os.Getenv("BLOBSTORE_URL")
	if base == "" {
		base = "http://blobstore:8080"
	}
	return base
}

func inlineTrimGetenvFallback() string {
	// ruleid: go.no-env-fallback
	ns := strings.TrimSpace(os.Getenv("TEMPORAL_NAMESPACE"))
	if ns == "" {
		ns = "default"
	}
	return ns
}

func inlineLookupFallback() string {
	// ruleid: go.no-env-fallback
	addr, ok := os.LookupEnv("LISTEN_ADDR")
	if !ok || addr == "" {
		addr = ":8080"
	}
	return addr
}

// ok: go.no-env-fallback
func requiredEnv(key string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("%s is required", key)
}

func requireEndpoint() (string, error) {
	// ok: go.no-env-fallback
	endpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"))
	if endpoint == "" {
		return "", errors.New("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT is required")
	}
	return endpoint, nil
}

func requireBlobstoreURL() error {
	// ok: go.no-env-fallback
	base := strings.TrimSpace(os.Getenv("BLOBSTORE_URL"))
	if base == "" {
		return errors.New("BLOBSTORE_URL is required")
	}
	return nil
}

func inlineReturnFallback() string {
	// ruleid: go.no-env-fallback
	v := os.Getenv("PORT")
	if v == "" {
		return "8080"
	}
	return v
}
