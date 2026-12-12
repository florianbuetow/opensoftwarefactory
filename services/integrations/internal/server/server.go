// Package server implements the HTTP API, MCP endpoints, webhooks, and ingestion loops.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

import (
	"opensoftwarefactory/integrations/internal/config"
	"opensoftwarefactory/integrations/internal/domain"
	"opensoftwarefactory/integrations/internal/mcp"
	"opensoftwarefactory/integrations/internal/oauth"
	"opensoftwarefactory/integrations/internal/providers"
	"opensoftwarefactory/integrations/internal/transport"
)

const (
	instancePrefix = "instances/"
	cursorPrefix   = "cursors/"
	creatorName    = "integrations"
)

func officialAtlassianKind(kind string) bool { return kind == "jira" || kind == "confluence" }

// Server serves provider metadata, instance CRUD, MCP endpoints, webhooks, and ingestion loops.
type Server struct {
	cfg         *config.Config
	registry    *providers.Registry
	blobs       domain.BlobStore
	secrets     domain.SecretStore
	oauth       *oauth.Manager
	publisher   domain.EventPublisher
	tc          *transport.Client
	log         *slog.Logger
	now         func() time.Time
	streams     map[string]activeStream
	pollRunning map[string]bool
	ready       atomic.Bool
	streamMu    sync.Mutex
	pollMu      sync.Mutex
}

type activeStream struct {
	cancel   context.CancelFunc
	revision string
}

type upsertRequest struct {
	Enabled       *bool             `json:"enabled,omitempty"`
	IntakeEnabled *bool             `json:"intake_enabled,omitempty"`
	Secrets       map[string]string `json:"secrets,omitempty"`
	ID            string            `json:"id,omitempty"`
	Kind          string            `json:"kind"`
	Name          string            `json:"name"`
	Revision      string            `json:"revision,omitempty"`
	Config        json.RawMessage   `json:"config"`
}

// SecretName returns the Kubernetes Secret name used to store credentials for one instance ID.
func SecretName(instanceID string) string {
	return "osf-connector-" + instanceID
}

// New constructs a configured HTTP and background ingestion Server.
func New(
	cfg *config.Config,
	registry *providers.Registry,
	blobs domain.BlobStore,
	secrets domain.SecretStore,
	oauthMgr *oauth.Manager,
	publisher domain.EventPublisher,
	tc *transport.Client,
	log *slog.Logger,
) *Server {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Server{
		cfg:         cfg,
		registry:    registry,
		blobs:       blobs,
		secrets:     secrets,
		oauth:       oauthMgr,
		publisher:   publisher,
		tc:          tc,
		log:         log,
		now:         time.Now,
		streams:     map[string]activeStream{},
		pollRunning: map[string]bool{},
	}
}

// SetReady sets the readiness flag reported by /readyz.
func (s *Server) SetReady(ready bool) {
	s.ready.Store(ready)
}

// Handler returns the HTTP router for the integrations service.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.HandleFunc("GET /api/providers", s.listProviders)
	mux.HandleFunc("POST /api/instances/{id}/authorize", s.trelloConsent)
	mux.HandleFunc("GET /api/trello/callback", trelloCallback)
	mux.HandleFunc("POST /api/trello/callback", s.trelloConsent)
	mux.HandleFunc("GET /api/instances", s.listInstances)
	mux.HandleFunc("POST /api/instances", s.createInstance)
	mux.HandleFunc("GET /api/instances/{id}", s.getInstance)
	mux.HandleFunc("PUT /api/instances/{id}", s.putInstance)
	mux.HandleFunc("DELETE /api/instances/{id}", s.deleteInstance)
	mux.HandleFunc("POST /api/instances/{id}/test", s.testInstance)
	mux.HandleFunc("POST /api/instances/{id}/sync", s.syncInstance)
	mux.HandleFunc("GET /api/instances/{id}/tools", s.listTools)
	mux.HandleFunc("POST /api/instances/{id}/tools/call", s.callTool)
	mux.HandleFunc("POST /api/instances/{id}/mcp", s.serveMCP)
	mux.HandleFunc("GET /api/instances/{id}/mcp", s.serveMCP)
	mux.HandleFunc("DELETE /api/instances/{id}/mcp", s.serveMCP)
	mux.HandleFunc("POST /api/instances/{id}/webhook", s.handleWebhook)
	return mux
}

