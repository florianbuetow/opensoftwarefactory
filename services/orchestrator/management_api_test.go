package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

import "opensoftwarefactory/orchestrator/pipeline"

func TestValidateWorkflowDoesNotStoreIt(t *testing.T) {
	srv, _, _, workflows := newTestServer(t)
	valid := `{"steps":[{"id":"draft","service":"agent","agent":"writer@v1"}]}`
	code, body := call(t, http.MethodPost, srv.URL+"/api/workflows/candidate/validate", valid)
	if code != http.StatusOK || !strings.Contains(body, `"valid":true`) {
		t.Fatalf("valid = %d %s", code, body)
	}
	c, err := workflows.snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := c.find("candidate", 0); exists {
		t.Fatal("validation stored the candidate")
	}
	invalid := `{"steps":[{"id":"draft","service":"agent","agent":"writer"}]}`
	code, body = call(t, http.MethodPost, srv.URL+"/api/workflows/candidate/validate", invalid)
	if code != http.StatusUnprocessableEntity || !strings.Contains(body, `"valid":false`) {
		t.Fatalf("invalid = %d %s", code, body)
	}
}

func TestRerunUsesRecordedInputAndPinnedWorkflow(t *testing.T) {
	srv, runner, store, _ := newTestServer(t)
	var started struct {
		TraceID string `json:"trace_id"`
	}
	if code := send(t, http.MethodPost, srv.URL+"/api/workflows/sample/runs?version=1", testUser, "original", &started); code != http.StatusAccepted {
		t.Fatalf("start = %d", code)
	}
	var replay struct {
		TraceID     string `json:"trace_id"`
		ExecutionID string `json:"execution_id"`
	}
	if code := send(t, http.MethodPost, srv.URL+"/api/runs/"+started.TraceID+"/rerun", "factory-agent", `{}`, &replay); code != http.StatusAccepted {
		t.Fatalf("rerun = %d", code)
	}
	if replay.TraceID == started.TraceID || replay.ExecutionID == "" || len(runner.started) != 2 {
		t.Fatalf("replay %+v starts %d", replay, len(runner.started))
	}
	got := string(store.data[runner.started[1].Inputs[0].Artifact])
	if got != "original" || runner.started[1].Definition.Name != sampleWorkflow || runner.started[1].Definition.Version != 1 {
		t.Fatalf("replayed input %q definition %+v", got, runner.started[1].Definition)
	}
	var rec RunRecord
	if err := json.Unmarshal(store.data["runs/"+replay.TraceID+"/run.json"], &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Source != "runs/"+started.TraceID+"/input" || rec.TriggerKind != "rerun" || rec.StartedBy != "factory-agent" {
		t.Fatalf("record %+v", rec)
	}
}

func TestRerunResolvesWorkflowRenameWithoutRewritingRunEvidence(t *testing.T) {
	srv, runner, store, _ := newTestServer(t)
	var original struct {
		TraceID string `json:"trace_id"`
	}
	if code := send(t, http.MethodPost, srv.URL+"/api/workflows/sample/runs?version=1", testUser, "original", &original); code != http.StatusAccepted {
		t.Fatalf("start = %d", code)
	}
	if code := send(t, http.MethodPost, srv.URL+"/api/workflows/sample/rename", testUser, `{"name":"renamed"}`, nil); code != http.StatusOK {
		t.Fatalf("rename = %d", code)
	}
	var replay struct {
		TraceID string `json:"trace_id"`
	}
	if code := send(t, http.MethodPost, srv.URL+"/api/runs/"+original.TraceID+"/rerun", testUser, `{}`, &replay); code != http.StatusAccepted {
		t.Fatalf("rerun = %d", code)
	}
	if got := runner.started[len(runner.started)-1].Definition.Name; got != "renamed" {
		t.Fatalf("replayed workflow %q", got)
	}
	var originalMetadata RunMetadata
	if err := json.Unmarshal(store.data["runs/"+original.TraceID+"/metadata.json"], &originalMetadata); err != nil {
		t.Fatal(err)
	}
	if originalMetadata.Workflow.Name != "sample" {
		t.Fatalf("historical evidence rewritten: %+v", originalMetadata.Workflow)
	}
}

func TestBacktestRequiresAndUsesResolvedRepositoryEvidence(t *testing.T) {
	config := `workflows:
  - name: repo
    version: 1
    steps:
      - id: checkout
        service: devpod
        repository: example-repo
        source_branch: main
        work_branch: test-{trace_id}
`
	srv, runner, store, _ := serverWith(t, config, nil)
	var original struct {
		TraceID string `json:"trace_id"`
	}
	if code := send(t, http.MethodPost, srv.URL+"/api/workflows/repo/runs?version=1", testUser, "task", &original); code != http.StatusAccepted {
		t.Fatalf("start = %d", code)
	}
	if code, _ := call(t, http.MethodPost, srv.URL+"/api/runs/"+original.TraceID+"/backtest", `{}`); code != http.StatusConflict {
		t.Fatalf("backtest without resolved evidence = %d", code)
	}
	metadataID := "runs/" + original.TraceID + "/metadata.json"
	var metadata map[string]any
	if err := json.Unmarshal(store.data[metadataID], &metadata); err != nil {
		t.Fatal(err)
	}
	metadata["dev_pod"] = pipeline.DevPod{Repository: "example-repo", SourceBranch: "main", SourceCommit: "abcdef1"}
	raw, _ := json.Marshal(metadata)
	store.data[metadataID] = raw
	var replay struct {
		TraceID string `json:"trace_id"`
	}
	if code := send(t, http.MethodPost, srv.URL+"/api/runs/"+original.TraceID+"/backtest", testUser, `{}`, &replay); code != http.StatusAccepted {
		t.Fatalf("backtest = %d", code)
	}
	got := runner.started[len(runner.started)-1].DevPodOverride
	if got == nil || got.Repository != "example-repo" || got.SourceBranch != "main" || got.SourceCommit != "abcdef1" {
		t.Fatalf("override %+v", got)
	}
	if code, _ := call(t, http.MethodPost, srv.URL+"/api/runs/"+original.TraceID+"/backtest", `{"commit":"deadbee"}`); code != http.StatusBadRequest {
		t.Fatalf("backtest override = %d", code)
	}
}

func TestRerunUsesRecordedPolicyVersionAfterLatestChanges(t *testing.T) {
	latest := "v1"
	requestedExact := false
	registryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agents/writer/v1":
			writeManagementTestResponse(t, w, `{"files":{"agent.json":{"models":["model"],"tools":[],"timeout_seconds":60},"systemprompt.md":"{{policy::quality}}"}}`)
		case "/policies/quality/latest":
			writeManagementTestResponse(t, w, `{"version":"`+latest+`","files":{"policy.md":"current"}}`)
		case "/policies/quality/v1":
			requestedExact = true
			writeManagementTestResponse(t, w, `{"version":"v1","files":{"policy.md":"original"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer registryServer.Close()
	registry := agentRegistry{client: registryServer.Client(), base: registryServer.URL, skillBase: registryServer.URL, policyBase: registryServer.URL}
	const config = `workflows:
  - name: policy-run
    version: 1
    steps:
      - id: write
        service: agent
        agent: writer@v1
`
	workflows := storeWorkflows(t, config)
	runner, store := &fakeRunner{}, newMemStore()
	s := &server{
		workflows: workflows, blobs: store, runner: runner, agents: registry.settings, agentsWithPolicies: registry.settingsWithPolicyVersions,
		logger: slog.New(slog.DiscardHandler), maxBodyBytes: testMaxBodyBytes, metadataSchemaVersion: testMetadataSchemaVersion,
		sqldbTimeout: time.Second, registryTimeout: time.Second, limits: testOperationalLimits(), commsConfig: testTeamCommsSettings(),
	}
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	var original struct {
		TraceID string `json:"trace_id"`
	}
	if code := send(t, http.MethodPost, srv.URL+"/api/workflows/policy-run/runs?version=1", testUser, "task", &original); code != http.StatusAccepted {
		t.Fatalf("start = %d", code)
	}
	latest = "v2"
	var replay struct {
		TraceID string `json:"trace_id"`
	}
	if code := send(t, http.MethodPost, srv.URL+"/api/runs/"+original.TraceID+"/rerun", testUser, `{}`, &replay); code != http.StatusAccepted {
		t.Fatalf("rerun = %d", code)
	}
	if !requestedExact {
		t.Fatal("rerun did not verify the exact recorded policy version")
	}
	var metadata RunMetadata
	if err := json.Unmarshal(store.data["runs/"+replay.TraceID+"/metadata.json"], &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata.Policies["quality"] != "v1" {
		t.Fatalf("replay policies %v", metadata.Policies)
	}
}

func TestListRunsUsesTheIndexAndFiltersVersion(t *testing.T) {
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/runs" || r.URL.Query().Get("workflow") != "demo" || r.URL.Query().Get("version") != "2" || r.URL.Query().Get("status") != runStatusCompleted || r.URL.Query().Get("limit") != "10" || r.URL.Query().Get("started_after") != "2026-01-01T00:00:00Z" || r.URL.Query().Get("started_before") != "2026-02-01T00:00:00Z" {
			t.Errorf("query %s", r.URL.String())
		}
		writeManagementTestResponse(t, w, `{"runs":[{"trace_id":"two","workflow_version":2}]}`)
	}))
	defer index.Close()
	s := &server{sqldbURL: index.URL, httpClient: http.DefaultClient, maxBodyBytes: testMaxBodyBytes, logger: slog.New(slog.DiscardHandler), sqldbTimeout: time.Second}
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	code, body := call(t, http.MethodGet, srv.URL+"/api/runs?workflow=demo&version=2&status="+runStatusCompleted+"&limit=10&started_after=2026-01-01T00:00:00Z&started_before=2026-02-01T00:00:00Z", "")
	if code != http.StatusOK || !strings.Contains(body, `"two"`) {
		t.Fatalf("list = %d %s", code, body)
	}
	if code, _ = call(t, http.MethodGet, srv.URL+"/api/runs?version=bad", ""); code != http.StatusBadRequest {
		t.Fatalf("invalid version = %d", code)
	}
}

func TestRunGetIncludesRecordAndPinnedMetadata(t *testing.T) {
	srv, _, _, _ := newTestServer(t)
	var started struct {
		TraceID string `json:"trace_id"`
	}
	if code := send(t, http.MethodPost, srv.URL+"/api/workflows/sample/runs", testUser, "task", &started); code != http.StatusAccepted {
		t.Fatalf("start = %d", code)
	}
	var detail map[string]any
	if code := send(t, http.MethodGet, srv.URL+"/api/runs/"+started.TraceID, "", "", &detail); code != http.StatusOK {
		t.Fatalf("get = %d", code)
	}
	if detail["run"] == nil || detail["metadata"] == nil || detail["status"] != runStatusCompleted {
		t.Fatalf("detail %+v", detail)
	}
}

func TestRunStartFailsBeforePersistenceWhenReferenceIndexFails(t *testing.T) {
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "index unavailable", http.StatusServiceUnavailable)
	}))
	defer index.Close()
	workflows := storeWorkflows(t, sampleConfig)
	runner, store := &fakeRunner{}, newMemStore()
	s := &server{
		workflows: workflows, blobs: store, runner: runner, sqldbURL: index.URL, httpClient: index.Client(),
		logger: slog.New(slog.DiscardHandler), maxBodyBytes: testMaxBodyBytes, metadataSchemaVersion: testMetadataSchemaVersion,
		sqldbTimeout: time.Second, registryTimeout: time.Second, limits: testOperationalLimits(), commsConfig: testTeamCommsSettings(),
	}
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	code, _ := call(t, http.MethodPost, srv.URL+"/api/workflows/sample/runs", "task")
	if code != http.StatusBadGateway {
		t.Fatalf("start = %d", code)
	}
	if len(runner.started) != 0 || len(store.data) != 0 {
		t.Fatalf("partial run: starts=%d objects=%v", len(runner.started), store.data)
	}
}

func TestFactoryRunDeleteRefusesActiveAndEvaluationRetainedRuns(t *testing.T) {
	retentionCalls := 0
	evaluation := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		retentionCalls++
		trace := strings.TrimPrefix(r.URL.Path, "/api/run-retention/")
		writeManagementTestResponse(t, w, `{"trace_id":"`+trace+`","retained":true,"evaluation_sets":[{"id":"set-1","name":"Regression"}]}`)
	}))
	defer evaluation.Close()
	trace := assignmentTraceID
	runner, store := &fakeRunner{statusOverride: &RunStatus{Status: "Running"}}, newMemStore()
	s := &server{
		blobs: store, runner: runner, evaluationURL: evaluation.URL, httpClient: evaluation.Client(), gatewayKey: "gateway",
		assignments: map[string]workerAssignment{"caller": {Settings: AgentSettings{Tools: []string{"factory/run_delete"}}}},
		logger:      slog.New(slog.DiscardHandler), maxBodyBytes: testMaxBodyBytes, registryTimeout: time.Second,
	}
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	remove := func() (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, srv.URL+"/api/runs/"+trace, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Factory-Caller", "caller")
		req.Header.Set("X-Factory-Gateway-Key", "gateway")
		req.Header.Set("X-Factory-Tool", "factory/run_delete")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer closeBody(t, resp)
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(body)
	}
	if code, _ := remove(); code != http.StatusConflict || retentionCalls != 0 {
		t.Fatalf("active delete = %d, retention calls %d", code, retentionCalls)
	}
	runner.statusOverride.Status = "Completed"
	if code, body := remove(); code != http.StatusConflict || !strings.Contains(body, "set-1") || len(runner.removed) != 0 {
		t.Fatalf("retained delete = %d %s, removed %v", code, body, runner.removed)
	}
}

func TestRunRetentionFailsClosedOnInvalidEvaluationAnswers(t *testing.T) {
	trace := assignmentTraceID
	for name, handler := range map[string]http.HandlerFunc{
		"refused": func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusServiceUnavailable) },
		"malformed": func(w http.ResponseWriter, _ *http.Request) {
			writeManagementTestResponse(t, w, `{`)
		},
		"wrong trace": func(w http.ResponseWriter, _ *http.Request) {
			writeManagementTestResponse(t, w, `{"trace_id":"other","retained":false,"evaluation_sets":[]}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			evaluation := httptest.NewServer(handler)
			defer evaluation.Close()
			s := &server{evaluationURL: evaluation.URL, httpClient: evaluation.Client(), registryTimeout: time.Second, maxBodyBytes: testMaxBodyBytes}
			if _, err := s.runRetention(t.Context(), trace); err == nil {
				t.Fatal("invalid retention answer accepted")
			}
		})
	}
	if _, err := (&server{}).runRetention(t.Context(), trace); err == nil {
		t.Fatal("missing retention service accepted")
	}
}

