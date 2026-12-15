// Command function-runner compiles, tests, and executes Go WASI functions for the Open Software Factory.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/contrib/opentelemetry"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/worker"
)

import (
	"opensoftwarefactory/function-runner/internal/builder"
	"opensoftwarefactory/function-runner/internal/config"
	"opensoftwarefactory/function-runner/internal/runtime"
	"opensoftwarefactory/function-runner/internal/server"
	"opensoftwarefactory/function-runner/internal/store"
)

const (
	functionTaskQueue = "function"
	functionActivity  = "Process"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("function-runner", flag.ContinueOnError)
	addr := fs.String("addr", ":8080", "HTTP listen address")
	configPath := fs.String("config", "/config/config.yaml", "function-runner settings YAML")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	serviceName, err := requiredEnv("OTEL_SERVICE_NAME")
	if err != nil {
		return err
	}
	blobURL, err := requiredEnv("BLOBSTORE_URL")
	if err != nil {
		return err
	}
	registryURL, err := requiredEnv("FUNCTION_REGISTRY_URL")
	if err != nil {
		return err
	}
	registryKey, err := requiredEnv("FACTORY_REGISTRY_KEY")
	if err != nil {
		return err
	}
	sqldbURL, err := requiredEnv("SQLDB_URL")
	if err != nil {
		return err
	}
	temporalAddr, err := requiredEnv("TEMPORAL_ADDRESS")
	if err != nil {
		return err
	}
	temporalNS, err := requiredEnv("TEMPORAL_NAMESPACE")
	if err != nil {
		return err
	}

	shutdownTelemetry, err := initTelemetry(context.Background(), serviceName)
	if err != nil {
		return fmt.Errorf("initializing telemetry: %w", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), config.Seconds(cfg.TelemetryShutdownSeconds))
		defer cancel()
		if sErr := shutdownTelemetry(ctx); sErr != nil {
			logger.Error("telemetry shutdown failed", "error", sErr)
		}
	}()

	clients := store.NewClients(&cfg, blobURL, registryURL, registryKey, sqldbURL)
	exec := runtime.NewExecutor(&cfg)
	bldr := builder.NewBuilder(&cfg, exec)
	svc := server.NewService(&cfg, bldr, exec, clients.Blobs, clients.Registry, clients.SQLDB, clients.SQLDB, clients.SQLDB, logger)

	tracingInterceptor, err := opentelemetry.NewTracingInterceptor(opentelemetry.TracerOptions{})
	if err != nil {
		return fmt.Errorf("creating Temporal tracing interceptor: %w", err)
	}
	temporalClient, err := dialTemporal(temporalAddr, temporalNS, config.Seconds(cfg.TemporalDialSeconds), config.Seconds(cfg.TemporalRetrySeconds), tracingInterceptor)
	if err != nil {
		return fmt.Errorf("dialing Temporal: %w", err)
	}
	defer temporalClient.Close()

	w := worker.New(temporalClient, functionTaskQueue, worker.Options{
		MaxConcurrentActivityExecutionSize: cfg.ExecConcurrency,
	})
	w.RegisterActivityWithOptions(svc.RunFunctionActivity, activity.RegisterOptions{Name: functionActivity})

	if err := w.Start(); err != nil {
		return fmt.Errorf("starting Temporal worker: %w", err)
	}
	defer w.Stop()

	httpServer := &http.Server{
		Addr:         *addr,
		Handler:      otelhttp.NewHandler(svc.Handler(), serviceName),
		ReadTimeout:  config.Seconds(cfg.HTTPReadTimeoutSeconds),
		WriteTimeout: config.Seconds(cfg.HTTPWriteTimeoutSeconds),
		IdleTimeout:  config.Seconds(cfg.HTTPIdleTimeoutSeconds),
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("function-runner listening", "addr", *addr, "queue", functionTaskQueue, "compiler", bldr.GoVersion())
		if sErr := httpServer.ListenAndServe(); sErr != nil && !errors.Is(sErr, http.ErrServerClosed) {
			errCh <- sErr
		}
		close(errCh)
	}()

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	select {
	case sErr := <-errCh:
		return sErr
	case <-sigCtx.Done():
		logger.Info("shutting down function-runner")
		shutCtx, cancel := context.WithTimeout(context.Background(), config.Seconds(cfg.HTTPShutdownSeconds))
		defer cancel()
		return httpServer.Shutdown(shutCtx)
	}
}

func dialTemporal(hostPort, namespace string, timeout, retryInterval time.Duration, interceptors ...interceptor.ClientInterceptor) (client.Client, error) {
	opts := client.Options{
		HostPort:     hostPort,
		Namespace:    namespace,
		Interceptors: interceptors,
	}
	deadline := time.Now().Add(timeout)
	for {
		c, err := client.Dial(opts)
		if err == nil || time.Now().After(deadline) {
			return c, err
		}
		time.Sleep(retryInterval)
	}
}

func requiredEnv(name string) (string, error) {
	val := strings.TrimSpace(os.Getenv(name))
	if val == "" {
		return "", fmt.Errorf("environment variable %s is required", name)
	}
	return val, nil
}
