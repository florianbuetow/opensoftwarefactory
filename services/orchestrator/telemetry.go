package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

type runTraceIDKey struct{}

// withRunTraceID attaches a canonical 32-hex trace ID to ctx so that a detached root span
// started with trace.WithNewRoot() uses that exact 128-bit ID as its OpenTelemetry trace_id.
func withRunTraceID(ctx context.Context, traceID string) context.Context {
	tid, err := trace.TraceIDFromHex(traceID)
	if err != nil || !tid.IsValid() {
		return ctx
	}
	return context.WithValue(ctx, runTraceIDKey{}, tid)
}

// startRunSpan starts a new detached root span whose OpenTelemetry trace_id is the run's
// canonical 32-hex UUIDv7, linking back to the triggering request span when one is present.
func startRunSpan(ctx context.Context, name, traceID, workflow string) (context.Context, trace.Span) {
	opts := []trace.SpanStartOption{
		trace.WithNewRoot(),
		trace.WithAttributes(attribute.String("factory.trace_id", traceID), attribute.String("factory.workflow", workflow)),
	}
	if link := trace.LinkFromContext(ctx); link.SpanContext.IsValid() {
		opts = append(opts, trace.WithLinks(link))
	}
	return otel.Tracer("orchestrator").Start(withRunTraceID(ctx, traceID), name, opts...)
}

// factoryIDGenerator uses a context-supplied run trace ID when present, falling back to
// cryptographically random IDs for all other spans.
type factoryIDGenerator struct {
	mu sync.Mutex
}

func newFactoryIDGenerator() *factoryIDGenerator {
	return &factoryIDGenerator{}
}

func randomBytes(dst []byte) {
	if _, err := rand.Read(dst); err != nil {
		panic(fmt.Errorf("reading cryptographic random bytes: %w", err))
	}
}

func (g *factoryIDGenerator) randomSpanID() trace.SpanID {
	var sid trace.SpanID
	for !sid.IsValid() {
		var buf [8]byte
		randomBytes(buf[:])
		if binary.LittleEndian.Uint64(buf[:]) != 0 {
			sid = trace.SpanID(buf)
		}
	}
	return sid
}

func (g *factoryIDGenerator) NewIDs(ctx context.Context) (trace.TraceID, trace.SpanID) {
	if tid, ok := ctx.Value(runTraceIDKey{}).(trace.TraceID); ok && tid.IsValid() {
		return tid, g.NewSpanID(ctx, tid)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	var tid trace.TraceID
	for !tid.IsValid() {
		randomBytes(tid[:])
	}
	return tid, g.randomSpanID()
}

func (g *factoryIDGenerator) NewSpanID(_ context.Context, _ trace.TraceID) trace.SpanID {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.randomSpanID()
}

func validateTelemetryEndpoint(endpoint string) error {
	parsed, err := url.ParseRequestURI(endpoint)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT must be an absolute HTTP(S) URL without credentials, query, or fragment")
	}
	return nil
}

func initTelemetry(ctx context.Context, service string) (func(context.Context) error, error) {
	otel.SetTextMapPropagator(propagation.TraceContext{})
	endpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"))
	if endpoint == "" {
		return nil, errors.New("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT is required")
	}
	if err := validateTelemetryEndpoint(endpoint); err != nil {
		return nil, err
	}
	exporter, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(endpoint), otlptracehttp.WithInsecure())
	if err != nil {
		return nil, err
	}
	res, err := resource.New(ctx, resource.WithAttributes(attribute.String("service.name", service)))
	if err != nil {
		return nil, errors.Join(err, exporter.Shutdown(ctx))
	}
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithBatcher(exporter),
		sdktrace.WithIDGenerator(newFactoryIDGenerator()),
	)
	otel.SetTracerProvider(provider)
	return provider.Shutdown, nil
}