// Run supervises pollers and persistent stream runners until ctx is cancelled.
func (s *Server) Run(ctx context.Context) {
	defer s.stopAllStreams()

	tickPeriod := s.cfg.DefaultPollInterval
	if s.cfg.ReconnectBase > 0 && (tickPeriod <= 0 || s.cfg.ReconnectBase < tickPeriod) {
		tickPeriod = s.cfg.ReconnectBase
	}
	if tickPeriod <= 0 {
		s.log.Error("reconcile tick interval must be positive")
		return
	}
	ticker := time.NewTicker(tickPeriod)
	defer ticker.Stop()

	s.ReconcileOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.ReconcileOnce(ctx)
		}
	}
}

// ReconcileOnce synchronizes persistent streams and runs due pollers once.
func (s *Server) ReconcileOnce(ctx context.Context) {
	instances, err := s.loadAllInstances(ctx)
	if err != nil {
		s.log.Warn("listing connector instances failed", "error", err)
		return
	}
	s.reconcileStreams(ctx, instances)
	for i := range instances {
		inst := &instances[i]
		if !inst.Enabled || !inst.IntakeEnabled {
			continue
		}
		prov, ok := s.registry.Get(inst.Kind)
		if !ok {
			continue
		}
		poller, isPoller := prov.(domain.Poller)
		if !isPoller {
			continue
		}
		pollEvery := s.instancePollInterval(inst)
		if !inst.LastStatus.LastSyncedAt.IsZero() && s.now().Sub(inst.LastStatus.LastSyncedAt) < pollEvery {
			continue
		}
		if !s.tryStartPoll(inst.ID) {
			continue
		}
		go func(target *domain.Instance, p domain.Poller) {
			defer s.finishPoll(target.ID)
			if _, pollErr := s.runPoll(ctx, target, p); pollErr != nil {
				s.log.Warn("connector poll failed", "instance", target.ID, "error", pollErr)
			}
		}(inst, poller)
	}
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) readyz(w http.ResponseWriter, _ *http.Request) {
	if !s.ready.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "starting"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) listProviders(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.registry.Metadata())
}

func (s *Server) listInstances(w http.ResponseWriter, r *http.Request) {
	items, err := s.loadAllInstances(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if kind != "" {
		filtered := make([]domain.Instance, 0, len(items))
		for i := range items {
			if items[i].Kind == kind {
				filtered = append(filtered, items[i])
			}
		}
		items = filtered
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) getInstance(w http.ResponseWriter, r *http.Request) {
	inst, status, err := s.loadInstanceForRequest(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, inst)
}

func (s *Server) createInstance(w http.ResponseWriter, r *http.Request) {
	req, err := s.decodeUpsert(w, r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	id := strings.TrimSpace(req.ID)
	if !domain.InstanceIDPattern.MatchString(id) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "id must match ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$"})
		return
	}
	s.saveInstance(w, r, id, req, true)
}

func (s *Server) putInstance(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !domain.InstanceIDPattern.MatchString(id) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "invalid instance id"})
		return
	}
	req, err := s.decodeUpsert(w, r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	_, _, getErr := s.blobs.GetWithRevision(r.Context(), instanceObject(id))
	if errors.Is(getErr, domain.ErrNotFound) {
		s.saveInstance(w, r, id, req, true)
		return
	}
	if getErr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": getErr.Error()})
		return
	}
	s.saveInstance(w, r, id, req, false)
}

func connectorLabels(kind, id string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/part-of":   "opensoftwarefactory",
		"opensoftwarefactory/kind":    kind,
		"opensoftwarefactory/conn-id": id,
	}
}

