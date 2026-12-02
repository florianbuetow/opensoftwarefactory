package test

import (
	"go.opentelemetry.io/otel"
	// ok: go.no-noop-telemetry
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	// ruleid: go.no-noop-telemetry
	"go.opentelemetry.io/otel/trace/noop"
	// ruleid: go.no-noop-telemetry
	tnoop "go.opentelemetry.io/otel/trace/noop"
)

func badTelemetry() {
	// ruleid: go.no-noop-telemetry
	otel.SetTracerProvider(noop.NewTracerProvider())
	_ = tnoop.NewTracerProvider
}

func goodTelemetry() {
	// ok: go.no-noop-telemetry
	provider := sdktrace.NewTracerProvider()
	otel.SetTracerProvider(provider)
}
