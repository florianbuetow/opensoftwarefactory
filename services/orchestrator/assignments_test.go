package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

import "opensoftwarefactory/orchestrator/pipeline"

func TestAssignmentIsolationAndRevocation(t *testing.T) {
	const trace = "01900000000070008000000000000001"
	const ref = "test/reader@v1"
	store := newMemStore()
	store.data["runs/"+trace+"/metadata.json"] = []byte(`{"workflow":{"name":"test/check","version":1},"agents":{"test/reader@v1":{"timeout_seconds":600,"tools":["factory/skill_get"]}}}`)
	s := &server{blobs: store, gatewayKey: "gateway", workflows: storeWorkflows(t, `workflows:
  - name: test/check
    version: 1
    steps:
      - id: read
        service: agent
        agent: test/reader@v1
`)}
	mux := http.NewServeMux()
	s.registerAssignments(mux)
	callAssignment := func(method, key, token string, change map[string]string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/internal/assignment", http.NoBody)
		for k, v := range map[string]string{"Authorization": "Bearer " + key, "X-Factory-Assignment": token, "X-Agent-Ref": ref, "X-Workflow-Ref": "test/check@v1", "X-Trace-Id": trace, "X-Execution-Id": "exec", "X-Step-Id": "read", "X-Activity-Id": "1", "X-Activity-Attempt": "1"} {
			r.Header.Set(k, v)
		}
		for k, v := range change {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %v returned %d, want %d", method, change, w.Code, want)
		}
		return w
	}
	callAssignment("POST", "worker", "", nil, 403)
	issued := callAssignment("POST", "gateway", "", nil, 200)
	token := issued.Header().Get("X-Factory-Assignment")
	if len(token) != 64 {
		t.Fatal("missing opaque capability")
	}
	var got workerAssignment
	if err := json.Unmarshal(callAssignment("GET", "gateway", token, nil, 200).Body.Bytes(), &got); err != nil || len(got.Settings.Tools) != 1 || got.Settings.Tools[0] != "factory/skill_get" {
		t.Fatalf("grants = %v, %v", got.Settings.Tools, err)
	}
	for k, v := range map[string]string{"X-Trace-Id": "01900000000070008000000000000002", "X-Workflow-Ref": "test/other@v1", "X-Agent-Ref": "test/other@v1", "X-Step-Id": "write", "X-Execution-Id": "other", "X-Activity-Id": "2", "X-Activity-Attempt": "2"} {
		callAssignment("GET", "gateway", token, map[string]string{k: v}, 403)
	}
	callAssignment("DELETE", "gateway", token, nil, 204)
	callAssignment("GET", "gateway", token, nil, 403)
}