func TestConfigurationReferenceAPIHandlesGroupedNames(t *testing.T) {
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/config-dependents" || r.URL.Query().Get("kind") != "skill" || r.URL.Query().Get("name") != "group/git" || r.URL.Query().Get("version") != "v2" {
			t.Errorf("dependent query %s", r.URL.String())
		}
		writeManagementTestResponse(t, w, `{"references":[{"source":{"kind":"agent","name":"coder","version":"v1"}}]}`)
	}))
	defer index.Close()
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agents/group/coder/v2/dependencies" || r.Header.Get("X-Factory-Registry-Key") != "registry" {
			t.Errorf("registry request %s", r.URL.Path)
		}
		writeManagementTestResponse(t, w, `{"references":[{"kind":"skill","name":"git","version":"v1"}]}`)
	}))
	defer registry.Close()
	workflows := storeWorkflows(t, sampleConfig)
	s := &server{workflows: workflows, sqldbURL: index.URL, httpClient: index.Client(), registryURLs: map[string]string{"agent": registry.URL}, registryKey: "registry", maxBodyBytes: testMaxBodyBytes, logger: slog.New(slog.DiscardHandler), limits: testOperationalLimits()}
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	code, body := call(t, http.MethodGet, srv.URL+"/api/configuration/skill/group/git/versions/v2/dependents", "")
	if code != http.StatusOK || !strings.Contains(body, `"coder"`) {
		t.Fatalf("dependents = %d %s", code, body)
	}
	code, body = call(t, http.MethodGet, srv.URL+"/api/configuration/workflow/sample/versions/v1/dependencies", "")
	if code != http.StatusOK || !strings.Contains(body, `"references"`) {
		t.Fatalf("workflow dependencies = %d %s", code, body)
	}
	code, body = call(t, http.MethodGet, srv.URL+"/api/configuration/agent/group/coder/versions/v2/dependencies", "")
	if code != http.StatusOK || !strings.Contains(body, `"git"`) {
		t.Fatalf("agent dependencies = %d %s", code, body)
	}
	for _, path := range []string{
		"/api/configuration/skill/git/versions/v1/dependencies",
		"/api/configuration/nope/x/versions/v1/dependencies",
		"/api/configuration/agent/malformed",
	} {
		code, _ = call(t, http.MethodGet, srv.URL+path, "")
		if path == "/api/configuration/skill/git/versions/v1/dependencies" && code != http.StatusOK {
			t.Errorf("%s = %d", path, code)
		}
		if path != "/api/configuration/skill/git/versions/v1/dependencies" && code < http.StatusBadRequest {
			t.Errorf("%s = %d", path, code)
		}
	}
}