func (s *Server) saveInstance(w http.ResponseWriter, r *http.Request, id string, req *upsertRequest, create bool) {
	prov, ok := s.registry.Get(strings.TrimSpace(req.Kind))
	if !ok {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": fmt.Sprintf("unknown provider kind %q", req.Kind)})
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "name is required"})
		return
	}

	var current *domain.Instance
	if !create {
		existing, status, err := s.loadInstanceForRequest(r.Context(), id)
		if err != nil {
			writeJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		if req.Revision == "" || req.Revision != existing.Revision {
			writeJSON(w, http.StatusPreconditionFailed, map[string]string{"error": "instance revision is stale"})
			return
		}
		if existing.Kind != prov.Kind() {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "connector kind cannot be changed after creation"})
			return
		}
		current = &existing
	}

	mergedSecrets := domain.AuthMaterial{}
	if current != nil {
		prevSecrets, secErr := s.secrets.Secret(r.Context(), SecretName(id))
		if secErr != nil && !errors.Is(secErr, domain.ErrNotFound) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": secErr.Error()})
			return
		}
		maps.Copy(mergedSecrets, prevSecrets)
	}
	for k, v := range req.Secrets {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			mergedSecrets[k] = trimmed
		}
	}

	rawCfg := req.Config
	if strings.TrimSpace(string(rawCfg)) == "" {
		rawCfg = json.RawMessage("{}")
	}
	normCfg, valErr := prov.ValidateConfig(rawCfg, mergedSecrets)
	if valErr != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": valErr.Error()})
		return
	}

	enabled := true
	if current != nil {
		enabled = current.Enabled
	}
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	intakeEnabled := true
	if current != nil {
		intakeEnabled = current.IntakeEnabled
	}
	if req.IntakeEnabled != nil {
		intakeEnabled = *req.IntakeEnabled
	}

	if prov.Kind() == "trello" {
		if len(req.Secrets) > 0 || intakeEnabled && req.IntakeEnabled != nil {
			http.Error(w, "Trello uses OAuth and does not provide Intake", http.StatusUnprocessableEntity)
			return
		}
		intakeEnabled = false
	}
	secretLabels := connectorLabels(prov.Kind(), id)
	if applyErr := s.secrets.ApplySecret(r.Context(), SecretName(id), secretLabels, map[string]string(mergedSecrets)); applyErr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": fmt.Sprintf("saving connector credentials: %v", applyErr)})
		return
	}
	s.oauth.SetSecretLabels(id, secretLabels)

	inst := domain.Instance{
		ID:            id,
		Kind:          prov.Kind(),
		Name:          strings.TrimSpace(req.Name),
		Config:        normCfg,
		Enabled:       enabled,
		IntakeEnabled: intakeEnabled,
	}
	if current != nil {
		inst.LastStatus = current.LastStatus
	}
	encoded, err := json.MarshalIndent(inst, "", "  ")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	var revision string
	if create {
		revision, err = s.blobs.PutIfAbsent(r.Context(), instanceObject(id), encoded, creatorName)
		if err != nil {
			if delErr := s.secrets.DeleteSecret(r.Context(), SecretName(id)); delErr != nil {
				s.log.Warn("cleanup secret after failed create", "instance", id, "error", delErr)
			}
		}
	} else {
		revision, err = s.blobs.PutIfMatch(r.Context(), instanceObject(id), encoded, creatorName, req.Revision)
	}
	if errors.Is(err, domain.ErrPreconditionFailed) {
		writeJSON(w, http.StatusPreconditionFailed, map[string]string{"error": "instance revision is stale"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	inst.Revision = revision

	statusCode := http.StatusOK
	if create {
		statusCode = http.StatusCreated
	}
	writeJSON(w, statusCode, inst)
}

func (s *Server) deleteInstance(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !domain.InstanceIDPattern.MatchString(id) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "invalid instance id"})
		return
	}
	s.stopStream(id)

	if err := s.blobs.Delete(r.Context(), instanceObject(id)); err != nil && !errors.Is(err, domain.ErrNotFound) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	if err := s.blobs.Delete(r.Context(), cursorObject(id)); err != nil && !errors.Is(err, domain.ErrNotFound) {
		s.log.Warn("deleting connector sync cursor failed", "instance", id, "error", err)
	}
	if err := s.secrets.DeleteSecret(r.Context(), SecretName(id)); err != nil && !errors.Is(err, domain.ErrNotFound) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) testInstance(w http.ResponseWriter, r *http.Request) {
	inst, status, err := s.loadInstanceForRequest(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	prov, ok := s.registry.Get(inst.Kind)
	if !ok {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "unknown provider kind"})
		return
	}
	mat, matErr := s.oauth.Provider(&inst).Material(r.Context())
	if matErr != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": matErr.Error()})
		return
	}
	probe, probeErr := prov.TestConnection(r.Context(), inst.Config, mat)
	if probeErr != nil {
		probe = domain.ProbeResult{
			OK:     false,
			Detail: transport.Scrub(probeErr.Error(), mat.Secrets()...),
		}
	}
	now := s.now().UTC()
	updated, saveErr := s.updateInstanceStatus(r.Context(), inst.ID, func(st *domain.InstanceStatus) {
		st.CheckedAt = now
		st.OK = probe.OK
		if probe.OK {
			st.LastError = ""
		} else {
			st.LastError = probe.Detail
		}
	})
	if saveErr == nil {
		inst = updated
	}
	code := http.StatusOK
	if !probe.OK {
		code = http.StatusBadGateway
	}
	writeJSON(w, code, map[string]any{
		"probe":    probe,
		"instance": inst,
	})
}

