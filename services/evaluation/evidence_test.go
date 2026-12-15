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

func TestExecutionEvidenceEndpointsAreKeyedScopedAndBounded(t *testing.T) {
	fixture, blob, orch := newFixture(t)
	executionID := "exec-a"
	prefix := "runs/" + runA + "/step"
	fixture.mu.Lock()
	fixture.objects["workflow-executions/"+executionID+".json"] = []byte(`{"schema_version":1,"execution_id":"` + executionID + `","trace_id":"` + runA + `","workflow":"feature","workflow_version":1,"artifact_prefix":"` + prefix + `","started_at":"2026-01-01T00:00:00Z","status":"completed"}`)
	fixture.objects[prefix+"/result.md"] = []byte("result")
	fixture.objects["runs/"+runA+"/run.json"] = []byte(`{"trace_id":"` + runA + `","execution_id":"` + executionID + `","input_artifact":"runs/` + runA + `/input"}`)
	fixture.mu.Unlock()
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case testMeasurementsPath:
			if r.URL.Query().Get("trace_id") != runA || r.URL.Query().Get("limit") != "25" {
				t.Fatalf("measurement query = %s", r.URL.RawQuery)
			}
			if r.URL.Query().Get("cursor") == "empty" {
				writeJSON(w, http.StatusOK, map[string]any{"measurements": []Measurement{}, "next_cursor": ""})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"measurements": []Measurement{
					{SchemaVersion: 1, ID: "span-1", Kind: kindExecution, TraceID: runA, ExecutionID: executionID, OccurredAt: time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC), ArtifactID: prefix + "/result.md", Status: statusReported},
					{SchemaVersion: 1, ID: "span-other", Kind: kindExecution, TraceID: runA, ExecutionID: "other", OccurredAt: time.Date(2026, 1, 1, 0, 0, 2, 0, time.UTC), Status: statusReported},
				},
				"next_cursor": "page-2",
			})
		case "/api/runs":
			if r.URL.Query().Get("workflow") != "feature" || r.URL.Query().Get("version") != "1" || r.URL.Query().Get("status") != "Completed" {
				t.Fatalf("run query = %s", r.URL.RawQuery)
			}
			writeJSON(w, http.StatusOK, map[string]any{"runs": []map[string]string{{"trace_id": runA}}, "next_cursor": ""})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(index.Close)
	settings := testServiceSettings()
	s := &service{
		blobs: blob.URL, orchestrator: orch.URL, sqldb: index.URL, http: http.DefaultClient,
		log: slog.New(slog.NewJSONHandler(io.Discard, nil)), settings: settings,
	}
	srv := httptest.NewServer(s.routes())
	t.Cleanup(srv.Close)

	code, body := request(t, http.MethodGet, srv.URL+"/api/evidence?trace_id="+runA+"&execution_id="+executionID+"&limit=25", "")
	var evidence struct {
		SourceStatus  string              `json:"source_status"`
		NextCursor    string              `json:"next_cursor"`
		Spans         []Measurement       `json:"spans"`
		Artifacts     []map[string]string `json:"artifacts"`
		QueryComplete bool                `json:"query_complete"`
	}
	if err := json.Unmarshal(body, &evidence); code != http.StatusOK || err != nil {
		t.Fatalf("evidence = %d %s (%v)", code, body, err)
	}
	if len(evidence.Spans) != 1 || len(evidence.Artifacts) != 1 || evidence.SourceStatus != "partial" || evidence.QueryComplete || evidence.NextCursor != "page-2" {
		t.Fatalf("evidence = %+v", evidence)
	}
	code, body = request(t, http.MethodGet, srv.URL+"/api/evidence?trace_id="+runA+"&execution_id="+executionID+"&cursor=empty&limit=25", "")
	if code != http.StatusOK || !strings.Contains(string(body), `"source_status":"unknown"`) || !strings.Contains(string(body), `"query_complete":true`) {
		t.Fatalf("empty evidence = %d %s", code, body)
	}

	code, body = request(t, http.MethodGet, srv.URL+"/api/evidence/artifact?trace_id="+runA+"&execution_id="+executionID+"&artifact_id="+prefix+"/result.md", "")
	if code != http.StatusOK || !strings.Contains(string(body), `"content":"result"`) {
		t.Fatalf("artifact = %d %s", code, body)
	}
	code, body = request(t, http.MethodGet, srv.URL+"/api/evidence/traces?workflow=feature&workflow_version=1", "")
	if code != http.StatusOK || !strings.Contains(string(body), `"execution_id":"exec-a"`) || !strings.Contains(string(body), `"input_artifact_id":"runs/`+runA+`/input"`) {
		t.Fatalf("traces = %d %s", code, body)
	}
}

