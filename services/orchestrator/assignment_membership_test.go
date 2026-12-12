package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

import "opensoftwarefactory/orchestrator/pipeline"

const assignmentTraceID = "0123456789abcdef0123456789abcdef"

func TestAgentAssignmentIsBoundToRecordedWorkflowStep(t *testing.T) {
	const config = `workflows:
  - name: nested
    version: 1
    steps:
      - id: inner
        service: agent
        agent: nested-agent@v1
  - name: top
    version: 1
    steps:
      - id: write
        service: agent
        agent: writer@v2
      - id: chat
        service: interactive
        agent: lead@v1
        agents: [alternate@v3]
      - id: team
        service: team
        agent: lead@v1
        agents: [reviewer@v2]
      - id: child
        service: workflow
        workflow: nested@v1
      - id: choose-route
        service: agent
        agent: router@v1
      - id: route
        service: route
        depends_on: [choose-route]
        workflows: [routed@v1]
  - name: routed
    version: 1
    steps:
      - id: routed-work
        service: agent
        agent: routed-agent@v1
`
	workflows := storeWorkflows(t, config)
	store := newMemStore()
	trace := assignmentTraceID
	metadata, _ := json.Marshal(RunMetadata{Workflow: WorkflowVersion{Name: "top", Version: 1}, Workflows: []WorkflowVersion{{Name: "nested", Version: 1}}})
	if err := store.Put(context.Background(), pipeline.ArtifactID(pipeline.RunPrefix(trace), pipeline.MetadataFile), metadata, pipeline.Meta{}); err != nil {
		t.Fatal(err)
	}
	s := &server{workflows: workflows, blobs: store}
	for _, test := range []struct {
		step, agent string
		want        bool
	}{
		{step: "write", agent: "writer@v2", want: true},
		{step: "chat", agent: "alternate@v3", want: true},
		{step: "team", agent: "reviewer@v2", want: true},
		{step: "inner", agent: "nested-agent@v1", want: true},
		{step: "routed-work", agent: "routed-agent@v1", want: true},
		{step: "write", agent: "reviewer@v2", want: false},
		{step: "missing", agent: "writer@v2", want: false},
	} {
		workflow := "top@v1"
		if test.step == "inner" {
			workflow = "nested@v1"
		} else if test.step == "routed-work" {
			workflow = "routed@v1"
		}
		got, err := s.agentAssignedToStep(t.Context(), trace, workflow, test.step, test.agent)
		if err != nil || got != test.want {
			t.Errorf("%s %s = %v, %v; want %v", test.step, test.agent, got, err, test.want)
		}
	}
	for name, want := range map[string]string{"top": "top@v1", "nested": "nested@v1", "routed": "routed@v1", "missing": ""} {
		if got := s.recordedWorkflowRef(t.Context(), trace, name); got != want {
			t.Errorf("recorded workflow %s = %q, want %q", name, got, want)
		}
	}
	if got := s.recordedWorkflowRef(t.Context(), "missing", "top"); got != "" {
		t.Errorf("missing run workflow = %q", got)
	}
}

func TestAssignmentIssuanceRefusesAgentFromAnotherStep(t *testing.T) {
	const config = `workflows:
  - name: top
    version: 1
    steps:
      - id: write
        service: agent
        agent: writer@v1
      - id: review
        service: agent
        agent: reviewer@v1
`
	workflows := storeWorkflows(t, config)
	store := newMemStore()
	trace := assignmentTraceID
	metadata, _ := json.Marshal(RunMetadata{
		Workflow: WorkflowVersion{Name: "top", Version: 1},
		Agents: map[string]any{
			"writer@v1":   AgentSettings{TimeoutSeconds: 30, Tools: []string{}},
			"reviewer@v1": AgentSettings{TimeoutSeconds: 30, Tools: []string{}},
		},
	})
	if err := store.Put(context.Background(), pipeline.ArtifactID(pipeline.RunPrefix(trace), pipeline.MetadataFile), metadata, pipeline.Meta{}); err != nil {
		t.Fatal(err)
	}
	s := &server{gatewayKey: "secret", workflows: workflows, blobs: store}
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	issue := func(agent string) int {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/internal/assignment", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("X-Trace-Id", trace)
		req.Header.Set("X-Workflow-Ref", "top@v1")
		req.Header.Set("X-Step-Id", "write")
		req.Header.Set("X-Agent-Ref", agent)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Error(err)
		}
		return resp.StatusCode
	}
	if got := issue("reviewer@v1"); got != http.StatusForbidden {
		t.Fatalf("cross-step assignment = %d", got)
	}
	if got := issue("writer@v1"); got != http.StatusOK {
		t.Fatalf("assigned agent = %d", got)
	}
}
