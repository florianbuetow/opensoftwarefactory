package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAssignmentIssuanceFailsClosedForMissingAndFinishedEvidence(t *testing.T) {
	trace := assignmentTraceID
	store := newMemStore()
	workflows := storeWorkflows(t, `workflows:
  - name: test/check
    version: 1
    steps:
      - id: read
        service: agent
        agent: reader@v1
`)
	s := &server{blobs: store, workflows: workflows, gatewayKey: "gateway"}
	mux := http.NewServeMux()
	s.registerAssignments(mux)
	issue := func(traceID, workflow string) int {
		req := httptest.NewRequest(http.MethodPost, "/internal/assignment", http.NoBody)
		for key, value := range map[string]string{
			"Authorization": "Bearer gateway", "X-Trace-Id": traceID, "X-Workflow-Ref": workflow,
			"X-Step-Id": "read", "X-Agent-Ref": "reader@v1",
		} {
			req.Header.Set(key, value)
		}
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, req)
		return recorder.Code
	}
	if got := issue(trace, ""); got != http.StatusForbidden {
		t.Fatalf("missing workflow = %d", got)
	}
	if got := issue(trace, "test/check@v1"); got != http.StatusNotFound {
		t.Fatalf("missing metadata = %d", got)
	}
	store.data["runs/"+trace+"/metadata.json"] = []byte(`{"workflow":{"name":"test/check","version":1},"finished":"2026-01-01T00:00:00Z","agents":{"reader@v1":{"timeout_seconds":60}}}`)
	if got := issue(trace, "test/check@v1"); got != http.StatusForbidden {
		t.Fatalf("finished run = %d", got)
	}
	store.data["runs/"+trace+"/metadata.json"] = []byte(`{"workflow":{"name":"test/check","version":1},"agents":{"reader@v1":{"timeout_seconds":0}}}`)
	if got := issue(trace, "test/check@v1"); got != http.StatusForbidden {
		t.Fatalf("zero timeout = %d", got)
	}
}