func TestWorkflowDeleteRefusesRetainedRunReference(t *testing.T) {
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/config-retirements/prepare" {
			t.Errorf("retirement request %s %s", r.Method, r.URL.String())
		}
		w.WriteHeader(http.StatusConflict)
		writeManagementTestResponse(t, w, `{"error":"configuration version has dependents"}`)
	}))
	defer index.Close()
	workflows := storeWorkflows(t, sampleConfig)
	store := newMemStore()
	if err := store.Put(t.Context(), "workflow-reference-coverage/sample/v1.json", []byte(`{"complete":true}`), pipeline.Meta{}); err != nil {
		t.Fatal(err)
	}
	s := &server{
		workflows: workflows, blobs: store, sqldbURL: index.URL, httpClient: index.Client(), sqldbTimeout: time.Second,
		maxBodyBytes: testMaxBodyBytes, logger: slog.New(slog.DiscardHandler), limits: testOperationalLimits(),
	}
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	code, body := call(t, http.MethodDelete, srv.URL+"/api/workflows/"+sampleWorkflow, "")
	if code != http.StatusConflict || !strings.Contains(body, "cannot be retired") {
		t.Fatalf("delete = %d %s", code, body)
	}
	c, err := workflows.snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := c.find(sampleWorkflow, 1); !exists {
		t.Fatal("retained workflow was deleted")
	}
}

