// The connector service keeps the Git repositories agents may work on, runs the dev pods that
// hold a clone of one, checks every agent tool call against the rules that apply to it, and
// publishes the work as a pushed branch and a pull request.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// config holds the settings read from the environment.
type config struct {
	podNamespace                  string // namespace of the dev pods
	factoryNamespace              string // namespace of the factory services
	image                         string // image of both containers of a dev pod
	pullPolicy                    string // image pull policy of a dev pod
	defaultTimeoutMode            string // dev pod default timeout mode
	githubMentionHandle           string // mention handle matched for GitHub intake events
	devPodLimits                  devPodLimitsConfig
	sweep                         time.Duration // how often expired pods are looked for
	idleOverride                  time.Duration // when > 0, overrides every pod's timeout duration in tests
	holdTTL                       time.Duration // when > 0, a hold ends this long after its last renewal
	startTimeout                  time.Duration // how long a new pod may take to answer
	poll                          time.Duration // pause between two looks at a starting pod
	githubPollInterval            time.Duration
	githubAPITimeout              time.Duration
	githubTokenRefreshSkew        time.Duration
	githubSyncLookback            time.Duration
	githubIntentTTL               time.Duration
	skillTimeout                  int // default limit for a skill script
	skillOutputLines              int // retained lines per skill script stream
	skillOutputBytes              int // retained bytes per skill script stream
	skillArgsChars                int // maximum characters in all skill call arguments
	viewerMaxRows                 int
	viewerMaxBytes                int
	workPort                      int
	helperPort                    int
	defaultTimeoutSeconds         int
	githubMaxActiveIntents        int
	githubMaxUploadPackProbeBytes int
	githubMaxMCPBodyBytes         int
}