func (s *Server) syncInstance(w http.ResponseWriter, r *http.Request) {
	inst, status, err := s.loadInstanceForRequest(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	if !inst.Enabled {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "connector instance is disabled"})
		return
	}
	prov, ok := s.registry.Get(inst.Kind)
	if !ok {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "unknown provider kind"})
		return
	}
	poller, isPoller := prov.(domain.Poller)
	if !isPoller {
		writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("provider %q uses streaming/webhook ingestion rather than polling", inst.Kind)})
		return
	}
	count, err := s.runPoll(r.Context(), &inst, poller)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"instance_id":      inst.ID,
		"events_published": count,
	})
}

func (s *Server) listTools(w http.ResponseWriter, r *http.Request) {
	inst, status, err := s.loadInstanceForRequest(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	prov, ok := s.registry.Get(inst.Kind)
	if !ok {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "unknown provider kind"})
		return
	}
	if proxyTarget, isProxy := prov.(domain.MCPProxyTarget); isProxy {
		upstream, upErr := proxyTarget.MCPTarget(r.Context(), inst.Config, s.oauth.Provider(&inst))
		if upErr != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": upErr.Error()})
			return
		}
		tools, probeErr := mcp.ProbeUpstream(r.Context(), s.tc, upstream)
		if probeErr != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": probeErr.Error()})
			return
		}
		if officialAtlassianKind(inst.Kind) {
			tools = mcp.RemoveDeferredDispatchTools(tools)
		}
		writeJSON(w, http.StatusOK, map[string]any{"mode": "proxy", "tools": tools})
		return
	}
	if native, isNative := prov.(domain.NativeToolProvider); isNative {
		writeJSON(w, http.StatusOK, map[string]any{"mode": "native", "tools": native.Tools()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"mode": "none", "tools": []domain.ToolSpec{}})
}

func (s *Server) callTool(w http.ResponseWriter, r *http.Request) {
	inst, status, err := s.loadInstanceForRequest(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	if !inst.Enabled {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "connector instance is disabled"})
		return
	}
	prov, ok := s.registry.Get(inst.Kind)
	if !ok {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "unknown provider kind"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.maxMCPBodyBytes()))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var req struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(body, &req); err != nil || strings.TrimSpace(req.Name) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name and JSON arguments are required"})
		return
	}

	if proxyTarget, isProxy := prov.(domain.MCPProxyTarget); isProxy {
		if officialAtlassianKind(inst.Kind) && mcp.IsDeferredDispatchTool(req.Name) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "generic Atlassian dispatch tools are not grantable"})
			return
		}
		upstream, upErr := proxyTarget.MCPTarget(r.Context(), inst.Config, s.oauth.Provider(&inst))
		if upErr != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": upErr.Error()})
			return
		}
		res, callErr := mcp.CallUpstreamTool(r.Context(), s.tc, upstream, req.Name, req.Arguments)
		if callErr != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": callErr.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"result": res})
		return
	}
	if native, isNative := prov.(domain.NativeToolProvider); isNative {
		res, callErr := native.CallTool(r.Context(), inst.Config, s.oauth.Provider(&inst), req.Name, req.Arguments)
		if callErr != nil {
			var secrets []string
			if mat, matErr := s.oauth.Provider(&inst).Material(r.Context()); matErr == nil {
				secrets = mat.Secrets()
			}
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": transport.Scrub(callErr.Error(), secrets...)})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"result": res})
		return
	}
	writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "provider exposes no MCP tools"})
}

