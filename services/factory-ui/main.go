// Command factory-ui serves the single web UI of the software factory and
// reverse-proxies the backend APIs it calls:
//
//	/api/orchestrator/*  ORCHESTRATOR_URL     /api/*
//	/api/agents/*        AGENT_REGISTRY_URL   /*  (the UI calls /api/agents/agents/...)
//	/api/policies/*      POLICY_REGISTRY_URL  /*  (the UI calls /api/policies/policies/...)
//	/api/skills/*        SKILL_REGISTRY_URL   /*  (the UI calls /api/skills/skills/...)
//	/api/blobs/*         BLOBSTORE_URL        /*  (reads; writes only tasks/<collection>/<file>,
//	                                              templates/tasks/, and interactive session files;
//	                                              deletes only task files and session files)
//	/api/agent/chat      ORCHESTRATOR_URL     /api/sessions/chat (POST only: one message of an interactive session)
//	/api/cluster/*       the Kubernetes API, read-only, see clusterProxy
//	/api/llm/*           LLM_GATEWAY_URL      /*  (model list, provider discovery, and enabled model selection only)
//	/api/tool-gateway/*  TOOL_GATEWAY_URL     /*
//	/api/mcp-gateway/*   MCP_GATEWAY_URL      /*
//	/git/*               GIT_HOST_URL         /*  (clone, fetch, and push)
//
// Everything else is served from the embedded web directory.
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"
)

//go:embed web
var webFiles embed.FS

// backends names the proxy targets.
type backends struct {
	cluster                                                             *clusterProxy
	observability                                                       *observabilityClient
	orchestrator, agents, policies, blobs, llm, mcp, tools, evaluations string
	sqldb                                                               string
	skills                                                              string
	connectors                                                          string // the connector service: repositories and dev pods
	integrations                                                        string // external SaaS connectors and webhook/stream ingestion
	gitHost                                                             string // the demo Git server
	functionRunner                                                      string // Go WASI function builder and executor
	chatTimeout                                                         time.Duration
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "listen address")
	searchPath := flag.String("search-config", "/config/search.yaml", "OpenObserve search settings YAML")
	flag.Parse()
	config, err := loadSearchConfig(*searchPath)
	if err != nil {
		return err
	}
	var (
		orchestratorURL, agentsURL, policiesURL, skillsURL, blobsURL  string
		llmURL, mcpURL, toolsURL, evaluationsURL, sqldbURL            string
		connectorsURL, integrationsURL, gitHostURL, functionRunnerURL string
		observabilityURL, observabilityConfig                         string
		logCollectorURL, tracingHealthURL, tracingMetricsURL, seedDir string
	)
	if loadErr := loadRequiredEnv([]envBinding{
		{&orchestratorURL, "ORCHESTRATOR_URL"},
		{&agentsURL, "AGENT_REGISTRY_URL"},
		{&policiesURL, "POLICY_REGISTRY_URL"},
		{&skillsURL, "SKILL_REGISTRY_URL"},
		{&blobsURL, "BLOBSTORE_URL"},
		{&llmURL, "LLM_GATEWAY_URL"},
		{&mcpURL, "MCP_GATEWAY_URL"},
		{&toolsURL, "TOOL_GATEWAY_URL"},
		{&evaluationsURL, "EVALUATION_URL"},
		{&sqldbURL, "SQLDB_URL"},
		{&connectorsURL, "CONNECTORS_URL"},
		{&integrationsURL, "INTEGRATIONS_URL"},
		{&gitHostURL, "GIT_HOST_URL"},
		{&functionRunnerURL, "FUNCTION_RUNNER_URL"},
		{&observabilityURL, "OBSERVABILITY_URL"},
		{&observabilityConfig, "OBSERVABILITY_CONFIG"},
		{&logCollectorURL, "LOG_COLLECTOR_URL"},
		{&tracingHealthURL, "TRACING_HEALTH_URL"},
		{&tracingMetricsURL, "TRACING_METRICS_URL"},
		{&seedDir, "FACTORY_SEED_DIR"},
	}); loadErr != nil {
		return loadErr
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	handler, err := newHandler(&backends{
		chatTimeout:    config.chatTimeout,
		orchestrator:   orchestratorURL,
		agents:         agentsURL,
		policies:       policiesURL,
		skills:         skillsURL,
		blobs:          blobsURL,
		llm:            llmURL,
		mcp:            mcpURL,
		tools:          toolsURL,
		evaluations:    evaluationsURL,
		sqldb:          sqldbURL,
		connectors:     connectorsURL,
		integrations:   integrationsURL,
		gitHost:        gitHostURL,
		functionRunner: functionRunnerURL,
		cluster: &clusterProxy{
			apiBase:             inClusterAPI(),
			dir:                 serviceAccountDir,
			logger:              logger,
			timeout:             config.clusterTimeout,
			tlsHandshakeTimeout: config.clusterTLSHandshakeTimeout,
			maxIdleConnsPerHost: config.clusterMaxIdleConnsPerHost,
			maxErrorBytes:       config.clusterMaxErrorBytes,
		},
		observability: loadObservability(&config, validateObservabilityURL(observabilityURL),
			observabilityConfig,
			validateObservabilityURL(logCollectorURL),
			validateObservabilityURL(tracingHealthURL),
			validateObservabilityURL(tracingMetricsURL)),
	}, logger)
	if err != nil {
		return err
	}
	pods, err := netip.ParsePrefix(os.Getenv("FACTORY_POD_CIDR"))
	if err != nil {
		return fmt.Errorf("invalid FACTORY_POD_CIDR: %w", err)
	}
	if _, keyErr := requiredEnv("FACTORY_REGISTRY_KEY"); keyErr != nil {
		return keyErr
	}
	server := &http.Server{Addr: *addr, Handler: operatorAccess(handler, pods), ReadHeaderTimeout: config.httpReadHeaderTimeout, IdleTimeout: config.httpIdleTimeout}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go seedDefaults(ctx, blobsURL, seedDir, config.seedTimeout, config.seedRetryInterval, logger)
	result := make(chan error, 1)
	go func() {
		logger.Info("factory-ui listening", "address", server.Addr)
		result <- server.ListenAndServe()
	}()
	select {
	case err := <-result:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.Background(), config.httpShutdownTimeout)
		defer cancel()
		return server.Shutdown(drain)
	}
	return nil
}

