package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

import "opensoftwarefactory/orchestrator/pipeline"

const (
	configurationAgentKind    = "agent"
	configurationPolicyKind   = "policy"
	configurationSkillKind    = "skill"
	configurationWorkflowKind = "workflow"
)

// validateWorkflow applies the same graph validation as a save without mutating storage.
func (s *server) validateWorkflow(w http.ResponseWriter, r *http.Request) {
	caller, authorized := s.requireFactoryCaller(w, r, "factory/workflow_validate")
	if !authorized {
		return
	}
	var body workflowView
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.maxBodyBytes))
	d.DisallowUnknownFields()
	if err := d.Decode(&body); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	if err := d.Decode(&struct{}{}); err != io.EOF {
		s.fail(w, http.StatusBadRequest, errors.New("request body must contain one JSON object"))
		return
	}
	c, err := s.config()
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	def := body.Definition
	def.Name = r.PathValue("name")
	if newest, ok := c.find(def.Name, 0); ok {
		def.Version = newest.Version + 1
	} else {
		def.Version = 1
	}
	c.Workflows = append(c.Workflows, def)
	pipeline.PinReferences(c.Workflows)
	if err = s.callerMayRun(r.Context(), caller, c, &c.Workflows[len(c.Workflows)-1]); err != nil {
		s.fail(w, http.StatusForbidden, err)
		return
	}
	if err = c.validate(&s.limits); err == nil {
		err = s.validateWorkspaceWriters(r.Context(), &def)
	}
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"valid": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"valid": true})
}

// listRuns forwards bounded indexed run queries to sqldb. Orchestrator remains the
// agent-facing owner of the run API while sqldb owns its query index.
func (s *server) listRuns(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(s.sqldbURL) == "" || s.httpClient == nil {
		s.fail(w, http.StatusServiceUnavailable, errors.New("run index is unavailable"))
		return
	}
	q := url.Values{}
	for _, key := range []string{"workflow", "status", "limit", "started_after", "started_before"} {
		if value := strings.TrimSpace(r.URL.Query().Get(key)); value != "" {
			q.Set(key, value)
		}
	}
	version := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("version")); raw != "" {
		var err error
		version, err = strconv.Atoi(raw)
		if err != nil || version < 1 {
			s.fail(w, http.StatusBadRequest, errors.New("version must be a positive integer"))
			return
		}
		q.Set("version", strconv.Itoa(version))
	}
	req, err := s.newSQLDBRequest(r.Context(), http.MethodGet, "/api/runs", http.NoBody)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	req.URL.RawQuery = q.Encode()
	resp, err := s.httpClient.Do(req)
	if err != nil {
		s.fail(w, http.StatusBadGateway, errors.New("run index is not reachable"))
		return
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && s.logger != nil {
			s.logger.Warn("closing run index response failed", "error", closeErr)
		}
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, s.maxBodyBytes))
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	if resp.StatusCode/100 != 2 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		s.writeResponseBytes(w, raw, "run index error response")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	s.writeResponseBytes(w, raw, "run index response")
}

type replayRequest struct {
	WorkflowName    string                    `json:"workflow_name"`
	Repository      string                    `json:"repository"`
	SourceBranch    string                    `json:"source_branch"`
	Commit          string                    `json:"commit"`
	SourceOverrides []pipeline.SourceOverride `json:"source_overrides,omitempty"`
	SourceMapping   []pipeline.SourceMapping  `json:"source_mapping,omitempty"`
	WorkflowVersion int                       `json:"workflow_version"`
}

func (s *server) rerun(w http.ResponseWriter, r *http.Request) {
	s.replayRun(w, r, false)
}

func (s *server) backtest(w http.ResponseWriter, r *http.Request) {
	s.replayRun(w, r, true)
}