func (s *Server) serveMCP(w http.ResponseWriter, r *http.Request) {
	inst, status, err := s.loadInstanceForRequest(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	if !inst.Enabled {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "connector instance is disabled"})
		return
	}
	prov, ok := s.registry.Get(inst.Kind)
	if !ok {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "unknown provider kind"})
		return
	}
	if proxyTarget, isProxy := prov.(domain.MCPProxyTarget); isProxy {
		upstream, upErr := proxyTarget.MCPTarget(r.Context(), inst.Config, s.oauth.Provider(&inst))
		if upErr != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": upErr.Error()})
			return
		}
		if officialAtlassianKind(inst.Kind) {
			mcp.ProxyHTTPWithoutDeferredDispatchers(w, r, s.tc.HTTPClient(), upstream, s.maxMCPBodyBytes())
		} else {
			mcp.ProxyHTTP(w, r, s.tc.HTTPClient(), upstream, s.maxMCPBodyBytes())
		}
		return
	}
	if native, isNative := prov.(domain.NativeToolProvider); isNative {
		mcp.ServeNativeHTTP(w, r, native, &inst, s.oauth.Provider(&inst), s.maxMCPBodyBytes())
		return
	}
	writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "provider exposes no MCP server"})
}

func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	inst, status, err := s.loadInstanceForRequest(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	if !inst.Enabled {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "connector instance is disabled"})
		return
	}
	prov, ok := s.registry.Get(inst.Kind)
	if !ok {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "unknown provider kind"})
		return
	}
	parser, isWebhook := prov.(domain.WebhookParser)
	if !isWebhook {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": fmt.Sprintf("provider %q does not support webhooks", inst.Kind)})
		return
	}

	if s.cfg.MaxWebhookBodyBytes <= 0 {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "max_webhook_body_bytes must be positive"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxWebhookBodyBytes))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	mat, err := s.oauth.Provider(&inst).Material(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	headers := make(map[string]string, len(r.Header))
	for k, vals := range r.Header {
		if len(vals) > 0 {
			headers[strings.ToLower(k)] = vals[0]
		}
	}
	events, err := parser.ParseWebhook(r.Context(), &inst, mat, headers, body)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": transport.Scrub(err.Error(), mat.Secrets()...)})
		return
	}
	if !inst.IntakeEnabled {
		writeJSON(w, http.StatusAccepted, map[string]any{"accepted": len(events), "intake_enabled": false})
		return
	}
	for _, ev := range events {
		if pubErr := s.publisher.Publish(r.Context(), ev); pubErr != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("publishing webhook event: %v", pubErr)})
			return
		}
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"accepted": len(events)})
}

func (s *Server) runPoll(ctx context.Context, inst *domain.Instance, poller domain.Poller) (int, error) {
	cursor, cursorRev, err := s.loadCursor(ctx, inst)
	if err != nil {
		s.recordSyncError(ctx, inst.ID, err)
		return 0, err
	}
	events, nextCursor, err := poller.Poll(ctx, inst, s.oauth.Provider(inst), cursor)
	if err != nil {
		s.recordSyncError(ctx, inst.ID, err)
		return 0, err
	}
	for _, ev := range events {
		if pubErr := s.publisher.Publish(ctx, ev); pubErr != nil {
			s.recordSyncError(ctx, inst.ID, pubErr)
			return 0, pubErr
		}
	}
	nextCursor.UpdatedAt = s.now().UTC()
	if saveErr := s.saveCursor(ctx, inst.ID, nextCursor, cursorRev); saveErr != nil {
		s.recordSyncError(ctx, inst.ID, saveErr)
		return 0, saveErr
	}
	now := s.now().UTC()
	if _, updErr := s.updateInstanceStatus(ctx, inst.ID, func(st *domain.InstanceStatus) {
		st.LastSyncedAt = now
		st.CheckedAt = now
		st.LastError = ""
		st.OK = true
	}); updErr != nil {
		s.log.Warn("updating connector status failed", "instance", inst.ID, "error", updErr)
	}
	return len(events), nil
}