func newHandler(b *backends, logger *slog.Logger) (http.Handler, error) {
	web, err := fs.Sub(webFiles, "web")
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	routes := []struct {
		prefix, target, replace string
		getOnly                 bool
	}{
		{"/api/orchestrator", b.orchestrator, "/api", false},
		{"/api/agents", b.agents, "", false},
		{"/api/functions", b.agents, "", false},
		{"/api/policies", b.policies, "", false},
		{"/api/blobs", b.blobs, "", true},
	}
	for _, r := range routes {
		p, err := newProxy(r.prefix, r.target, r.replace, logger)
		if err != nil {
			return nil, err
		}
		if r.getOnly {
			p = getOnly(p)
		}
		mux.Handle(r.prefix+"/", p)
	}
	if b.evaluations != "" {
		p, err := newProxy("/api/evaluations", b.evaluations, "/api", logger)
		if err != nil {
			return nil, err
		}
		mux.Handle("/api/evaluations/", p)
	}
	if b.sqldb != "" {
		p, err := newProxy("/api/sqldb", b.sqldb, "/api", logger)
		if err != nil {
			return nil, err
		}
		mux.Handle("/api/sqldb/", getOnly(p))
	}
	if b.skills != "" {
		p, err := newProxy("/api/skills", b.skills, "", logger)
		if err != nil {
			return nil, err
		}
		mux.Handle("/api/skills/", p)
	}
	if b.connectors != "" {
		p, err := newProxy("/api/connectors", b.connectors, "/api", logger)
		if err != nil {
			return nil, err
		}
		mux.Handle("/api/connectors/", p)
	}
	if b.integrations != "" {
		p, err := newProxy("/api/integrations", b.integrations, "/api", logger)
		if err != nil {
			return nil, err
		}
		mux.Handle("/api/integrations/", p)
	}
	if b.functionRunner != "" {
		p, err := newProxy("/api/function-runner", b.functionRunner, "/api", logger)
		if err != nil {
			return nil, err
		}
		mux.Handle("/api/function-runner/", p)
	}
	if b.gitHost != "" {
		p, err := newProxy("/git", b.gitHost, "", logger)
		if err != nil {
			return nil, err
		}
		mux.Handle("/git/", p)
	}
	if b.mcp != "" {
		p, err := newProxy("/api/mcp-gateway", b.mcp, "", logger)
		if err != nil {
			return nil, err
		}
		mux.Handle("/api/mcp-gateway/", p)
	}
	if b.tools != "" {
		p, err := newProxy("/api/tool-gateway", b.tools, "", logger)
		if err != nil {
			return nil, err
		}
		mux.Handle("/api/tool-gateway/", p)
	}
	if b.cluster != nil {
		mux.Handle("/api/cluster/", b.cluster)
	}
	if b.observability != nil {
		mux.Handle("/api/observability/", observabilityHandler(b.observability))
	}
	// The LLM gateway exposes only its model list, provider discovery/selection, and
	// explicit operator test-chat endpoints to the UI; /v1/chat/completions remains closed.
	if b.llm != "" {
		p, err := newProxy("/api/llm", b.llm, "", logger)
		if err != nil {
			return nil, err
		}
		mux.Handle("GET /api/llm/v1/models", p)
		mux.Handle("GET /api/llm/api/providers", p)
		mux.Handle("GET /api/llm/api/providers/{name}/models", p)
		mux.Handle("PUT /api/llm/api/providers/{name}/models", p)
		mux.Handle("POST /api/llm/api/providers/{name}/chat", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), b.chatTimeout)
			defer cancel()
			p.ServeHTTP(w, r.WithContext(ctx))
		}))
	}
	// Interactive chat goes through the orchestrator, which verifies the waiting session and
	// supplies the pinned agent settings. A turn may make several model and tool calls.
	if b.orchestrator != "" {
		p, err := newProxy("/api/agent", b.orchestrator, "/api/sessions", logger)
		if err != nil {
			return nil, err
		}
		mux.Handle("POST /api/agent/chat", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), b.chatTimeout)
			defer cancel()
			p.ServeHTTP(w, r.WithContext(ctx))
		}))
	}
	// The embedded files carry no modification time, so browsers would cache
	// them heuristically; ask them to revalidate on every load instead.
	static := http.FileServerFS(web)
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		// A vendored library is large and never changes under its version, so a request that
		// names the version may be cached.
		if strings.HasPrefix(r.URL.Path, "/vendor/") && r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		static.ServeHTTP(w, r)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		mux.ServeHTTP(w, r)
	}), nil
}

