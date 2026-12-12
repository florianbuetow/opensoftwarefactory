package main

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

import "opensoftwarefactory/orchestrator/pipeline"

const configReferencesTestPath = "/api/config-references"

func TestExplicitReferenceMigrationRegistersWorkflowsAndPagesRuns(t *testing.T) {
	putSources := []configReference{}
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == configReferencesTestPath:
			var edge configReferenceEdge
			if err := json.NewDecoder(r.Body).Decode(&edge); err != nil {
				t.Error(err)
			}
			putSources = append(putSources, edge.Source)
			writeJSON(w, http.StatusOK, map[string]any{"targets": len(edge.Targets)})
		case r.Method == http.MethodGet && r.URL.Path == "/api/config-reference-migration/runs":
			writeJSON(w, http.StatusOK, map[string]any{"runs": []any{}, "next_cursor": ""})
		default:
			t.Errorf("unexpected index request %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer index.Close()
	store := newMemStore()
	workflows := storeWorkflows(t, sampleConfig)
	s := &server{
		workflows: workflows, blobs: store, sqldbURL: index.URL, httpClient: index.Client(),
		sqldbTimeout: time.Second, maxBodyBytes: testMaxBodyBytes, logger: slog.New(slog.DiscardHandler), registryKey: "registry",
	}
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/internal/config-references/migrate", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Factory-Registry-Key", "registry")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer closeBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("migration = %d", resp.StatusCode)
	}
	if len(putSources) != 1 || putSources[0] != (configReference{Kind: configurationWorkflowKind, Name: sampleWorkflow, Version: "v1"}) {
		t.Fatalf("sources %+v", putSources)
	}
	if _, err = store.Get(t.Context(), "workflow-reference-coverage/sample/v1.json"); err != nil {
		t.Fatalf("coverage: %v", err)
	}
}

func TestReferenceMigrationPagesRetainedRunsAndReportsMissingEvidence(t *testing.T) {
	validTrace := "0123456789abcdef0123456789abcdef"
	missingTrace := "1123456789abcdef0123456789abcdef"
	putSources := []configReference{}
	pages := 0
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == configReferencesTestPath:
			var edge configReferenceEdge
			if err := json.NewDecoder(r.Body).Decode(&edge); err != nil {
				t.Error(err)
			}
			putSources = append(putSources, edge.Source)
			writeJSON(w, http.StatusOK, map[string]any{"targets": len(edge.Targets)})
		case r.Method == http.MethodGet && r.URL.Path == "/api/config-reference-migration/runs":
			pages++
			if r.URL.Query().Get("cursor") == "" {
				writeJSON(w, http.StatusOK, map[string]any{"runs": []map[string]string{{"trace_id": validTrace}, {"trace_id": missingTrace}}, "next_cursor": missingTrace})
			} else {
				writeJSON(w, http.StatusOK, map[string]any{"runs": []any{}, "next_cursor": ""})
			}
		case r.Method == http.MethodGet && r.URL.Path == "/api/config-versions":
			version := "v1"
			if r.URL.Query().Get("kind") == "skill" {
				version = "v2"
			} else if r.URL.Query().Get("kind") == "policy" {
				version = "v3"
			}
			writeJSON(w, http.StatusOK, map[string]any{"versions": []map[string]string{{"version": version}}})
		default:
			t.Errorf("unexpected index request %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer index.Close()
	store := newMemStore()
	metadata, err := json.Marshal(RunMetadata{
		Workflow: WorkflowVersion{Name: sampleWorkflow, Version: 1},
		Agents: map[string]any{"coder@v1": AgentSettings{
			TimeoutSeconds: 60, Skills: map[string]string{"git": "v2"}, PolicyVersions: map[string]string{"quality": "v3"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Put(t.Context(), "runs/"+validTrace+"/metadata.json", metadata, pipeline.Meta{}); err != nil {
		t.Fatal(err)
	}
	s := &server{
		workflows: storeWorkflows(t, sampleConfig), blobs: store, sqldbURL: index.URL, httpClient: index.Client(),
		sqldbTimeout: time.Second, maxBodyBytes: testMaxBodyBytes, logger: slog.New(slog.DiscardHandler),
	}
	result, err := s.migrateWorkflowReferences(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result["runs"] != 1 || pages != 2 {
		t.Fatalf("result %+v, pages %d", result, pages)
	}
	errorsFound, ok := result["errors"].([]string)
	if !ok || len(errorsFound) != 1 || !strings.Contains(errorsFound[0], missingTrace) {
		t.Fatalf("errors %+v", result["errors"])
	}
	if len(putSources) != 2 || putSources[1] != (configReference{Kind: "run", Name: validTrace, Version: "v1"}) {
		t.Fatalf("sources %+v", putSources)
	}
}

func TestAutomationReferenceMigrationRegistersSchedulesAndBindings(t *testing.T) {
	putSources := []configReference{}
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/config-versions":
			writeJSON(w, http.StatusOK, map[string]any{"versions": []map[string]string{{"version": "v1"}}})
		case r.Method == http.MethodPut && r.URL.Path == configReferencesTestPath:
			var edge configReferenceEdge
			if err := json.NewDecoder(r.Body).Decode(&edge); err != nil {
				t.Error(err)
			}
			putSources = append(putSources, edge.Source)
			writeJSON(w, http.StatusOK, map[string]any{"targets": 1})
		default:
			t.Errorf("unexpected index request %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer index.Close()
	s, scheduleStore, _, _ := newSchedulerTestHarness(t, time.Now(), index.URL)
	s.httpClient = index.Client()
	schedule := Schedule{ID: "nightly", Workflow: "ops/triage", WorkflowVersion: 1}
	scheduleRaw, err := json.Marshal(schedule)
	if err != nil {
		t.Fatal(err)
	}
	if err = scheduleStore.Put(t.Context(), scheduleObject(schedule.ID), scheduleRaw, pipeline.Meta{}); err != nil {
		t.Fatal(err)
	}
	intakeStore := newMemIntakeStore()
	binding := IntakeBinding{ID: "events", Workflow: "ops/triage", WorkflowVersion: 1}
	bindingRaw, err := json.Marshal(binding)
	if err != nil {
		t.Fatal(err)
	}
	if err = intakeStore.Put(t.Context(), bindingObject(binding.ID), bindingRaw, pipeline.Meta{}); err != nil {
		t.Fatal(err)
	}
	s.intake = newIntakeService(intakeStore, nil, nil, slog.New(slog.DiscardHandler), "factory", "github", "integration", testMaxBodyBytes, intakeSettings{TickInterval: time.Second, AckWait: time.Second, FetchBatchSize: 1, FetchMaxWait: time.Second})
	schedules, bindings, unavailable, errorsFound, err := s.migrateAutomationReferences(t.Context(), map[configReference]bool{})
	if err != nil {
		t.Fatal(err)
	}
	if schedules != 1 || bindings != 1 || len(unavailable) != 0 || len(errorsFound) != 0 {
		t.Fatalf("migration = %d %d %+v %+v", schedules, bindings, unavailable, errorsFound)
	}
	if len(putSources) != 2 || putSources[0].Kind != "schedule" || putSources[1].Kind != "binding" {
		t.Fatalf("sources %+v", putSources)
	}
}
