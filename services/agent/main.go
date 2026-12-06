// Command agent is the step service on Temporal task queue "agent". It runs
// one pinned agent definition from the agent registry against the LLM
// gateway and executes tool calls through the MCP gateway.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	temporalotel "go.temporal.io/sdk/contrib/opentelemetry"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/worker"
)

const taskQueue = "agent"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "/config/config.yaml", "agent service configuration file")
	flag.Parse()
	config, err := loadAgentConfig(*configPath)
	if err != nil {
		return fmt.Errorf("loading agent configuration: %w", err)
	}
	settings, err := config.settings()
	if err != nil {
		return fmt.Errorf("loading agent settings: %w", err)
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	// Load the token encoder now, so the first model call does not wait for it.
	tokenEncoder()
	shutdownTelemetry, err := initTelemetry(context.Background(), "agent")
	if err != nil {
		return fmt.Errorf("initializing telemetry: %w", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), settings.TelemetryShutdownTimeout)
		defer cancel()
		if shutdownErr := shutdownTelemetry(ctx); shutdownErr != nil {
			logger.Warn("telemetry shutdown failed", "error", shutdownErr)
		}
	}()
	var blobURL, registryURL, policyRegistryURL, skillRegistryURL, llmURL, evaluationURL, toolGatewayURL, mcpGatewayURL, chatAddr string
	if loadErr := loadRequiredEnv([]envBinding{
		{&blobURL, "BLOB_URL"},
		{&registryURL, "AGENT_REGISTRY_URL"},
		{&policyRegistryURL, "POLICY_REGISTRY_URL"},
		{&skillRegistryURL, "SKILL_REGISTRY_URL"},
		{&llmURL, "LLM_URL"},
		{&evaluationURL, "EVALUATION_URL"},
		{&toolGatewayURL, "TOOL_GATEWAY_URL"},
		{&mcpGatewayURL, "MCP_GATEWAY_URL"},
		{&chatAddr, "CHAT_ADDR"},
	}); loadErr != nil {
		return loadErr
	}
	tracedHTTP := &http.Client{Transport: otelhttp.NewTransport(http.DefaultTransport)}
	svc := &Service{
		Settings:          settings,
		Store:             HTTPStore{BaseURL: blobURL, Client: tracedHTTP, MaxListBytes: settings.MaxBlobListBytes},
		RegistryURL:       registryURL,
		PolicyRegistryURL: policyRegistryURL,
		SkillRegistryURL:  skillRegistryURL,
		LLMURL:            llmURL,
		EvaluationURL:     evaluationURL,
		ToolGatewayURL:    toolGatewayURL,
		MCPGatewayURL:     mcpGatewayURL,
		HTTP:              tracedHTTP,
		Logger:            logger,
	}
	serviceCtx, serviceCancel := context.WithCancel(context.Background())
	defer serviceCancel()
	replayCtx, replayCancel := context.WithTimeout(serviceCtx, settings.ExtractionReplayTimeout)
	if reconcileErr := svc.reconcileExtractionIntents(replayCtx, 100); reconcileErr != nil {
		logger.Warn("judge extraction reconciliation incomplete", "error", reconcileErr)
	}
	if reconcileErr := svc.reconcileCompletedRunObligations(replayCtx, 100); reconcileErr != nil {
		logger.Warn("completed judge extraction reconciliation incomplete", "error", reconcileErr)
	}
	if replayErr := svc.replayExtractionIntents(replayCtx); replayErr != nil {
		logger.Warn("judge extraction replay incomplete", "error", replayErr)
	}
	replayCancel()
	go svc.replayExtractionLoop(serviceCtx)
	// The chat API serves interactive sessions next to the worker and stops with it.
	chatServer := &http.Server{Addr: chatAddr, Handler: otelhttp.NewHandler(svc.routes(), "agent.http"), ReadHeaderTimeout: settings.HTTPReadHeaderTimeout, IdleTimeout: settings.HTTPIdleTimeout}
	stop := make(chan interface{}, 2)
	chatFailed := make(chan error, 1)
	go func() {
		logger.Info("agent chat listening", "address", chatServer.Addr)
		if serveErr := chatServer.ListenAndServe(); !errors.Is(serveErr, http.ErrServerClosed) {
			chatFailed <- serveErr
			stop <- nil
		}
	}()
	defer func() {
		drain, cancel := context.WithTimeout(context.Background(), settings.HTTPShutdownTimeout)
		defer cancel()
		if shutdownErr := chatServer.Shutdown(drain); shutdownErr != nil {
			logger.Warn("chat server shutdown failed", "error", shutdownErr)
		}
	}()
	c, err := dial(settings.TemporalDialTimeout, settings.TemporalDialRetryInterval)
	if err != nil {
		return fmt.Errorf("connecting to temporal: %w", err)
	}
	defer c.Close()
	w := worker.New(c, taskQueue, worker.Options{})
	w.RegisterActivityWithOptions(svc.Process, activity.RegisterOptions{Name: "Process"})
	w.RegisterActivityWithOptions(svc.TeamTurn, activity.RegisterOptions{Name: "TeamTurn"})
	logger.Info("agent worker started", "task_queue", taskQueue)
	go func() { stop <- <-worker.InterruptCh() }()
	if err := w.Run(stop); err != nil {
		return err
	}
	select {
	case err := <-chatFailed:
		return fmt.Errorf("chat server: %w", err)
	default:
		return nil
	}
}

// dial connects to Temporal, retrying until timeout while it starts.
func dial(timeout, retryInterval time.Duration) (client.Client, error) {
	hostPort, err := requiredEnv("TEMPORAL_ADDRESS")
	if err != nil {
		return nil, err
	}
	namespace, err := requiredEnv("TEMPORAL_NAMESPACE")
	if err != nil {
		return nil, err
	}
	tracing, err := temporalotel.NewTracingInterceptor(temporalotel.TracerOptions{})
	if err != nil {
		return nil, fmt.Errorf("creating tracing interceptor: %w", err)
	}
	opts := client.Options{
		HostPort:     hostPort,
		Namespace:    namespace,
		Interceptors: []interceptor.ClientInterceptor{tracing},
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

type envBinding struct {
	target *string
	key    string
}

func loadRequiredEnv(bindings []envBinding) error {
	for _, b := range bindings {
		v, err := requiredEnv(b.key)
		if err != nil {
			return err
		}
		*b.target = v
	}
	return nil
}

func requiredEnv(key string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("%s is required", key)
}