// newProxy forwards requests under prefix to target, replacing prefix with
// replace in the path.
func newProxy(prefix, target, replace string, logger *slog.Logger) (http.Handler, error) {
	u, err := url.Parse(target)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("invalid backend URL %q", target)
	}
	base := strings.TrimRight(u.EscapedPath(), "/")
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			escaped := base + replace + strings.TrimPrefix(pr.In.URL.EscapedPath(), prefix)
			path, err := url.PathUnescape(escaped)
			if err != nil {
				path = escaped
			}
			pr.Out.URL.Scheme, pr.Out.URL.Host = u.Scheme, u.Host
			pr.Out.URL.Path, pr.Out.URL.RawPath = path, escaped
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			pr.Out.Host = ""
			pr.SetXForwarded()
			pr.Out.Header.Del("X-Factory-Gateway-Key")
			pr.Out.Header.Del("X-Factory-Caller")
			pr.Out.Header.Del("X-Factory-Registry-Key")
			if prefix == "/api/agents" || prefix == "/api/functions" || prefix == "/api/policies" || prefix == "/api/skills" || prefix == "/api/blobs" {
				pr.Out.Header.Set("X-Factory-Registry-Key", os.Getenv("FACTORY_REGISTRY_KEY"))
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if strings.HasPrefix(prefix, "/api/") {
				resp.Header.Del("Cache-Control")
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			logger.Error("proxy request failed", "path", r.URL.Path, "error", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "backend unavailable: " + prefix})
		},
	}, nil
}

// writablePrefixes are the only blobstore paths the UI may write: predefined
// task inputs and task templates.
var writablePrefixes = []string{"/api/blobs/blobs/tasks/", "/api/blobs/blobs/templates/tasks/"}

// sessionFile matches the files of an interactive session, the only objects under
// user-sessions/ the UI may write or delete: user-sessions/<trace>/<step...>/files/<name>.
// Chat logs and completion records stay read-only.
var sessionFile = regexp.MustCompile(`^/api/blobs/blobs/user-sessions(/[A-Za-z0-9_-][A-Za-z0-9._-]*){2,}/files/[A-Za-z0-9][A-Za-z0-9._-]{0,99}\.(md|txt|json)$`)

// getOnly keeps the blobstore read-only from the UI, except for PUTs of
// objects under writablePrefixes, PUTs and DELETEs of session files, and
// read-only batch lookups at POST /api/blobs/blobs/batch.
func getOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/blobs/blobs/batch" {
			next.ServeHTTP(w, r)
			return
		}
		upload := false
		for _, p := range writablePrefixes {
			if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, p) && len(r.URL.Path) > len(p) {
				upload = true
			}
		}
		// A task always belongs to a collection: tasks/<collection>/<file>.
		if upload && strings.HasPrefix(r.URL.Path, writablePrefixes[0]) {
			rest := strings.TrimPrefix(r.URL.Path, writablePrefixes[0])
			if i := strings.IndexByte(rest, '/'); i <= 0 || i == len(rest)-1 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a task must be stored in a collection: tasks/<collection>/<file>"})
				return
			}
		}
		// Task files may also be deleted; everything else stays read-only.
		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, writablePrefixes[0]) {
			rest := strings.TrimPrefix(r.URL.Path, writablePrefixes[0])
			if i := strings.IndexByte(rest, '/'); i > 0 && i < len(rest)-1 {
				upload = true
			}
		}
		if (r.Method == http.MethodPut || r.Method == http.MethodDelete) && sessionFile.MatchString(r.URL.Path) {
			upload = true
		}
		if r.Method != http.MethodGet && !upload {
			w.Header().Set("Allow", http.MethodGet)
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("writing JSON response", "error", err)
	}
}

// closeAfter closes c and adds a failed Close to the error the caller returns.
func closeAfter(err error, c io.Closer) error {
	if closeErr := c.Close(); closeErr != nil {
		return errors.Join(err, closeErr)
	}
	return err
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