func (s *Server) recordSyncError(ctx context.Context, id string, err error) {
	now := s.now().UTC()
	if _, updErr := s.updateInstanceStatus(ctx, id, func(st *domain.InstanceStatus) {
		st.CheckedAt = now
		st.OK = false
		st.LastError = err.Error()
	}); updErr != nil {
		s.log.Warn("recording connector sync error failed", "instance", id, "error", updErr)
	}
}

func (s *Server) reconcileStreams(parent context.Context, instances []domain.Instance) {
	desired := map[string]*domain.Instance{}
	for i := range instances {
		inst := &instances[i]
		if !inst.Enabled || !inst.IntakeEnabled {
			continue
		}
		prov, ok := s.registry.Get(inst.Kind)
		if !ok {
			continue
		}
		if _, isStream := prov.(domain.StreamRunner); isStream {
			desired[inst.ID] = inst
		}
	}

	s.streamMu.Lock()
	defer s.streamMu.Unlock()

	for id, active := range s.streams {
		want, ok := desired[id]
		if !ok || want.Revision != active.revision {
			active.cancel()
			delete(s.streams, id)
		}
	}
	for id, inst := range desired {
		if _, running := s.streams[id]; running {
			continue
		}
		prov, regOK := s.registry.Get(inst.Kind)
		if !regOK {
			continue
		}
		runner, ok := prov.(domain.StreamRunner)
		if !ok {
			continue
		}
		runCtx, cancel := context.WithCancel(parent)
		s.streams[id] = activeStream{revision: inst.Revision, cancel: cancel}
		go s.runStreamLoop(runCtx, inst, runner)
	}
}

