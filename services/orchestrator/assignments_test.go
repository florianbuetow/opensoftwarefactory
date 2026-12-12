package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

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
