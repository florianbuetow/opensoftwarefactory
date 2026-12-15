package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

import "opensoftwarefactory/orchestrator/pipeline"

type configReference struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

type configReferenceEdge struct {
	Source  configReference   `json:"source"`
	Targets []configReference `json:"targets"`
}

func (s *server) newSQLDBRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	baseURL, err := url.Parse(s.sqldbURL)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL.String(), body)
	if err != nil {
		return nil, err
	}
	req.URL.Path = strings.TrimRight(baseURL.Path, "/") + path
	return req, nil
}

func (s *server) syncRunStart(ctx context.Context, run *RunRecord) {
	if s.sqldbURL == "" || s.httpClient == nil || run == nil {
		return
	}
	payload := map[string]any{
		"trace_id":         run.TraceID,
		"workflow":         run.Workflow,
		"workflow_version": run.WorkflowVersion,
		"started":          run.Started.UTC().Format(time.RFC3339),
		"status":           "Running",
		"started_by":       run.StartedBy,
		"input_artifact":   run.InputArtifact,
		"source":           run.Source,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.sqldbTimeout)
	defer cancel()
	req, err := s.newSQLDBRequest(reqCtx, http.MethodPut, "/api/runs/"+url.PathEscape(run.TraceID), bytes.NewReader(raw))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("syncing started run to sqldb failed", "trace_id", run.TraceID, "error", err)
		}
		return
	}
	if closeErr := resp.Body.Close(); closeErr != nil && s.logger != nil {
		s.logger.Warn("closing sqldb response body failed", "trace_id", run.TraceID, "error", closeErr)
	}
}

func (s *server) syncRunDelete(ctx context.Context, traceID string) {
	if s.sqldbURL == "" || s.httpClient == nil {
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.sqldbTimeout)
	defer cancel()
	req, err := s.newSQLDBRequest(reqCtx, http.MethodDelete, "/api/runs/"+url.PathEscape(traceID), http.NoBody)
	if err != nil {
		return
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("syncing deleted run to sqldb failed", "trace_id", traceID, "error", err)
		}
		return
	}
	if closeErr := resp.Body.Close(); closeErr != nil && s.logger != nil {
		s.logger.Warn("closing sqldb response body failed", "trace_id", traceID, "error", closeErr)
	}
}

func (s *server) syncConfigReferences(ctx context.Context, source configReference, targets []configReference) error {
	if s.sqldbURL == "" || s.httpClient == nil {
		return nil
	}
	raw, err := json.Marshal(configReferenceEdge{Source: source, Targets: targets})
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.sqldbTimeout)
	defer cancel()
	req, err := s.newSQLDBRequest(reqCtx, http.MethodPut, "/api/config-references", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, s.maxBodyBytes))
		closeErr := resp.Body.Close()
		if readErr != nil || closeErr != nil {
			return errors.Join(readErr, closeErr)
		}
		return fmt.Errorf("config reference index answered %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return resp.Body.Close()
}

func (s *server) syncConfigVersion(ctx context.Context, def *pipeline.Definition) error {
	if s.sqldbURL == "" || s.httpClient == nil {
		return errors.New("configuration index is unavailable")
	}
	body, err := json.Marshal(map[string]any{
		"kind": configurationWorkflowKind, "name": def.Name, "version": fmt.Sprintf("v%d", pipeline.DefinitionVersion(def)),
		"created": def.Created, "creator": def.CreatedBy,
	})
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.sqldbTimeout)
	defer cancel()
	req, err := s.newSQLDBRequest(reqCtx, http.MethodPut, "/api/config-versions", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return errors.Join(fmt.Errorf("configuration index answered %s", resp.Status), resp.Body.Close())
	}
	return resp.Body.Close()
}

func (s *server) indexStoredWorkflows(ctx context.Context) error {
	c, err := s.config()
	if err != nil {
		return err
	}
	slices.SortFunc(c.Workflows, func(a, b pipeline.Definition) int {
		if compared := strings.Compare(a.Name, b.Name); compared != 0 {
			return compared
		}
		return cmp.Compare(pipeline.DefinitionVersion(&a), pipeline.DefinitionVersion(&b))
	})
	for i := range c.Workflows {
		if err = s.syncConfigVersion(ctx, &c.Workflows[i]); err != nil {
			return fmt.Errorf("indexing workflow version: %w", err)
		}
	}
	return nil
}