func writeManagementTestResponse(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := io.WriteString(w, body); err != nil {
		t.Error(err)
	}
}

func TestCandidatePinsOnlyUnchangedAgentReferences(t *testing.T) {
	t.Setenv("FACTORY_REGISTRY_KEY", "test-registry")
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Factory-Registry-Key") != "test-registry" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/agents/test/reader/v1", "/agents/test/reader/v2":
			writeManagementTestResponse(t, w, `{"files":{"systemprompt.md":"{{policy::test/review}}","agent.json":{"models":["fixture"],"timeout_seconds":60}}}`)
		case "/policies/test/review/v1":
			writeManagementTestResponse(t, w, `{"version":"v1"}`)
		case "/policies/test/review/latest":
			writeManagementTestResponse(t, w, `{"version":"v2"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer registry.Close()
	resolver := agentRegistry{client: registry.Client(), base: registry.URL, policyBase: registry.URL}
	original := "test/reader@v1"
	changed := "test/reader@v2"
	pins := &replayPolicyPins{Candidate: true, OriginalAgents: map[string]AgentSettings{original: {PolicyVersions: map[string]string{"test/review": "v1"}}}}
	for ref, want := range map[string]string{original: "v1", changed: "v2"} {
		settings, err := resolver.settingsWithPolicyVersions(t.Context(), ref, pins)
		if err != nil || settings.PolicyVersions["test/review"] != want {
			t.Fatalf("%s resolved %v: %v", ref, settings.PolicyVersions, err)
		}
	}
	pins.Candidate = false
	if _, err := resolver.settingsWithPolicyVersions(t.Context(), changed, pins); err == nil {
		t.Fatal("missing policy evidence allowed on exact replay")
	}
}