func (s *server) replayRun(w http.ResponseWriter, r *http.Request, backtest bool) {
	tool := "factory/run_rerun"
	if backtest {
		tool = "factory/run_backtest"
	}
	caller, authorized := s.requireFactoryCaller(w, r, tool)
	if !authorized {
		return
	}
	trace := r.PathValue("trace")
	if !isTraceID(trace) {
		s.fail(w, http.StatusBadRequest, errors.New("trace id must be 32 lowercase hex characters"))
		return
	}
	var request replayRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.maxBodyBytes))
	d.DisallowUnknownFields()
	if err := d.Decode(&request); err != nil && !errors.Is(err, io.EOF) {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	if backtest && (request.SourceOverrides != nil || strings.TrimSpace(request.Repository) != "" || strings.TrimSpace(request.SourceBranch) != "" || strings.TrimSpace(request.Commit) != "") {
		s.fail(w, http.StatusBadRequest, errors.New("backtest repository, source_branch, and commit come from the recorded run"))
		return
	}
	var original RunRecord
	if err := s.readRunJSON(r, trace, "run.json", &original); err != nil {
		s.failReplayRead(w, err)
		return
	}
	var recordedMetadata struct {
		Agents     map[string]AgentSettings `json:"agents"`
		DevPod     *pipeline.DevPod         `json:"dev_pod"`
		Workspaces string                   `json:"workspaces,omitempty"`
	}
	if err := s.readRunJSON(r, trace, pipeline.MetadataFile, &recordedMetadata); err != nil {
		s.failReplayRead(w, err)
		return
	}
	name := strings.TrimSpace(request.WorkflowName)
	if name == "" {
		name = original.Workflow
	}
	version := request.WorkflowVersion
	if version == 0 {
		version = original.WorkflowVersion
	}
	c, err := s.config()
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	def, ok, resolveErr := s.findWorkflow(r.Context(), c, name, version)
	if resolveErr != nil {
		s.fail(w, http.StatusBadGateway, resolveErr)
		return
	}
	if !ok {
		s.fail(w, http.StatusNotFound, errors.New("unknown workflow version"))
		return
	}
	if err = s.callerMayRun(r.Context(), caller, c, &def); err != nil {
		s.fail(w, http.StatusForbidden, err)
		return
	}
	input, err := s.blobs.Get(r.Context(), original.InputArtifact)
	if err != nil {
		s.failReplayRead(w, err)
		return
	}
	var override *pipeline.DevPodOverride
	var sources []pipeline.RecordedSource
	switch {
	case pipeline.UsesWorkspaces(&def) || len(pipeline.SourceKeys(&def, c.Workflows, "root")) > 1 || request.SourceMapping != nil || request.SourceOverrides != nil || recordedMetadata.Workspaces != "":
		sources, err = s.replaySources(r, c, trace, &original, recordedMetadata.DevPod, &def, &request)
		if err != nil {
			s.fail(w, http.StatusConflict, err)
			return
		}
	case backtest:
		if workflowHasRepository(&def) {
			if recordedMetadata.DevPod == nil || recordedMetadata.DevPod.Repository == "" || recordedMetadata.DevPod.SourceBranch == "" || recordedMetadata.DevPod.SourceCommit == "" {
				s.fail(w, http.StatusConflict, errors.New("recorded run has no resolved repository, source branch, and commit for an exact backtest"))
				return
			}
			override = &pipeline.DevPodOverride{Repository: recordedMetadata.DevPod.Repository, SourceBranch: recordedMetadata.DevPod.SourceBranch, SourceCommit: recordedMetadata.DevPod.SourceCommit}
		}
	case request.Repository != "" || request.SourceBranch != "" || request.Commit != "":
		override = &pipeline.DevPodOverride{Repository: strings.TrimSpace(request.Repository), SourceBranch: strings.TrimSpace(request.SourceBranch), SourceCommit: strings.TrimSpace(request.Commit)}
	}
	if err = pipeline.ValidateDevPodOverride(&def, override); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	newTrace, err := newRunID()
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	creator := strings.TrimSpace(r.Header.Get("X-Creator"))
	if creator == "" {
		creator = teamCommsCreator
	}
	pinnedPolicies := &replayPolicyPins{Sources: sources, OriginalAgents: recordedMetadata.Agents, Candidate: name != original.Workflow || version != original.WorkflowVersion}
	run, err := s.launchWorkflowRunPinned(r.Context(), c, &def, newTrace, input, creator, original.InputArtifact, map[bool]string{true: "backtest", false: "rerun"}[backtest], nil, override, pinnedPolicies)
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"trace_id": newTrace, "execution_id": run.ExecutionID, "workflow": def.Name, "workflow_version": def.Version, "input_artifact": run.InputArtifact})
}

func (s *server) readRunJSON(r *http.Request, trace, name string, out any) error {
	raw, err := s.blobs.Get(r.Context(), pipeline.ArtifactID(pipeline.RunPrefix(trace), name))
	if err != nil {
		return err
	}
	if err = json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("recorded run %s is invalid: %w", name, err)
	}
	return nil
}

func (s *server) failReplayRead(w http.ResponseWriter, err error) {
	if errors.Is(err, pipeline.ErrNotFound) {
		s.fail(w, http.StatusNotFound, errors.New("recorded run evidence is missing"))
		return
	}
	s.fail(w, http.StatusBadGateway, err)
}

func workflowHasRepository(def *pipeline.Definition) bool {
	for i := range def.Steps {
		if def.Steps[i].Service == pipeline.DevPodService && def.Steps[i].Repository != "" {
			return true
		}
	}
	return false
}

