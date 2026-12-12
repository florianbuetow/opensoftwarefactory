package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

import "opensoftwarefactory/orchestrator/pipeline"

func TestWorkflowRetirementCommitsAfterStorageDeletion(t *testing.T) {
	phases := []string{}
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		phases = append(phases, strings.TrimPrefix(r.URL.Path, "/api/config-retirements/"))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))
	defer index.Close()
	workflows := storeWorkflows(t, sampleConfig)
	store := newMemStore()
	if err := store.Put(context.Background(), "workflow-reference-coverage/sample/v1.json", []byte(`{"complete":true}`), pipeline.Meta{}); err != nil {
		t.Fatal(err)
	}
	s := &server{
		workflows: workflows, blobs: store, sqldbURL: index.URL, httpClient: index.Client(),
		sqldbTimeout: time.Second, maxBodyBytes: testMaxBodyBytes, logger: slog.New(slog.DiscardHandler), limits: testOperationalLimits(),
	}
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	code, body := call(t, http.MethodDelete, srv.URL+"/api/workflows/sample", "")
	if code != http.StatusNoContent || body != "" || strings.Join(phases, ",") != "prepare,commit" {
		t.Fatalf("delete = %d %q phases=%v", code, body, phases)
	}
}

func TestWorkflowRetirementAbortsWhenStorageValidationRefuses(t *testing.T) {
	phases := []string{}
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		phases = append(phases, strings.TrimPrefix(r.URL.Path, "/api/config-retirements/"))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))
	defer index.Close()
	workflows := storeWorkflows(t, nestedConfig)
	store := newMemStore()
	c, err := workflows.snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range c.versions("mid") {
		id := "workflow-reference-coverage/mid/v" + strconv.Itoa(version) + ".json"
		if putErr := store.Put(context.Background(), id, []byte(`{"complete":true}`), pipeline.Meta{}); putErr != nil {
			t.Fatal(putErr)
		}
	}
	s := &server{
		workflows: workflows, blobs: store, sqldbURL: index.URL, httpClient: index.Client(),
		sqldbTimeout: time.Second, maxBodyBytes: testMaxBodyBytes, logger: slog.New(slog.DiscardHandler), limits: testOperationalLimits(),
	}
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	code, body := call(t, http.MethodDelete, srv.URL+"/api/workflows/mid", "")
	if code != http.StatusConflict || !strings.Contains(body, "used by") || strings.Join(phases, ",") != "prepare,abort" {
		t.Fatalf("delete = %d %q phases=%v", code, body, phases)
	}
}