func TestExecutionEvidenceHydratesTextAndMissingFromBlobstoreBatch(t *testing.T) {
	fixture, blob, orch := newFixture(t)
	executionID := "exec-a"
	prefix := "runs/" + runA + "/step"
	textVal := "detailed judge rationale"
	fixture.mu.Lock()
	fixture.objects["workflow-executions/"+executionID+".json"] = []byte(`{"schema_version":1,"execution_id":"` + executionID + `","trace_id":"` + runA + `","workflow":"feature","workflow_version":1,"artifact_prefix":"` + prefix + `","started_at":"2026-01-01T00:00:00Z","status":"completed"}`)
	fixture.objects[measurementObject(kindJudge, "m-text")], _ = json.Marshal(Measurement{
		SchemaVersion: 1, ID: "m-text", Kind: kindJudge, TraceID: runA, ExecutionID: executionID,
		TextValue: &textVal, Status: statusDerived, Missing: []string{},
	})
	fixture.objects[measurementObject(kindJudge, "m-missing")], _ = json.Marshal(Measurement{
		SchemaVersion: 1, ID: "m-missing", Kind: kindJudge, TraceID: runA, ExecutionID: executionID,
		Status: statusMissing, Missing: []string{"/score/field missing"},
	})
	fixture.mu.Unlock()

	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != testMeasurementsPath {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"measurements": []map[string]any{
				{"id": "m-text", "kind": kindJudge, "trace_id": runA, "execution_id": executionID, "occurred_at": "2026-01-01T00:00:01Z", "status": statusDerived, "has_text": true},
				{"id": "m-missing", "kind": kindJudge, "trace_id": runA, "execution_id": executionID, "occurred_at": "2026-01-01T00:00:02Z", "status": statusMissing, "has_text": false},
				{"id": "m-plain", "kind": kindExecution, "trace_id": runA, "execution_id": executionID, "occurred_at": "2026-01-01T00:00:03Z", "status": statusReported, "has_text": false},
			},
			"next_cursor": "",
		})
	}))
	t.Cleanup(index.Close)

	s := &service{
		blobs: blob.URL, orchestrator: orch.URL, sqldb: index.URL, http: http.DefaultClient,
		log: slog.New(slog.NewJSONHandler(io.Discard, nil)), settings: testServiceSettings(),
	}
	srv := httptest.NewServer(s.routes())
	t.Cleanup(srv.Close)

	code, body := request(t, http.MethodGet, srv.URL+"/api/evidence?trace_id="+runA+"&execution_id="+executionID+"&limit=25", "")
	if code != http.StatusOK {
		t.Fatalf("evidence = %d %s", code, body)
	}
	var evidence struct {
		Spans []Measurement `json:"spans"`
	}
	if err := json.Unmarshal(body, &evidence); err != nil {
		t.Fatalf("decode evidence: %v", err)
	}
	if len(evidence.Spans) != 3 {
		t.Fatalf("spans = %d, want 3", len(evidence.Spans))
	}
	if evidence.Spans[0].TextValue == nil || *evidence.Spans[0].TextValue != textVal {
		t.Fatalf("span[0].TextValue = %v, want %q", evidence.Spans[0].TextValue, textVal)
	}
	if len(evidence.Spans[1].Missing) != 1 || evidence.Spans[1].Missing[0] != "/score/field missing" {
		t.Fatalf("span[1].Missing = %v, want [/score/field missing]", evidence.Spans[1].Missing)
	}
	if evidence.Spans[2].TextValue != nil {
		t.Fatalf("span[2].TextValue = %v, want nil", evidence.Spans[2].TextValue)
	}
}

func TestExecutionEvidenceRejectsInvalidAndCrossScopeRequests(t *testing.T) {
	fixture, blob, orch := newFixture(t)
	fixture.mu.Lock()
	fixture.objects["workflow-executions/exec-a.json"] = []byte(`{"schema_version":1,"execution_id":"exec-a","trace_id":"` + runA + `","workflow":"feature","workflow_version":1,"artifact_prefix":"runs/` + runA + `/step","started_at":"2026-01-01T00:00:00Z","status":"completed"}`)
	fixture.mu.Unlock()
	settings := testServiceSettings()
	s := &service{
		blobs: blob.URL, orchestrator: orch.URL, sqldb: "", http: http.DefaultClient,
		log: slog.New(slog.NewJSONHandler(io.Discard, nil)), settings: settings,
	}
	srv := httptest.NewServer(s.routes())
	t.Cleanup(srv.Close)
	for _, test := range []struct {
		path string
		code int
	}{
		{"/api/evidence?trace_id=" + runA + "&execution_id=../other&limit=1", http.StatusBadRequest},
		{"/api/evidence/artifact?trace_id=" + runA + "&execution_id=exec-a&artifact_id=runs/" + runA + "/step/../other", http.StatusBadRequest},
		{"/api/evidence?trace_id=bad&execution_id=exec-a&limit=1", http.StatusBadRequest},
		{"/api/evidence?trace_id=" + runA + "&execution_id=&limit=1", http.StatusBadRequest},
		{"/api/evidence?trace_id=" + runA + "&execution_id=exec-a&limit=0", http.StatusBadRequest},
		{"/api/evidence?trace_id=" + runA + "&execution_id=exec-a&limit=501", http.StatusBadRequest},
		{"/api/evidence?trace_id=" + runB + "&execution_id=exec-a&limit=1", http.StatusForbidden},
		{"/api/evidence?trace_id=" + runA + "&execution_id=missing&limit=1", http.StatusNotFound},
		{"/api/evidence/artifact?trace_id=" + runA + "&execution_id=exec-a&artifact_id=runs/" + runA + "/other", http.StatusForbidden},
		{"/api/evidence/artifact?trace_id=" + runA + "&execution_id=exec-a&artifact_id=", http.StatusBadRequest},
		{"/api/evidence/traces?workflow=&workflow_version=0", http.StatusBadRequest},
		{"/api/evidence/traces?workflow=feature&workflow_version=1", http.StatusServiceUnavailable},
	} {
		code, _ := request(t, http.MethodGet, srv.URL+test.path, "")
		if code != test.code {
			t.Errorf("GET %s = %d, want %d", test.path, code, test.code)
		}
	}
}
