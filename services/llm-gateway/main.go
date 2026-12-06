package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() (err error) {
	configPath := flag.String("config", "/config/config.yaml", "configuration file")
	logsPath := flag.String("logs", "/logs", "log directory")
	flag.Parse()
	c, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	if c.BlobstoreURL == "" {
		blobstoreURL, envErr := requiredEnv("BLOBSTORE_URL")
		if envErr != nil {
			return envErr
		}
		c.BlobstoreURL = blobstoreURL
	}
	if c.EvaluationURL == "" {
		evaluationURL, envErr := requiredEnv("EVALUATION_URL")
		if envErr != nil {
			return envErr
		}
		c.EvaluationURL = evaluationURL
	}
	if c.Telemetry.Endpoint == "" {
		endpoint, envErr := requiredEnv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
		if envErr != nil {
			return envErr
		}
		c.Telemetry.Endpoint = endpoint
		c.Telemetry.Insecure = strings.HasPrefix(c.Telemetry.Endpoint, "http://")
	}
	var level slog.Level
	if err = level.UnmarshalText([]byte(c.LogLevel)); err != nil {
		return fmt.Errorf("log_level must be DEBUG, INFO, WARN or ERROR")
	}
	if level != slog.LevelDebug && level != slog.LevelInfo && level != slog.LevelWarn && level != slog.LevelError {
		return fmt.Errorf("unsupported log_level")
	}
	err = os.MkdirAll(*logsPath, 0o700)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(*logsPath, "gateway.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = closeAfter(err, f) }()
	logger := slog.New(slog.NewJSONHandler(io.MultiWriter(os.Stdout, f), &slog.HandlerOptions{Level: level}))
	serverCfg, err := c.resolveServer()
	if err != nil {
		return err
	}
	telemetryShutdownTimeout, err := c.Telemetry.GetShutdownTimeout()
	if err != nil {
		return err
	}
	shutdown, err := initTelemetry(context.Background(), c.Telemetry)
	if err != nil {
		return fmt.Errorf("telemetry initialization failed")
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), telemetryShutdownTimeout)
		defer cancel()
		if shutdownErr := shutdown(ctx); shutdownErr != nil {
			logger.Warn("telemetry shutdown failed")
		}
	}()
	gateway, err := newGateway(&c, logger)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if selErr := gateway.waitForSelections(ctx); selErr != nil {
		return selErr
	}
	replayCtx, replayCancel := context.WithTimeout(context.Background(), gateway.timeouts.startupReplay)
	if replayErr := gateway.replayUsageOutbox(replayCtx); replayErr != nil {
		logger.Warn("usage outbox replay incomplete", "error", replayErr)
	}
	replayCancel()
	defer gateway.transport.CloseIdleConnections()
	addr, err := requiredEnv("GATEWAY_ADDR")
	if err != nil {
		return err
	}
	server := &http.Server{Addr: addr, Handler: gateway, ReadHeaderTimeout: serverCfg.readHeaderTimeout, IdleTimeout: serverCfg.idleTimeout}
	go gateway.replayUsageOutboxLoop(ctx)
	result := make(chan error, 1)
	go func() { logger.Info("gateway listening", "address", server.Addr); result <- server.ListenAndServe() }()
	select {
	case err = <-result:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		logger.Info("gateway stopping")
		drain, cancel := context.WithTimeout(context.Background(), serverCfg.shutdownTimeout)
		defer cancel()
		if err = server.Shutdown(drain); err != nil {
			return errors.Join(err, server.Close())
		}
	}
	return nil
}

func requiredEnv(key string) (string, error) {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value, nil
	}
	return "", fmt.Errorf("%s is required", key)
}