func (s *server) configRetirement(ctx context.Context, phase, retirementID string, versions []configReference) (int, error) {
	body, err := json.Marshal(map[string]any{"retirement_id": retirementID, "versions": versions})
	if err != nil {
		return 0, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.sqldbTimeout)
	defer cancel()
	req, err := s.newSQLDBRequest(reqCtx, http.MethodPost, "/api/config-retirements/"+phase, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && s.logger != nil {
			s.logger.Warn("closing configuration retirement response failed", "error", closeErr)
		}
	}()
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, errors.New("configuration versions cannot be retired")
	}
	return resp.StatusCode, nil
}

func workflowConfigReferences(c Config, def *pipeline.Definition) []configReference {
	seen := map[configReference]bool{}
	add := func(ref configReference) {
		if ref.Kind != "" && ref.Name != "" && ref.Version != "" {
			seen[ref] = true
		}
	}
	for _, ref := range pipeline.AgentRefs(*def) {
		if name, version, ok := strings.Cut(ref, "@"); ok {
			add(configReference{Kind: "agent", Name: name, Version: version})
		}
	}
	for _, ref := range pipeline.FunctionRefs(*def) {
		if name, version, ok := strings.Cut(ref, "@"); ok {
			add(configReference{Kind: "function", Name: name, Version: version})
		}
	}
	for _, nested := range pipeline.NestedDefinitions(c.Workflows, def) {
		add(configReference{Kind: "workflow", Name: nested.Name, Version: fmt.Sprintf("v%d", pipeline.DefinitionVersion(&nested))})
	}
	out := make([]configReference, 0, len(seen))
	for ref := range seen {
		out = append(out, ref)
	}
	slices.SortFunc(out, func(a, b configReference) int {
		return strings.Compare(a.Kind+"\x00"+a.Name+"\x00"+a.Version, b.Kind+"\x00"+b.Name+"\x00"+b.Version)
	})
	return out
}

func runConfigReferences(meta *RunMetadata) []configReference {
	seen := map[configReference]bool{}
	add := func(ref configReference) { seen[ref] = true }
	add(configReference{Kind: "workflow", Name: meta.Workflow.Name, Version: fmt.Sprintf("v%d", meta.Workflow.Version)})
	for _, workflow := range meta.Workflows {
		add(configReference{Kind: "workflow", Name: workflow.Name, Version: fmt.Sprintf("v%d", workflow.Version)})
	}
	for agentRef, raw := range meta.Agents {
		name, version, ok := strings.Cut(agentRef, "@")
		if !ok {
			continue
		}
		add(configReference{Kind: "agent", Name: name, Version: version})
		settings, ok := raw.(AgentSettings)
		if !ok {
			continue
		}
		for skill, skillVersion := range settings.Skills {
			add(configReference{Kind: "skill", Name: skill, Version: skillVersion})
		}
		for policy, policyVersion := range settings.PolicyVersions {
			add(configReference{Kind: "policy", Name: policy, Version: policyVersion})
		}
	}
	for fnRef := range meta.Functions {
		if name, version, ok := strings.Cut(fnRef, "@"); ok {
			add(configReference{Kind: "function", Name: name, Version: version})
		}
	}
	out := make([]configReference, 0, len(seen))
	for ref := range seen {
		out = append(out, ref)
	}
	slices.SortFunc(out, func(a, b configReference) int {
		return strings.Compare(a.Kind+"\x00"+a.Name+"\x00"+a.Version, b.Kind+"\x00"+b.Name+"\x00"+b.Version)
	})
	return out
}

func (s *server) recordRunArtifact(ctx context.Context, objectID, traceID, executionID, stepID string, round int, creator string) {
	if s.sqldbURL == "" || objectID == "" || traceID == "" {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"object_id":    objectID,
		"trace_id":     traceID,
		"execution_id": executionID,
		"step_id":      stepID,
		"round":        round,
		"creator":      creator,
	})
	if err != nil {
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.sqldbTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.sqldbURL+"/api/function-artifacts", bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("recording run artifact failed", "object_id", objectID, "error", err)
		}
		return
	}
	if closeErr := resp.Body.Close(); closeErr != nil && s.logger != nil {
		s.logger.Warn("closing run artifact response failed", "object_id", objectID, "error", closeErr)
	}
}