type service struct {
	kube              cluster
	js                jetstream.JetStream
	githubApp         *githubApp
	http              *http.Client // calls to factory services and GitHub
	podHTTP           *http.Client // calls into dev pods; the time limit comes from the context
	log               *slog.Logger
	podURL            func(ip string, port int) string
	resolve           func(host string) ([]string, error)
	now               func() time.Time
	intakeStatus      map[string]bindingStatus       // guarded by intakeMu
	viewers           map[string]*viewerSession      // guarded by viewerMu
	pods              map[string]*devPod             // guarded by mu
	conns             map[string]podConn             // guarded by mu
	commands          map[string]cachedCommands      // guarded by mu
	githubIntents     map[string]githubInstallIntent // guarded by githubMu
	registry          string
	skillRegistry     string
	githubAPI         string
	githubWebURL      string
	githubGitBase     string
	githubMCPURL      string
	gitHostURL        string
	eventStream       string
	githubEventStream string
	orchestratorURL   string
	blobs             blobClient
	cfg               config

	githubMu  sync.Mutex
	intakeMu  sync.Mutex
	bindingMu sync.Mutex
	viewerMu  sync.Mutex
	mu        sync.Mutex // guards loaded, pods, conns and commands; held while a pod record is saved
	createMu  sync.Mutex // one creation decides at a time whether a named pod exists
	loaded    bool       // guarded by mu
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "/config/config.yaml", "configuration file")
	flag.Parse()
	rawConfig, err := loadConnectorConfig(*configPath)
	if err != nil {
		return err
	}
	runtimeConfig, err := rawConfig.resolve()
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	shutdown, err := initTelemetry(context.Background())
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if shutdownErr := shutdown(ctx); shutdownErr != nil {
			log.Warn("telemetry shutdown failed", "error", shutdownErr)
		}
	}()
	cfg := configFromEnv(&runtimeConfig)
	var (
		kubeAPIURL, kubeTokenFile, blobstoreURL, registryURL, skillRegistryURL string
		githubAPI, githubWebURL, githubMCPURL, gitHostURL, orchestratorURL     string
		eventStream, githubEventStream, natsURL, seedFile, listenAddr          string
	)
	if loadErr := loadRequiredEnv([]envBinding{
		{&cfg.podNamespace, "DEVPOD_NAMESPACE"},
		{&cfg.factoryNamespace, "FACTORY_NAMESPACE"},
		{&cfg.image, "DEVPOD_IMAGE"},
		{&cfg.pullPolicy, "DEVPOD_IMAGE_PULL_POLICY"},
		{&kubeAPIURL, "KUBERNETES_API_URL"},
		{&kubeTokenFile, "KUBERNETES_TOKEN_FILE"},
		{&blobstoreURL, "BLOBSTORE_URL"},
		{&registryURL, "AGENT_REGISTRY_URL"},
		{&skillRegistryURL, "SKILL_REGISTRY_URL"},
		{&githubAPI, "GITHUB_API_URL"},
		{&githubWebURL, "GITHUB_WEB_URL"},
		{&githubMCPURL, "GITHUB_MCP_URL"},
		{&gitHostURL, "GIT_HOST_URL"},
		{&orchestratorURL, "ORCHESTRATOR_URL"},
		{&eventStream, "NATS_STREAM"},
		{&githubEventStream, "GITHUB_NATS_STREAM"},
		{&natsURL, "NATS_URL"},
		{&seedFile, "CONNECTOR_SEED_FILE"},
		{&listenAddr, "CONNECTORS_ADDR"},
	}); loadErr != nil {
		return loadErr
	}
	kube, err := newKubeClient(kubeAPIURL, cfg.podNamespace, kubeTokenFile)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 30 * time.Second, Transport: otelhttp.NewTransport(http.DefaultTransport)}
	s := newService(&cfg, log, client, kube)
	s.blobs = blobClient{base: strings.TrimRight(blobstoreURL, "/"), http: client}
	s.registry = strings.TrimRight(registryURL, "/")
	s.skillRegistry = strings.TrimRight(skillRegistryURL, "/")
	s.githubAPI = strings.TrimRight(githubAPI, "/")
	s.githubWebURL = strings.TrimRight(githubWebURL, "/")
	s.githubGitBase = strings.TrimRight(os.Getenv("GITHUB_GIT_BASE_URL"), "/")
	s.githubMCPURL = githubMCPURL
	s.gitHostURL = strings.TrimRight(gitHostURL, "/")
	s.orchestratorURL = strings.TrimRight(orchestratorURL, "/")
	s.eventStream = eventStream
	s.githubEventStream = githubEventStream
	app, err := loadGitHubAppFromEnv(s.githubAPI, client, s.now, cfg.githubTokenRefreshSkew)
	if err != nil {
		return fmt.Errorf("loading GitHub App configuration: %w", err)
	}
	s.githubApp = app
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	natsOpts, err := connectorNATSOptions()
	if err != nil {
		return err
	}
	nc, err := nats.Connect(natsURL, natsOpts...)
	if err != nil {
		return fmt.Errorf("connecting to JetStream: %w", err)
	}
	defer nc.Close()
	s.js, err = jetstream.New(nc)
	if err != nil {
		return err
	}
	err = waitForEventStream(ctx, s.js, s.eventStream, log)
	if err != nil {
		return err
	}
	if streamErr := ensureGitHubEventStream(ctx, s.js, s.githubEventStream, log); streamErr != nil {
		return streamErr
	}
	seedRepositories, err := readRepositorySeeds(seedFile, runtimeConfig.DevPodDefaultTimeoutSeconds, runtimeConfig.DevPodDefaultTimeoutMode)
	if err != nil {
		return fmt.Errorf("reading repository seeds: %w", err)
	}

	go s.loadUntilDone(ctx)
	go s.sweepLoop(ctx)
	go s.runIntake(ctx)
	go s.runGitHubPoller(ctx)
	go s.runViewerCleanup(ctx)
	if len(seedRepositories) > 0 {
		go s.seedUntilDone(ctx, seedRepositories)
	}

	server := &http.Server{Addr: listenAddr, Handler: otelhttp.NewHandler(s.routes(), "connectors"), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
	done := make(chan error, 1)
	go func() { log.Info("connectors listening", "address", server.Addr); done <- server.ListenAndServe() }()
	select {
	case err = <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(drain)
	}
	return nil
}

