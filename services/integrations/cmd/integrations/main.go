// Package main runs the opensoftwarefactory integrations service.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

import (
	"opensoftwarefactory/integrations/internal/config"
	"opensoftwarefactory/integrations/internal/intake"
	"opensoftwarefactory/integrations/internal/oauth"
	"opensoftwarefactory/integrations/internal/providers"
	"opensoftwarefactory/integrations/internal/providers/confluence"
	"opensoftwarefactory/integrations/internal/providers/discord"
	"opensoftwarefactory/integrations/internal/providers/jira"
	"opensoftwarefactory/integrations/internal/providers/linear"
	"opensoftwarefactory/integrations/internal/providers/slack"
	"opensoftwarefactory/integrations/internal/providers/telegram"
	"opensoftwarefactory/integrations/internal/providers/trello"
	"opensoftwarefactory/integrations/internal/providers/twitch"
	"opensoftwarefactory/integrations/internal/server"
	"opensoftwarefactory/integrations/internal/store"
	"opensoftwarefactory/integrations/internal/transport"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := run(log); err != nil {
		log.Error("integrations failed", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfgPath, err := requiredEnv("INTEGRATIONS_CONFIG")
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	natsUser, err := requiredEnv("NATS_INTEGRATIONS_USER")
	if err != nil {
		return err
	}
	natsPassword, err := requiredEnv("NATS_INTEGRATIONS_PASSWORD")
	if err != nil {
		return err
	}

	shutdownTelemetry, err := initTelemetry(ctx)
	if err != nil {
		return err
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.TelemetryShutdownTimeout)
		defer cancel()
		if shutErr := shutdownTelemetry(shutdownCtx); shutErr != nil {
			log.Warn("telemetry shutdown failed", "error", shutErr)
		}
	}()

	httpClient := &http.Client{
		Timeout:   cfg.APITimeout,
		Transport: otelhttp.NewTransport(http.DefaultTransport),
	}
	tc := transport.NewClient(httpClient, cfg.APITimeout, cfg.MaxResponseBytes)
	blobs := store.NewHTTPBlobStore(cfg.BlobstoreURL, httpClient, cfg.MaxBlobBytes)
	secrets, err := store.NewKubeSecretStore(cfg.KubeAPIURL, cfg.PodNamespace, cfg.KubeTokenFile, cfg.KubeTimeout, cfg.MaxResponseBytes)
	if err != nil {
		return err
	}
	oauthMgr := oauth.NewManager(secrets, server.SecretName, cfg.TokenRefreshSkew)

	nc, err := nats.Connect(cfg.NATSURL, nats.UserInfo(natsUser, natsPassword))
	if err != nil {
		return fmt.Errorf("connecting to NATS: %w", err)
	}
	defer nc.Close()

	js, err := jetstream.New(nc)
	if err != nil {
		return fmt.Errorf("initializing JetStream: %w", err)
	}
	publisher := intake.NewPublisher(js)
	reg := registerProviders(&cfg, tc, oauthMgr)

	srv := server.New(&cfg, reg, blobs, secrets, oauthMgr, publisher, tc, log)
	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           otelhttp.NewHandler(srv.Handler(), "integrations"),
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("integrations listening", "addr", cfg.ListenAddr)
		if serveErr := httpSrv.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
	}()

	go func() {
		if ensureErr := intake.EnsureStream(ctx, js, cfg.IntegrationStream, cfg.StreamDuplicates, cfg.StreamProvisionRetry, log); ensureErr != nil {
			if ctx.Err() == nil {
				log.Error("provisioning integration stream failed", "error", ensureErr)
			}
			return
		}
		srv.SetReady(true)
		srv.Run(ctx)
	}()

	select {
	case serveErr := <-errCh:
		return serveErr
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		return httpSrv.Shutdown(shutdownCtx)
	}
}

func registerProviders(cfg *config.Config, tc *transport.Client, oauthMgr *oauth.Manager) *providers.Registry {
	pollSec := int(cfg.DefaultPollInterval / time.Second)
	cooldownSec := int(cfg.DefaultCooldown / time.Second)
	trelloProv := trello.New(tc, cfg)
	twitchProv := twitch.New(tc, cfg.TwitchAPIURL, cfg.TwitchTokenURL, cfg.TwitchEventSubURL, cfg.MentionHandle, cooldownSec)
	if oauthMgr != nil {
		oauthMgr.RegisterRefresher(trelloProv.Kind(), trelloProv.Refresh)
		oauthMgr.RegisterRefresher(twitchProv.Kind(), twitchProv.RefreshOAuth)
	}
	reg := providers.NewRegistry()
	reg.Register(linear.New(tc, cfg.LinearAPIURL, cfg.LinearMCPURL, cfg.MentionHandle, pollSec))
	reg.Register(jira.New(tc, cfg.AtlassianMCPURL, cfg.MentionHandle, pollSec))
	reg.Register(confluence.New(tc, cfg.AtlassianMCPURL, cfg.MentionHandle, pollSec))
	reg.Register(slack.New(tc, cfg.SlackAPIURL, cfg.SlackMCPURL, cfg.MentionHandle, cfg.SlackWebhookSkew))
	reg.Register(discord.New(tc, cfg.DiscordAPIURL, cfg.DiscordGatewayURL, cfg.MentionHandle))
	reg.Register(telegram.New(tc, cfg.TelegramAPIURL, cfg.MentionHandle, pollSec))
	reg.Register(trelloProv)
	reg.Register(twitchProv)
	return reg
}

func requiredEnv(name string) (string, error) {
	val := strings.TrimSpace(os.Getenv(name))
	if val == "" {
		return "", fmt.Errorf("%s environment variable must be set", name)
	}
	return val, nil
}

func initTelemetry(ctx context.Context) (func(context.Context) error, error) {
	endpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"))
	if endpoint == "" {
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
		return func(context.Context) error { return nil }, nil
	}
	res, err := resource.New(ctx, resource.WithFromEnv())
	if err != nil {
		return nil, err
	}
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter), sdktrace.WithResource(res))
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	return tp.Shutdown, nil
}
