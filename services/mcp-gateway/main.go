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
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "listen address")
	configPath := flag.String("config", "/config/config.yaml", "configuration file")
	flag.Parse()
	rawConfig, err := loadRuntimeConfig(*configPath)
	if err != nil {
		return err
	}
	runtime, err := rawConfig.resolve()
	if err != nil {
		return err
	}
	base := strings.TrimSpace(os.Getenv("BLOBSTORE_URL"))
	if base == "" {
		return errors.New("BLOBSTORE_URL is required")
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	shutdownTelemetry, err := initTelemetry(context.Background(), "mcp-gateway")
	if err != nil {
		return fmt.Errorf("initializing telemetry: %w", err)
	}
	defer func() {
		drain, cancel := context.WithTimeout(context.Background(), runtime.TelemetryShutdownTimeout)
		defer cancel()
		if err := shutdownTelemetry(drain); err != nil {
			log.Warn("telemetry shutdown failed", "error", err)
		}
	}()
	tracedHTTP := &http.Client{Timeout: runtime.BlobstoreTimeout, Transport: otelhttp.NewTransport(http.DefaultTransport)}
	g := newGateway(blobStore{base: base, client: tracedHTTP, maxBodyBytes: runtime.MaxBlobBytes}, log, &runtime)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Blobstore may start after this deployment. Failed startup never creates an
	// empty writable configuration over an unavailable source of truth.
	deadline := time.Now().Add(runtime.StartupWaitTimeout)
	for {
		err := g.load(ctx)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return err
		}
		log.Warn("waiting for blobstore", "error", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(runtime.StartupRetryInterval):
		}
	}
	defer g.close()
	srv := &http.Server{Addr: *addr, Handler: otelhttp.NewHandler(g.routes(), "mcp-gateway.http"), ReadHeaderTimeout: runtime.ServerReadHeaderTimeout, IdleTimeout: runtime.ServerIdleTimeout}
	result := make(chan error, 1)
	go func() { log.Info("MCP gateway listening", "address", *addr); result <- srv.ListenAndServe() }()
	select {
	case err := <-result:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.Background(), runtime.ServerShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(drain); err != nil {
			return errors.Join(err, srv.Close())
		}
	}
	return nil
}
