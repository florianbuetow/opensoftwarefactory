package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

import "opensoftwarefactory/orchestrator/pipeline"

type unavailableConfigReference struct {
	Source configReference `json:"source"`
	Target configReference `json:"target"`
}

func (s *server) registerConfigMigration(mux *http.ServeMux) {
	mux.HandleFunc("POST /internal/config-references/migrate", func(w http.ResponseWriter, r *http.Request) {
		if s.registryKey == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Factory-Registry-Key")), []byte(s.registryKey)) != 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		result, err := s.migrateWorkflowReferences(r.Context())
		if err != nil {
			s.fail(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
}

func (s *server) migrateWorkflowReferences(ctx context.Context) (map[string]any, error) {
	c, err := s.config()
	if err != nil {
		return nil, err
	}
	slices.SortFunc(c.Workflows, func(a, b pipeline.Definition) int {
		return strings.Compare(a.Name+fmt.Sprintf("@v%09d", pipeline.DefinitionVersion(&a)), b.Name+fmt.Sprintf("@v%09d", pipeline.DefinitionVersion(&b)))
	})
	active := map[configReference]bool{}
	unavailable := []unavailableConfigReference{}
	errorsFound := []string{}
	for i := range c.Workflows {
		def := &c.Workflows[i]
		source := configReference{Kind: configurationWorkflowKind, Name: def.Name, Version: fmt.Sprintf("v%d", pipeline.DefinitionVersion(def))}
		valid := []configReference{}
		for _, target := range workflowConfigReferences(c, def) {
			known, cached := active[target]
			if !cached {
				known, err = s.configVersionActive(ctx, target)
				if err != nil {
					return nil, err
				}
				active[target] = known
			}
			if known {
				valid = append(valid, target)
			} else {
				unavailable = append(unavailable, unavailableConfigReference{Source: source, Target: target})
			}
		}
		if syncErr := s.syncConfigReferences(ctx, source, valid); syncErr != nil {
			return nil, syncErr
		}
		coverageID := fmt.Sprintf("workflow-reference-coverage/%s/v%d.json", def.Name, pipeline.DefinitionVersion(def))
		coverage, marshalErr := json.Marshal(map[string]any{"complete": true, "unavailable": len(unavailable)})
		if marshalErr != nil {
			return nil, marshalErr
		}
		if putErr := s.blobs.Put(ctx, coverageID, coverage, pipeline.Meta{Creator: teamCommsCreator}); putErr != nil {
			return nil, putErr
		}
	}
	runCount, runUnavailable, runErrors, err := s.migrateRunReferences(ctx, active)
	if err != nil {
		return nil, err
	}
	unavailable = append(unavailable, runUnavailable...)
	errorsFound = append(errorsFound, runErrors...)
	schedules, bindings, automationUnavailable, automationErrors, err := s.migrateAutomationReferences(ctx, active)
	if err != nil {
		return nil, err
	}
	unavailable = append(unavailable, automationUnavailable...)
	errorsFound = append(errorsFound, automationErrors...)
	return map[string]any{"workflows": len(c.Workflows), "runs": runCount, "schedules": schedules, "bindings": bindings, "unavailable": unavailable, "errors": errorsFound}, nil
}

func (s *server) migrateAutomationReferences(ctx context.Context, active map[configReference]bool) (scheduleCount, bindingCount int, unavailable []unavailableConfigReference, errorsFound []string, err error) {
	register := func(source, target configReference) error {
		known, cached := active[target]
		if !cached {
			known, err = s.configVersionActive(ctx, target)
			if err != nil {
				return err
			}
			active[target] = known
		}
		if !known {
			unavailable = append(unavailable, unavailableConfigReference{Source: source, Target: target})
			return nil
		}
		return s.syncConfigReferences(ctx, source, []configReference{target})
	}
	if s.scheduler != nil {
		schedules, loadErr := s.scheduler.loadSchedules(ctx)
		if loadErr != nil {
			errorsFound = append(errorsFound, "schedules: "+loadErr.Error())
		} else {
			for i := range schedules {
				schedule := &schedules[i]
				source := configReference{Kind: "schedule", Name: schedule.ID, Version: "v1"}
				target := configReference{Kind: configurationWorkflowKind, Name: schedule.Workflow, Version: fmt.Sprintf("v%d", schedule.WorkflowVersion)}
				if registrationErr := register(source, target); registrationErr != nil {
					return scheduleCount, bindingCount, unavailable, errorsFound, registrationErr
				}
				scheduleCount++
			}
		}
	}
	if s.intake != nil {
		bindings, loadErr := s.intake.loadBindings(ctx)
		if loadErr != nil {
			errorsFound = append(errorsFound, "bindings: "+loadErr.Error())
		} else {
			for i := range bindings {
				binding := &bindings[i]
				source := configReference{Kind: "binding", Name: binding.ID, Version: "v1"}
				target := configReference{Kind: configurationWorkflowKind, Name: binding.Workflow, Version: fmt.Sprintf("v%d", binding.WorkflowVersion)}
				if registrationErr := register(source, target); registrationErr != nil {
					return scheduleCount, bindingCount, unavailable, errorsFound, registrationErr
				}
				bindingCount++
			}
		}
	}
	return scheduleCount, bindingCount, unavailable, errorsFound, nil
}

func (s *server) migrateRunReferences(ctx context.Context, active map[configReference]bool) (count int, unavailable []unavailableConfigReference, errorsFound []string, err error) {
	cursor := ""
	unavailable = []unavailableConfigReference{}
	errorsFound = []string{}
	for {
		traces, next, err := s.migrationRunPage(ctx, cursor)
		if err != nil {
			return count, unavailable, errorsFound, err
		}
		for _, trace := range traces {
			meta, metaErr := s.migrationRunMetadata(ctx, trace)
			if metaErr != nil {
				errorsFound = append(errorsFound, fmt.Sprintf("run %s: %v", trace, metaErr))
				continue
			}
			source := configReference{Kind: "run", Name: trace, Version: "v1"}
			valid := []configReference{}
			for _, target := range runConfigReferences(&meta) {
				known, cached := active[target]
				if !cached {
					known, err = s.configVersionActive(ctx, target)
					if err != nil {
						return count, unavailable, errorsFound, err
					}
					active[target] = known
				}
				if known {
					valid = append(valid, target)
				} else {
					unavailable = append(unavailable, unavailableConfigReference{Source: source, Target: target})
				}
			}
			if syncErr := s.syncConfigReferences(ctx, source, valid); syncErr != nil {
				return count, unavailable, errorsFound, syncErr
			}
			count++
		}
		if next == "" {
			return count, unavailable, errorsFound, nil
		}
		if next == cursor {
			return count, unavailable, errorsFound, errors.New("run migration cursor did not advance")
		}
		cursor = next
	}
}

func (s *server) migrationRunPage(ctx context.Context, cursor string) (traces []string, next string, err error) {
	reqCtx, cancel := context.WithTimeout(ctx, s.sqldbTimeout)
	defer cancel()
	req, err := s.newSQLDBRequest(reqCtx, http.MethodGet, "/api/config-reference-migration/runs", http.NoBody)
	if err != nil {
		return nil, "", err
	}
	q := req.URL.Query()
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	req.URL.RawQuery = q.Encode()
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && s.logger != nil {
			s.logger.Warn("closing run migration page failed", "error", closeErr)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("run migration index answered %s", resp.Status)
	}
	var page struct {
		NextCursor string `json:"next_cursor"`
		Runs       []struct {
			TraceID string `json:"trace_id"`
		} `json:"runs"`
	}
	if decodeErr := json.NewDecoder(io.LimitReader(resp.Body, s.maxBodyBytes)).Decode(&page); decodeErr != nil {
		return nil, "", decodeErr
	}
	traces = make([]string, 0, len(page.Runs))
	for _, run := range page.Runs {
		if !isTraceID(run.TraceID) {
			return nil, "", errors.New("run migration index returned an invalid trace id")
		}
		traces = append(traces, run.TraceID)
	}
	return traces, page.NextCursor, nil
}

func (s *server) migrationRunMetadata(ctx context.Context, trace string) (RunMetadata, error) {
	raw, err := s.blobs.Get(ctx, pipeline.ArtifactID(pipeline.RunPrefix(trace), pipeline.MetadataFile))
	if err != nil {
		return RunMetadata{}, err
	}
	var stored struct {
		Agents map[string]json.RawMessage `json:"agents"`
		RunMetadata
	}
	if unmarshalErr := json.Unmarshal(raw, &stored); unmarshalErr != nil {
		return RunMetadata{}, unmarshalErr
	}
	stored.RunMetadata.Agents = map[string]any{}
	for ref, agentRaw := range stored.Agents {
		var settings AgentSettings
		if json.Unmarshal(agentRaw, &settings) == nil && settings.TimeoutSeconds > 0 {
			stored.RunMetadata.Agents[ref] = settings
		}
	}
	if stored.Workflow.Name == "" || stored.Workflow.Version < 1 {
		return RunMetadata{}, errors.New("run metadata has no pinned workflow")
	}
	return stored.RunMetadata, nil
}

func (s *server) configVersionActive(ctx context.Context, target configReference) (bool, error) {
	if s.sqldbURL == "" || s.httpClient == nil {
		return false, errors.New("configuration index is unavailable")
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.sqldbTimeout)
	defer cancel()
	req, err := s.newSQLDBRequest(reqCtx, http.MethodGet, "/api/config-versions", http.NoBody)
	if err != nil {
		return false, err
	}
	req.URL.RawQuery = url.Values{"kind": {target.Kind}, "name": {target.Name}}.Encode()
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && s.logger != nil {
			s.logger.Warn("closing configuration version response failed", "error", closeErr)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("configuration index answered %s", resp.Status)
	}
	var result struct {
		Versions []struct {
			Version string `json:"version"`
		} `json:"versions"`
	}
	if decodeErr := json.NewDecoder(io.LimitReader(resp.Body, s.maxBodyBytes)).Decode(&result); decodeErr != nil {
		return false, decodeErr
	}
	for _, version := range result.Versions {
		if version.Version == target.Version {
			return true, nil
		}
	}
	return false, nil
}
