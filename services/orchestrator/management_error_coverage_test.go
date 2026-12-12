package main

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

import "opensoftwarefactory/orchestrator/pipeline"

func TestReplayAndRunListFailClosedErrorPaths(t *testing.T) {
	srv, _, store, _ := newTestServer(t)
	if code, _ := call(t, http.MethodPost, srv.URL+"/api/runs/bad/rerun", `{}`); code != http.StatusBadRequest {
		t.Fatalf("bad trace = %d", code)
	}
	if code, _ := call(t, http.MethodPost, srv.URL+"/api/runs/0123456789abcdef0123456789abcdef/rerun", `{bad`); code != http.StatusBadRequest {
		t.Fatalf("bad body = %d", code)
	}
	if code, _ := call(t, http.MethodPost, srv.URL+"/api/runs/0123456789abcdef0123456789abcdef/rerun", `{}`); code != http.StatusNotFound {
		t.Fatalf("missing run = %d", code)
	}
	var started struct {
		TraceID string `json:"trace_id"`
	}
	if code := send(t, http.MethodPost, srv.URL+"/api/workflows/sample/runs", testUser, "task", &started); code != http.StatusAccepted {
		t.Fatalf("start = %d", code)
	}
	if code, _ := call(t, http.MethodPost, srv.URL+"/api/runs/"+started.TraceID+"/rerun", `{"workflow_name":"missing","workflow_version":1}`); code != http.StatusNotFound {
		t.Fatalf("missing target = %d", code)
	}
	delete(store.data, "runs/"+started.TraceID+"/input")
	if code, _ := call(t, http.MethodPost, srv.URL+"/api/runs/"+started.TraceID+"/rerun", `{}`); code != http.StatusNotFound {
		t.Fatalf("missing input = %d", code)
	}
	if code, _ := call(t, http.MethodGet, srv.URL+"/api/runs", ""); code != http.StatusServiceUnavailable {
		t.Fatalf("missing run index = %d", code)
	}
	if code, _ := call(t, http.MethodGet, srv.URL+"/api/runs?version=0", ""); code != http.StatusServiceUnavailable {
		t.Fatalf("missing index precedes invalid version = %d", code)
	}
}

func TestFactoryRunDeleteSucceedsOnlyAfterRetentionAndReferenceChecks(t *testing.T) {
	trace := assignmentTraceID
	evaluation := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeManagementTestResponse(t, w, `{"trace_id":"`+trace+`","retained":false,"evaluation_sets":[]}`)
	}))
	defer evaluation.Close()
	cleared := false
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/runs/") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodPut && r.URL.Path == "/api/config-references" {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			cleared = strings.Contains(string(raw), `"targets":null`) || strings.Contains(string(raw), `"targets":[]`)
			writeJSON(w, http.StatusOK, map[string]any{"targets": 0})
			return
		}
		http.NotFound(w, r)
	}))
	defer index.Close()
	runner := &fakeRunner{statusOverride: &RunStatus{Status: runStatusCompleted}}
	store := newMemStore()
	if err := store.Put(t.Context(), "runs/"+trace+"/input", []byte("task"), pipeline.Meta{TraceID: trace}); err != nil {
		t.Fatal(err)
	}
	s := &server{
		blobs: store, runner: runner, evaluationURL: evaluation.URL, sqldbURL: index.URL, httpClient: http.DefaultClient,
		gatewayKey: "gateway", assignments: map[string]workerAssignment{"caller": {Settings: AgentSettings{Tools: []string{"factory/run_delete"}}}},
		logger: slog.New(slog.DiscardHandler), maxBodyBytes: testMaxBodyBytes, registryTimeout: time.Second, sqldbTimeout: time.Second,
	}
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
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
	if resp.StatusCode != http.StatusNoContent || !cleared || len(runner.removed) != 1 {
		t.Fatalf("delete = %d, cleared=%v removed=%v", resp.StatusCode, cleared, runner.removed)
	}
}

func TestReplayReadErrorResponseCategories(t *testing.T) {
	s := &server{logger: slog.New(slog.DiscardHandler)}
	for _, test := range []struct {
		err  error
		want int
	}{
		{err: pipeline.ErrNotFound, want: http.StatusNotFound},
		{err: errors.New("broken store"), want: http.StatusBadGateway},
	} {
		recorder := httptest.NewRecorder()
		s.failReplayRead(recorder, test.err)
		if recorder.Code != test.want {
			t.Errorf("%v = %d, want %d", test.err, recorder.Code, test.want)
		}
	}
}

func TestMigrationRejectsBadPaginationAndAuthority(t *testing.T) {
	for name, response := range map[string]string{
		"invalid trace": `{"runs":[{"trace_id":"bad"}],"next_cursor":""}`,
		"stuck cursor":  `{"runs":[],"next_cursor":"same"}`,
	} {
		t.Run(name, func(t *testing.T) {
			index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeManagementTestResponse(t, w, response)
			}))
			defer index.Close()
			s := &server{sqldbURL: index.URL, httpClient: index.Client(), sqldbTimeout: testOperationalLimits().ActivityTimeout, maxBodyBytes: testMaxBodyBytes}
			if name == "stuck cursor" {
				if _, _, _, err := s.migrateRunReferences(t.Context(), map[configReference]bool{}); err == nil || !strings.Contains(err.Error(), "cursor") {
					t.Fatalf("stuck cursor error = %v", err)
				}
			} else if _, _, err := s.migrationRunPage(t.Context(), ""); err == nil {
				t.Fatal("invalid trace accepted")
			}
		})
	}
	s := &server{registryKey: "secret"}
	mux := http.NewServeMux()
	s.registerConfigMigration(mux)
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/internal/config-references/migrate", http.NoBody))
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("migration without key = %d", recorder.Code)
	}
}