func waitForEventStream(ctx context.Context, js jetstream.JetStream, name string, log *slog.Logger) error {
	for {
		stream, err := js.Stream(ctx, name)
		if err == nil {
			info, infoErr := stream.Info(ctx)
			if infoErr == nil {
				if !validConnectorEventStream(&info.Config) {
					return fmt.Errorf("workflow event stream %q does not match the required publisher-owned configuration", name)
				}
				return nil
			}
			err = infoErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if log != nil {
			log.Warn("waiting for publisher-owned workflow event stream", "stream", name, "error", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func validConnectorEventStream(cfg *jetstream.StreamConfig) bool {
	return cfg.Storage == jetstream.FileStorage && cfg.Retention == jetstream.LimitsPolicy && cfg.Discard == jetstream.DiscardNew && cfg.Replicas == 1 && cfg.MaxConsumers == -1 && cfg.MaxMsgs == -1 && cfg.MaxBytes == -1 && cfg.MaxMsgSize == -1 && slices.Equal(cfg.Subjects, []string{"factory.workflow.started", "factory.workflow.finished"})
}

func newService(cfg *config, log *slog.Logger, client *http.Client, kube cluster) *service {
	return &service{
		cfg: *cfg, kube: kube, http: client, log: log,
		podHTTP:           &http.Client{},
		podURL:            func(ip string, port int) string { return "http://" + net.JoinHostPort(ip, strconv.Itoa(port)) },
		resolve:           net.LookupHost,
		now:               time.Now,
		pods:              map[string]*devPod{},
		conns:             map[string]podConn{},
		commands:          map[string]cachedCommands{},
		intakeStatus:      map[string]bindingStatus{},
		viewers:           map[string]*viewerSession{},
		githubIntents:     map[string]githubInstallIntent{},
		githubWebURL:      "https://github.com",
		githubMCPURL:      "http://github-mcp:8082/mcp",
		eventStream:       "FACTORY_WORKFLOW_EVENTS",
		githubEventStream: "GITHUB_EVENTS",
	}
}

func configFromEnv(runtime *connectorRuntimeConfig) config {
	return config{
		sweep:                         seconds("DEVPOD_SWEEP_SECONDS", 60),
		idleOverride:                  seconds("DEVPOD_IDLE_SECONDS", 0),
		holdTTL:                       seconds("DEVPOD_HOLD_SECONDS", 0),
		startTimeout:                  seconds("DEVPOD_START_SECONDS", 180),
		poll:                          time.Second,
		skillTimeout:                  positiveInt("SKILL_SCRIPT_TIMEOUT_SECONDS", 180),
		skillOutputLines:              positiveInt("SKILL_OUTPUT_MAX_LINES", 1000),
		skillOutputBytes:              positiveInt("SKILL_OUTPUT_MAX_BYTES", 10240),
		skillArgsChars:                positiveInt("SKILL_ARGS_MAX_CHARS", 1000),
		viewerMaxRows:                 runtime.ViewerMaxRows,
		viewerMaxBytes:                runtime.ViewerMaxBytes,
		workPort:                      runtime.WorkPort,
		helperPort:                    runtime.HelperPort,
		defaultTimeoutSeconds:         runtime.DevPodDefaultTimeoutSeconds,
		defaultTimeoutMode:            runtime.DevPodDefaultTimeoutMode,
		devPodLimits:                  runtime.DevPodLimits,
		githubPollInterval:            time.Duration(runtime.GitHubPollIntervalSeconds) * time.Second,
		githubAPITimeout:              time.Duration(runtime.GitHubAPITimeoutSeconds) * time.Second,
		githubTokenRefreshSkew:        time.Duration(runtime.GitHubTokenRefreshSkewSeconds) * time.Second,
		githubSyncLookback:            time.Duration(runtime.GitHubSyncLookbackSeconds) * time.Second,
		githubIntentTTL:               time.Duration(runtime.GitHubIntentTTLSeconds) * time.Second,
		githubMentionHandle:           runtime.GitHubMentionHandle,
		githubMaxActiveIntents:        runtime.GitHubMaxActiveIntents,
		githubMaxUploadPackProbeBytes: runtime.GitHubMaxUploadPackProbeBytes,
		githubMaxMCPBodyBytes:         runtime.GitHubMaxMCPBodyBytes,
	}
}

func positiveInt(k string, d int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil && v > 0 {
		return v
	}
	return d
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

// seconds reads a number of seconds, which may have a fraction, from the environment.
func seconds(k string, d float64) time.Duration {
	if v, err := strconv.ParseFloat(os.Getenv(k), 64); err == nil && v >= 0 {
		d = v
	}
	return time.Duration(d * float64(time.Second))
}

func (s *service) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	mux.HandleFunc("GET /api/git/repositories", s.listRepositories)
	mux.HandleFunc("GET /api/git/repositories/{name}", s.getRepository)
	mux.HandleFunc("PUT /api/git/repositories/{name}", s.putRepository)
	mux.HandleFunc("DELETE /api/git/repositories/{name}", s.deleteRepository)
	mux.HandleFunc("GET /api/git/repositories/{name}/sync", s.getGitHubRepoSync)
	mux.HandleFunc("POST /api/git/repositories/{name}/sync", s.syncGitHubRepoNow)
	mux.HandleFunc("GET /api/git/github/status", s.githubStatus)
	mux.HandleFunc("POST /api/github/webhook", s.handleGitHubWebhook)
	mux.HandleFunc("POST /api/git/github/public", s.importPublicGitHubRepo)
	mux.HandleFunc("POST /api/git/github/app/start", s.githubAppStart)
	mux.HandleFunc("GET /api/git/github/app/callback", s.githubAppCallback)
	mux.HandleFunc("GET /api/git/github/installations/{id}/repositories", s.listGitHubInstallationRepos)
	mux.HandleFunc("POST /api/git/github/app/select", s.selectGitHubAppRepo)
	mux.HandleFunc("POST /api/github/mcp/{repo}", s.proxyGitHubMCP)
	mux.HandleFunc("DELETE /api/github/mcp/{repo}", s.proxyGitHubMCP)
	mux.HandleFunc("GET /api/github/mcp/{repo}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusMethodNotAllowed) })
	mux.HandleFunc("GET /api/devpods", s.listPods)
	mux.HandleFunc("GET /api/devpods/config", s.getDevPodConfig)
	mux.HandleFunc("POST /api/devpods", s.createPod)
	mux.HandleFunc("GET /api/devpods/{id}", s.getPod)
	mux.HandleFunc("DELETE /api/devpods/{id}", s.deletePod)
	mux.HandleFunc("POST /api/devpods/{id}/hold", s.holdPod)
	mux.HandleFunc("POST /api/devpods/{id}/release", s.releasePod)
	mux.HandleFunc("POST /api/devpods/{id}/exec", s.execPod)
	mux.HandleFunc("GET /api/devpods/{id}/files", s.viewFiles)
	mux.HandleFunc("GET /api/devpods/{id}/file", s.viewFile)
	mux.HandleFunc("GET /api/devpods/{id}/log", s.viewLog)
	mux.HandleFunc("GET /api/devpods/{id}/diff", s.viewDiff)
	mux.HandleFunc("POST /api/devpods/{id}/tool", s.tool)
	mux.HandleFunc("POST /api/skills/tool", s.skillTool)
	mux.HandleFunc("GET /api/devpods/{id}/publish-requests", s.listPublishRequests)
	mux.HandleFunc("POST /api/devpods/{id}/publish-requests/{n}/decision", s.decidePublishRequest)
	mux.HandleFunc("GET /api/intake/bindings", s.listIntakeBindings)
	mux.HandleFunc("POST /api/intake/bindings", s.postIntakeBinding)
	mux.HandleFunc("GET /api/intake/bindings/{id}", s.getIntakeBinding)
	mux.HandleFunc("PUT /api/intake/bindings/{id}", s.putIntakeBinding)
	mux.HandleFunc("DELETE /api/intake/bindings/{id}", s.deleteIntakeBinding)
	mux.HandleFunc("GET /api/intake/bindings/{id}/status", s.intakeBindingStatus)
	mux.HandleFunc("POST /api/events/sessions", s.createEventSession)
	mux.HandleFunc("GET /api/events/sessions/{id}", s.fetchEventSession)
	mux.HandleFunc("DELETE /api/events/sessions/{id}", s.deleteEventSession)
	return s.whenLoaded(mux)
}

func connectorNATSOptions() ([]nats.Option, error) {
	opts := []nats.Option{nats.RetryOnFailedConnect(true), nats.MaxReconnects(-1), nats.ReconnectWait(time.Second)}
	user, password := os.Getenv("NATS_USER"), os.Getenv("NATS_PASSWORD")
	if (user == "") != (password == "") {
		return nil, errors.New("NATS_USER and NATS_PASSWORD must be configured together")
	}
	if user == "" {
		return opts, nil
	}
	return append(opts, nats.UserInfo(user, password)), nil
}

// whenLoaded refuses the API until the pod records were read from the blob store, so that a
// request never acts on a state that misses a pod.
func (s *service) whenLoaded(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		loaded := s.loaded
		s.mu.Unlock()
		if !loaded && r.URL.Path != "/healthz" {
			s.fail(w, 503, errors.New("the connector service is still reading its dev pods from the blob store; try again"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *service) loadUntilDone(ctx context.Context) {
	for {
		err := s.load(ctx)
		if err == nil {
			return
		}
		s.log.Warn("reading dev pods failed; trying again", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// httpError is an error that carries the HTTP status to answer with.
type httpError struct {
	msg    string
	status int
}

func (e httpError) Error() string { return e.msg }

func statusError(status int, format string, args ...any) error {
	return httpError{status: status, msg: fmt.Sprintf(format, args...)}
}

func (s *service) fail(w http.ResponseWriter, status int, err error) {
	var he httpError
	if errors.As(err, &he) {
		status = he.status
	}
	s.log.Warn("connectors request failed", "status", status, "error", err)
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Warn("writing JSON response failed", "status", status, "error", err)
	}
}

func readJSON(w http.ResponseWriter, r *http.Request, out any) error {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		return statusError(400, "the request body cannot be read: %v", err)
	}
	if strings.TrimSpace(string(data)) == "" {
		return nil
	}
	if err = json.Unmarshal(data, out); err != nil {
		return statusError(400, "the request body is not valid JSON: %v", err)
	}
	return nil
}