func (s *server) writeRunDetail(w http.ResponseWriter, r *http.Request, status *RunStatus) {
	var record RunRecord
	if err := s.readRunJSON(r, status.TraceID, "run.json", &record); err != nil && !errors.Is(err, pipeline.ErrNotFound) && s.logger != nil {
		s.logger.Warn("reading run record for detail failed", "trace_id", status.TraceID, "error", err)
	}
	var metadata json.RawMessage
	if raw, err := s.blobs.Get(r.Context(), pipeline.ArtifactID(pipeline.RunPrefix(status.TraceID), pipeline.MetadataFile)); err == nil && json.Valid(raw) {
		metadata = raw
	}
	statusJSON, err := json.Marshal(status)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	var detail map[string]any
	if err = json.Unmarshal(statusJSON, &detail); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	if record.TraceID != "" {
		detail["run"] = record
	}
	if len(metadata) > 0 {
		detail["metadata"] = metadata
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *server) configurationReferences(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	path := r.PathValue("path")
	marker := "/versions/"
	markerAt := strings.LastIndex(path, marker)
	if markerAt <= 0 {
		s.fail(w, http.StatusNotFound, errors.New("configuration reference endpoint not found"))
		return
	}
	name := path[:markerAt]
	remainder := path[markerAt+len(marker):]
	version, operation, ok := strings.Cut(remainder, "/")
	if !ok || (operation != "dependencies" && operation != "dependents") || name == "" || version == "" {
		s.fail(w, http.StatusNotFound, errors.New("configuration reference endpoint not found"))
		return
	}
	if kind != configurationWorkflowKind && kind != configurationAgentKind && kind != configurationSkillKind && kind != configurationPolicyKind {
		s.fail(w, http.StatusBadRequest, errors.New("kind must be workflow, agent, skill, or policy"))
		return
	}
	if operation == "dependents" {
		s.proxyConfigurationDependents(w, r, configReference{Kind: kind, Name: name, Version: version})
		return
	}
	if kind == configurationWorkflowKind {
		n, err := strconv.Atoi(strings.TrimPrefix(version, "v"))
		c, configErr := s.config()
		if err != nil || n < 1 || configErr != nil {
			if configErr != nil {
				s.fail(w, http.StatusInternalServerError, configErr)
			} else {
				s.fail(w, http.StatusNotFound, errors.New("unknown workflow version"))
			}
			return
		}
		def, found := c.find(name, n)
		if !found {
			s.fail(w, http.StatusNotFound, errors.New("unknown workflow version"))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"references": workflowConfigReferences(c, &def)})
		return
	}
	if kind == configurationSkillKind || kind == configurationPolicyKind {
		writeJSON(w, http.StatusOK, map[string]any{"references": []configReference{}})
		return
	}
	s.proxyRegistryDependencies(w, r, kind, name, version)
}

func (s *server) proxyConfigurationDependents(w http.ResponseWriter, r *http.Request, target configReference) {
	if s.sqldbURL == "" || s.httpClient == nil {
		s.fail(w, http.StatusServiceUnavailable, errors.New("configuration reference index is unavailable"))
		return
	}
	req, err := s.newSQLDBRequest(r.Context(), http.MethodGet, "/api/config-dependents", http.NoBody)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	q := req.URL.Query()
	q.Set("kind", target.Kind)
	q.Set("name", target.Name)
	q.Set("version", target.Version)
	req.URL.RawQuery = q.Encode()
	s.copyReferenceResponse(w, req)
}

func (s *server) proxyRegistryDependencies(w http.ResponseWriter, r *http.Request, kind, name, version string) {
	base := strings.TrimRight(s.registryURLs[kind], "/")
	if base == "" || s.httpClient == nil {
		s.fail(w, http.StatusServiceUnavailable, errors.New("configuration registry is unavailable"))
		return
	}
	segments := strings.Split(name, "/")
	for i := range segments {
		segments[i] = url.PathEscape(segments[i])
	}
	endpoint := base + "/" + kind + "s/" + strings.Join(segments, "/") + "/" + url.PathEscape(version) + "/dependencies"
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	req.Header.Set("X-Factory-Registry-Key", s.registryKey)
	s.copyReferenceResponse(w, req)
}

func (s *server) copyReferenceResponse(w http.ResponseWriter, req *http.Request) {
	resp, err := s.httpClient.Do(req)
	if err != nil {
		s.fail(w, http.StatusBadGateway, errors.New("configuration reference service is not reachable"))
		return
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && s.logger != nil {
			s.logger.Warn("closing configuration reference response failed", "error", closeErr)
		}
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, s.maxBodyBytes))
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	s.writeResponseBytes(w, raw, "configuration reference response")
}

func (s *server) writeResponseBytes(w http.ResponseWriter, raw []byte, response string) {
	if _, err := w.Write(raw); err != nil && s.logger != nil {
		s.logger.Warn("writing "+response+" failed", "error", err)
	}
}
