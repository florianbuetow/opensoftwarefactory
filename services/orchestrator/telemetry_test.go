package main

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestStartRunSpanUsesUnifiedTraceIDAndDetachesParent(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(recorder),
		sdktrace.WithIDGenerator(newFactoryIDGenerator()),
	)
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		_ = provider.Shutdown(context.Background())
	})

	parentCtx, parentSpan := otel.Tracer("caller").Start(context.Background(), "http.request")
	parentTraceID := parentSpan.SpanContext().TraceID().String()

	runTraceID, err := newRunID()
	if err != nil {
		t.Fatal(err)
	}
	if runTraceID == parentTraceID {
		t.Fatalf("unexpected collision between parent %s and run %s", parentTraceID, runTraceID)
	}

	_, runSpan := startRunSpan(parentCtx, "orchestrator.start_run", runTraceID, "demo/wf")
	runSpan.End()
	parentSpan.End()

	if got := runSpan.SpanContext().TraceID().String(); got != runTraceID {
		t.Fatalf("run span trace_id = %q, want %q", got, runTraceID)
	}
	ended := recorder.Ended()
	if len(ended) != 2 {
		t.Fatalf("ended spans = %d, want 2", len(ended))
	}
	var found bool
	for _, s := range ended {
		if s.Name() == "orchestrator.start_run" {
			found = true
			if s.Parent().IsValid() {
				t.Fatalf("run span must be a detached root, got parent %+v", s.Parent())
			}
			if len(s.Links()) != 1 || s.Links()[0].SpanContext.TraceID().String() != parentTraceID {
				t.Fatalf("run span links = %+v, want link to parent %s", s.Links(), parentTraceID)
			}
		}
	}
	if !found {
		t.Fatal("orchestrator.start_run span not recorded")
	}
}