func (s *Server) runStreamLoop(ctx context.Context, inst *domain.Instance, runner domain.StreamRunner) {
	backoff := s.cfg.ReconnectBase
	if backoff <= 0 {
		s.log.Error("invalid reconnect_base_seconds configuration", "instance", inst.ID, "kind", inst.Kind)
		return
	}
	maxBackoff := s.cfg.ReconnectMax
	if maxBackoff < backoff {
		maxBackoff = backoff
	}

	for {
		if ctx.Err() != nil {
			return
		}
		err := runner.RunStream(ctx, inst, s.oauth.Provider(inst), func(emitCtx context.Context, ev *domain.NormalizedEvent) error {
			return s.publisher.Publish(emitCtx, ev)
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.log.Warn("connector stream exited; backing off", "instance", inst.ID, "kind", inst.Kind, "error", err)
			s.recordSyncError(ctx, inst.ID, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (s *Server) stopStream(id string) {
	s.streamMu.Lock()
	active, ok := s.streams[id]
	if ok {
		delete(s.streams, id)
	}
	s.streamMu.Unlock()
	if ok {
		active.cancel()
	}
}

func (s *Server) stopAllStreams() {
	s.streamMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.streams))
	for id, active := range s.streams {
		cancels = append(cancels, active.cancel)
		delete(s.streams, id)
	}
	s.streamMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (s *Server) loadAllInstances(ctx context.Context) ([]domain.Instance, error) {
	keys, err := s.blobs.List(ctx, instancePrefix)
	if err != nil {
		return nil, err
	}
	sort.Strings(keys)
	out := make([]domain.Instance, 0, len(keys))
	for _, key := range keys {
		data, rev, err := s.blobs.GetWithRevision(ctx, key)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var inst domain.Instance
		if err := json.Unmarshal(data, &inst); err != nil {
			return nil, fmt.Errorf("decoding %s: %w", key, err)
		}
		inst.Revision = rev
		out = append(out, inst)
	}
	return out, nil
}

func (s *Server) loadInstanceForRequest(ctx context.Context, rawID string) (domain.Instance, int, error) {
	id := strings.TrimSpace(rawID)
	if !domain.InstanceIDPattern.MatchString(id) {
		return domain.Instance{}, http.StatusUnprocessableEntity, errors.New("invalid instance id")
	}
	data, rev, err := s.blobs.GetWithRevision(ctx, instanceObject(id))
	if errors.Is(err, domain.ErrNotFound) {
		return domain.Instance{}, http.StatusNotFound, errors.New("connector instance not found")
	}
	if err != nil {
		return domain.Instance{}, http.StatusServiceUnavailable, err
	}
	var inst domain.Instance
	if err := json.Unmarshal(data, &inst); err != nil {
		return domain.Instance{}, http.StatusInternalServerError, err
	}
	inst.Revision = rev
	return inst, http.StatusOK, nil
}

func (s *Server) updateInstanceStatus(ctx context.Context, id string, mutate func(*domain.InstanceStatus)) (domain.Instance, error) {
	for range 3 {
		data, rev, err := s.blobs.GetWithRevision(ctx, instanceObject(id))
		if err != nil {
			return domain.Instance{}, err
		}
		var inst domain.Instance
		if unmarshalErr := json.Unmarshal(data, &inst); unmarshalErr != nil {
			return domain.Instance{}, unmarshalErr
		}
		mutate(&inst.LastStatus)
		inst.Revision = ""
		encoded, err := json.MarshalIndent(inst, "", "  ")
		if err != nil {
			return domain.Instance{}, err
		}
		newRev, err := s.blobs.PutIfMatch(ctx, instanceObject(id), encoded, creatorName, rev)
		if errors.Is(err, domain.ErrPreconditionFailed) {
			continue
		}
		if err != nil {
			return domain.Instance{}, err
		}
		inst.Revision = newRev
		return inst, nil
	}
	return domain.Instance{}, domain.ErrPreconditionFailed
}

func (s *Server) loadCursor(ctx context.Context, inst *domain.Instance) (*domain.SyncCursor, string, error) {
	data, rev, err := s.blobs.GetWithRevision(ctx, cursorObject(inst.ID))
	if errors.Is(err, domain.ErrNotFound) {
		if s.cfg.SyncLookback <= 0 {
			return nil, "", errors.New("sync_lookback_seconds must be positive")
		}
		return &domain.SyncCursor{Cursor: s.now().UTC().Add(-s.cfg.SyncLookback), ETags: map[string]string{}}, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var cursor domain.SyncCursor
	if err := json.Unmarshal(data, &cursor); err != nil {
		return nil, "", err
	}
	if cursor.ETags == nil {
		cursor.ETags = map[string]string{}
	}
	return &cursor, rev, nil
}

func (s *Server) saveCursor(ctx context.Context, id string, cursor *domain.SyncCursor, rev string) error {
	encoded, err := json.MarshalIndent(cursor, "", "  ")
	if err != nil {
		return err
	}
	if rev == "" {
		_, err = s.blobs.PutIfAbsent(ctx, cursorObject(id), encoded, creatorName)
		if errors.Is(err, domain.ErrPreconditionFailed) {
			return s.blobs.PutJSON(ctx, cursorObject(id), cursor, creatorName)
		}
		return err
	}
	_, err = s.blobs.PutIfMatch(ctx, cursorObject(id), encoded, creatorName, rev)
	return err
}

func (s *Server) decodeUpsert(w http.ResponseWriter, r *http.Request) (*upsertRequest, error) {
	if s.cfg.MaxBodyBytes <= 0 {
		return nil, errors.New("max_body_bytes must be positive")
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("reading request body: %w", err)
	}
	var req upsertRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	return &req, nil
}

func (s *Server) instancePollInterval(inst *domain.Instance) time.Duration {
	var parsed map[string]any
	if json.Unmarshal(inst.Config, &parsed) == nil {
		if raw, ok := parsed["poll_interval_seconds"]; ok {
			switch v := raw.(type) {
			case float64:
				if v > 0 {
					return time.Duration(v) * time.Second
				}
			case string:
				if sec, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && sec > 0 {
					return time.Duration(sec) * time.Second
				}
			}
		}
	}
	if s.cfg.DefaultPollInterval > 0 {
		return s.cfg.DefaultPollInterval
	}
	return time.Minute
}

func (s *Server) tryStartPoll(id string) bool {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	if s.pollRunning[id] {
		return false
	}
	s.pollRunning[id] = true
	return true
}

func (s *Server) finishPoll(id string) {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	delete(s.pollRunning, id)
}

func (s *Server) maxMCPBodyBytes() int64 {
	return s.cfg.MaxMCPBodyBytes
}

func instanceObject(id string) string { return instancePrefix + id + ".json" }
func cursorObject(id string) string   { return cursorPrefix + id + ".json" }

func writeJSON(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if data, err := json.Marshal(value); err == nil {
		if _, writeErr := w.Write(data); writeErr != nil {
			return
		}
	}
}