func TestAssignmentBindsOnlyExactScopedWorkspaceManifest(t *testing.T) {
	const trace = "01900000000070008000000000000001"
	const manifestRef = "runs/" + trace + "/workspaces/read-1.json"
	store := newMemStore()
	store.data[manifestRef] = []byte(`{"schema_version":1,"trace_id":"` + trace + `","creator":"orchestrator","execution":"root","step":"read","member":"reader","pods":[{"alias":"web","pod_id":"physical-web","access":"write","checkouts":[{"alias":"ui"},{"alias":"lib","read_only":true}]},{"alias":"api","pod_id":"physical-api","access":"read","checkouts":[{"alias":"default"}]}]}`)
	s := &server{blobs: store}
	r := httptest.NewRequest(http.MethodPost, "/internal/assignment", http.NoBody)
	identity := workerAssignment{Trace: trace, Execution: "root", Step: "read", Member: "reader", ManifestRef: manifestRef}
	if err := s.bindAssignmentManifest(r, &identity); err != nil {
		t.Fatal(err)
	}
	if len(identity.Pods) != 2 || identity.Pods[0].PodID != "physical-web" || !identity.Pods[0].Checkouts[1].ReadOnly || identity.Pod != "" {
		t.Fatalf("bound workspaces = %#v", identity.Pods)
	}
	legacy := workerAssignment{Trace: trace, Execution: "root", Step: "read", Pod: "physical-legacy"}
	if err := s.bindAssignmentManifest(r, &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Pod != "physical-legacy" || len(legacy.Pods) != 0 {
		t.Fatalf("legacy pod binding = (%q, %#v)", legacy.Pod, legacy.Pods)
	}
	for _, changed := range []workerAssignment{
		{Trace: trace, Execution: "other", Step: "read", Member: "reader", ManifestRef: manifestRef},
		{Trace: trace, Execution: "root", Step: "other", Member: "reader", ManifestRef: manifestRef},
		{Trace: trace, Execution: "root", Step: "read", Member: "other", ManifestRef: manifestRef},
		{Trace: trace, Execution: "root", Step: "read", Member: "reader", ManifestRef: "runs/another/workspaces/read-1.json"},
	} {
		if err := s.bindAssignmentManifest(r, &changed); err == nil {
			t.Fatalf("cross-scope manifest accepted: %#v", changed)
		}
	}
}

func TestAssignmentScopeRejectsRawPodAndMemberHeaderExpansion(t *testing.T) {
	const trace = "01900000000070008000000000000001"
	store := newMemStore()
	s := &server{blobs: store, workflows: storeWorkflows(t, `workflows:
  - name: test/check
    version: 1
    steps:
      - id: pod
        service: devpod
      - id: read
        service: agent
        agent: test/reader@v1
        depends_on: [pod]
      - id: unrelated
        service: agent
        agent: test/reader@v1
`)}
	r := httptest.NewRequest(http.MethodPost, "/internal/assignment", http.NoBody)
	allowed := workerAssignment{Trace: trace, Workflow: "test/check@v1", Step: "read", Pod: "physical-pod"}
	if err := s.validateAssignmentScope(r, &allowed, "physical-pod"); err != nil {
		t.Fatal(err)
	}
	for _, forged := range []workerAssignment{
		{Trace: trace, Workflow: "test/check@v1", Step: "read", Pod: "other-pod"},
		{Trace: trace, Workflow: "test/check@v1", Step: "unrelated", Pod: "physical-pod"},
		{Trace: trace, Workflow: "test/check@v1", Step: "read", Member: "reader"},
	} {
		if err := s.validateAssignmentScope(r, &forged, "physical-pod"); err == nil {
			t.Fatalf("forged assignment accepted: %#v", forged)
		}
	}

	teamPath := "teams/" + trace + "/crew"
	store.data[teamPath+"/team.json"] = []byte(`{"trace_id":"` + trace + `","step_id":"crew","members":[{"name":"reader","kind":"agent","ref":"test/reader@v1"},{"name":"other","kind":"agent","ref":"test/other@v1"}]}`)
	team := workerAssignment{Trace: trace, Workflow: "test/check@v1", Execution: "root", Step: "crew", Workspace: teamPath, Member: "reader", Agent: "test/reader@v1"}
	if err := s.validateAssignmentScope(r, &team, ""); err != nil {
		t.Fatal(err)
	}
	team.Agent = "test/other@v1"
	if err := s.validateAssignmentScope(r, &team, ""); err == nil {
		t.Fatal("an agent borrowed another team member identity")
	}
}

func TestAssignmentScopeUsesActualWaitingSessionIdentity(t *testing.T) {
	const trace = "01900000000070008000000000000001"
	workspace := "user-sessions/" + trace + "/talk"
	runner := &fakeRunner{sessions: []WaitingSession{{TraceID: trace, PendingSession: pipeline.PendingSession{
		Step: "talk", Session: workspace, Agent: "test/main@v1", Agents: []string{"test/main@v1", "test/reviewer@v1"}, ExecutionID: "root",
	}}}}
	s := &server{runner: runner}
	r := httptest.NewRequest(http.MethodPost, "/internal/assignment", http.NoBody)
	identity := workerAssignment{Trace: trace, Execution: "root", Step: "talk", Workspace: workspace, Agent: "test/reviewer@v1"}
	if err := s.validateAssignmentScope(r, &identity, ""); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*workerAssignment){
		func(a *workerAssignment) { a.Execution = "other" }, func(a *workerAssignment) { a.Step = "other" },
		func(a *workerAssignment) { a.Workspace += "/other" }, func(a *workerAssignment) { a.Agent = "test/stranger@v1" },
	} {
		forged := identity
		change(&forged)
		if err := s.validateAssignmentScope(r, &forged, ""); err == nil {
			t.Fatalf("forged session assignment accepted: %#v", forged)
		}
	}
}
