package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSQLDBRunSynchronizationUsesTraceIDContract(t *testing.T) {
	type request struct {
		Body   map[string]any
		Method string
		Path   string
	}
	requests := make(chan request, 3)
	sqldb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Body != http.NoBody {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &body); err != nil {
					t.Error(err)
				}
			}
		}
		if r.Method == http.MethodPut && r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("start Content-Type = %q", r.Header.Get("Content-Type"))
		}
		requests <- request{Method: r.Method, Path: r.URL.Path, Body: body}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(sqldb.Close)

	server := &server{sqldbURL: sqldb.URL + "/root/", httpClient: sqldb.Client(), sqldbTimeout: 5 * time.Second}
	started := time.Date(2026, 12, 1, 10, 11, 12, 0, time.FixedZone("test", 3600))
	run := &RunRecord{
		TraceID:         "0123456789abcdef0123456789abcdef",
		Workflow:        "group/build",
		WorkflowVersion: 3,
		Started:         started,
		StartedBy:       "tester",
		InputArtifact:   "runs/0123456789abcdef0123456789abcdef/input",
		Source:          "manual",
	}
	server.syncRunStart(t.Context(), run)
	server.syncRunDelete(t.Context(), run.TraceID)

	nextRequest := func() request {
		t.Helper()
		select {
		case got := <-requests:
			return got
		case <-time.After(time.Second):
			t.Fatal("SQLDB request was not sent")
			return request{}
		}
	}
	put := nextRequest()
	if put.Method != http.MethodPut || put.Path != "/root/api/runs/"+run.TraceID {
		t.Fatalf("start request = %+v", put)
	}
	if put.Body["trace_id"] != run.TraceID || put.Body["workflow"] != run.Workflow || put.Body["workflow_version"] != float64(run.WorkflowVersion) {
		t.Fatalf("start payload identity = %+v", put.Body)
	}
	if put.Body["started"] != started.UTC().Format(time.RFC3339) || put.Body["status"] != "Running" || put.Body["started_by"] != run.StartedBy || put.Body["input_artifact"] != run.InputArtifact || put.Body["source"] != run.Source {
		t.Fatalf("start payload = %+v", put.Body)
	}

	deleted := nextRequest()
	if deleted.Method != http.MethodDelete || deleted.Path != "/root/api/runs/"+run.TraceID || deleted.Body != nil {
		t.Fatalf("delete request = %+v", deleted)
	}
	select {
	case extra := <-requests:
		t.Fatalf("unexpected extra request = %+v", extra)
	default:
	}
}

func TestSQLDBRunSynchronizationIsDisabledWithoutDependencies(t *testing.T) {
	server := &server{}
	server.syncRunStart(t.Context(), nil)
	server.syncRunStart(t.Context(), &RunRecord{})
	server.syncRunDelete(t.Context(), "trace")
}
