package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSchedulerAuthorityAndRunStatusFallbacks(t *testing.T) {
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/runs" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		writeJSON(w, http.StatusOK, map[string]any{"runs": []sqldbRunRow{{TraceID: "indexed", Status: runStatusFailed}}})
	}))
	defer index.Close()
	srv, _, runner, _ := newSchedulerTestHarness(t, time.Now(), index.URL)
	srv.httpClient = index.Client()
	schedule := &Schedule{Workflow: "ops/triage", WorkflowVersion: 1}
	req := httptest.NewRequest(http.MethodPost, "/api/schedules", http.NoBody)
	if !srv.scheduler.authorizeSchedule(httptest.NewRecorder(), req, schedule, "factory/schedule_create") {
		t.Fatal("operator schedule was refused")
	}
	srv.gatewayKey = "gateway"
	srv.assignments = map[string]workerAssignment{"caller": {Settings: AgentSettings{Tools: []string{"factory/schedule_create"}}}}
	srv.agents = func(context.Context, string) (AgentSettings, error) {
		return AgentSettings{Tools: []string{"factory/skill_update"}}, nil
	}
	req = httptest.NewRequest(http.MethodPost, "/api/schedules", http.NoBody)
	req.Header.Set("X-Factory-Caller", "caller")
	req.Header.Set("X-Factory-Gateway-Key", "gateway")
	req.Header.Set("X-Factory-Tool", "factory/schedule_create")
	if srv.scheduler.authorizeSchedule(httptest.NewRecorder(), req, schedule, "factory/schedule_create") {
		t.Fatal("schedule delegated an unheld grant")
	}
	assignment := srv.assignments["caller"]
	assignment.Settings.Tools = append(assignment.Settings.Tools, "factory/skill_update")
	srv.assignments["caller"] = assignment
	if !srv.scheduler.authorizeSchedule(httptest.NewRecorder(), req, schedule, "factory/schedule_create") {
		t.Fatal("schedule with matching grants was refused")
	}
	runner.statuses["live"] = RunStatus{Status: runStatusCompleted}
	if got := srv.scheduler.lookupRunStatus(t.Context(), "live", "nightly"); got != runStatusCompleted {
		t.Fatalf("live status %q", got)
	}
	if got := srv.scheduler.lookupRunStatus(t.Context(), "indexed", "nightly"); got != runStatusFailed {
		t.Fatalf("indexed status %q", got)
	}
	if got := srv.scheduler.lookupRunStatus(t.Context(), "missing", "nightly"); got != "" {
		t.Fatalf("missing status %q", got)
	}
}

func TestSchedulerManagementErrorBoundariesAndReferenceRestore(t *testing.T) {
	srv, _, _, _ := newSchedulerTestHarness(t, time.Now(), "")
	handler := srv.routes()
	for _, test := range []struct {
		method string
		path   string
		want   int
	}{
		{method: http.MethodDelete, path: "/api/schedules/bad%20id", want: http.StatusBadRequest},
		{method: http.MethodDelete, path: "/api/schedules/missing", want: http.StatusNotFound},
		{method: http.MethodPost, path: "/api/schedules/bad%20id/run", want: http.StatusBadRequest},
		{method: http.MethodPost, path: "/api/schedules/missing/run", want: http.StatusNotFound},
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(test.method, test.path, http.NoBody))
		if recorder.Code != test.want {
			t.Errorf("%s %s = %d, want %d", test.method, test.path, recorder.Code, test.want)
		}
	}
	for _, raw := range []string{"", "bad", "2026-12-01T08:00:00Z"} {
		_ = parseRunTime(raw)
	}
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "failed", http.StatusServiceUnavailable)
	}))
	defer index.Close()
	srv.sqldbURL = index.URL
	srv.httpClient = index.Client()
	srv.scheduler.restoreScheduleReferences(t.Context(), configReference{Kind: "schedule", Name: "nightly", Version: "v1"}, nil)
	srv.httpClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("offline")
	})}
	srv.scheduler.restoreScheduleReferences(t.Context(), configReference{Kind: "schedule", Name: "nightly", Version: "v1"}, nil)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }
