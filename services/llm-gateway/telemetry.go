package main

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// TelemetryConfig is where the gateway sends its traces.
type TelemetryConfig struct {
	QueueSize              *int   `yaml:"queue_size"`
	BatchSize              *int   `yaml:"batch_size"`
	ShutdownTimeoutSeconds *int   `yaml:"shutdown_timeout_seconds"`
	Endpoint               string `yaml:"endpoint"`
	Insecure               bool   `yaml:"insecure"`
}

// GetShutdownTimeout returns the configured telemetry shutdown timeout.
func (c TelemetryConfig) GetShutdownTimeout() (time.Duration, error) {
	return positiveSeconds("telemetry.shutdown_timeout_seconds", c.ShutdownTimeoutSeconds)
}

// GetQueueSize returns the configured telemetry span queue size.
func (c TelemetryConfig) GetQueueSize() (int, error) {
	return positiveInt("telemetry.queue_size", c.QueueSize)
}

// GetBatchSize returns the configured telemetry span batch size.
func (c TelemetryConfig) GetBatchSize() (int, error) {
	n, err := positiveInt("telemetry.batch_size", c.BatchSize)
	if err != nil {
		return 0, err
	}
	queue, err := c.GetQueueSize()
	if err != nil {
		return 0, err
	}
	if n > queue {
		return 0, errors.New("telemetry.batch_size must not exceed telemetry.queue_size")
	}
	return n, nil
}

func initTelemetry(ctx context.Context, config TelemetryConfig) (func(context.Context) error, error) {
	queueSize, err := config.GetQueueSize()
	if err != nil {
		return nil, err
	}
	batchSize, err := config.GetBatchSize()
	if err != nil {
		return nil, err
	}
	otel.SetTextMapPropagator(propagation.TraceContext{})

	endpoint := strings.TrimSpace(config.Endpoint)
	if endpoint == "" {
		return nil, errors.New("telemetry endpoint is required")
	}
	err = validateTelemetryEndpoint(endpoint)
	if err != nil {
		return nil, err
	}

	exporterOptions := []otlptracehttp.Option{
		otlptracehttp.WithEndpointURL(endpoint),
	}
	if config.Insecure {
		exporterOptions = append(exporterOptions, otlptracehttp.WithInsecure())
	}

	exporter, err := otlptracehttp.New(ctx, exporterOptions...)
	if err != nil {
		return nil, err
	}

	serviceResource, err := resource.New(
		ctx,
		resource.WithAttributes(attribute.String("service.name", "llm-gateway")),
	)
	if err != nil {
		return nil, errors.Join(err, exporter.Shutdown(ctx))
	}

	provider := sdktrace.NewTracerProvider(
		sdktrace.WithResource(serviceResource),
		sdktrace.WithBatcher(
			exporter,
			sdktrace.WithMaxQueueSize(queueSize),
			sdktrace.WithMaxExportBatchSize(batchSize),
		),
	)
	otel.SetTracerProvider(provider)

	return provider.Shutdown, nil
}

func validateTelemetryEndpoint(endpoint string) error {
	parsed, err := url.ParseRequestURI(endpoint)
	if err != nil || parsed.Host == "" || (parsed.Scheme != schemeHTTP && parsed.Scheme != schemeHTTPS) ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("telemetry endpoint must be an absolute HTTP(S) URL without credentials, query, or fragment")
	}
	return nil
}
