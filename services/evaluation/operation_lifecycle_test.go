package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFinishOperationPersistsTerminalMarkerBeforeDelete(t *testing.T) {
	_, blob, orch := newFixture(t)
	s := &service{blobs: blob.URL, orchestrator: orch.URL, http: http.DefaultClient, log: slog.New(slog.DiscardHandler), settings: testServiceSettings()}
	activeID := operationPrefix + "/closed.json"
	operation := mutationOperation{SchemaVersion: 1, ID: "closed", AffectedHour: time.Now().UTC().Truncate(time.Hour), Phase: opProjectionPending}
	revision, err := s.writeObject(t.Context(), activeID, operation, "*")
	if err != nil {
		t.Fatal(err)
	}
	operation.Phase = opComplete
	if err := s.finishOperation(t.Context(), activeID, revision, &operation); err != nil {
		t.Fatal(err)
	}
	if _, err := s.readObject(t.Context(), activeID); err != errNotFound {
		t.Fatalf("closed operation remains: %v", err)
	}
	operation.Phase = opConflict
	if err := s.finishOperation(t.Context(), activeID, revision, &operation); err == nil {
		t.Fatal("conflicted operation was treated as closed")
	}
}

func TestFinishOperationTreatsConcurrentDeleteAsSuccess(t *testing.T) {
	methods := []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		switch r.Method {
		case http.MethodPut:
			w.Header().Set("ETag", `"next"`)
			w.WriteHeader(http.StatusNoContent)
		case http.MethodDelete:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s := &service{blobs: server.URL, http: server.Client(), settings: testServiceSettings()}
	operation := mutationOperation{SchemaVersion: 1, ID: "race", Phase: opCancelled}
	if err := s.finishOperation(t.Context(), operationPrefix+"/race.json", "old", &operation); err != nil {
		t.Fatal(err)
	}
	if strings.Join(methods, ",") != "PUT,DELETE" {
		t.Fatalf("terminal sequence = %v", methods)
	}
}

func TestProjectPendingRemovesLegacyClosedOperationsAndKeepsConflict(t *testing.T) {
	f, blob, orch := newFixture(t)
	hour := time.Now().UTC().Truncate(time.Hour)
	f.mu.Lock()
	for id, phase := range map[string]string{"complete": opComplete, "cancelled": opCancelled, "conflict": opConflict} {
		operation := mutationOperation{SchemaVersion: 1, ID: id, AffectedHour: hour, Generation: 1, Phase: phase}
		f.objects[operationPrefix+"/"+id+".json"], _ = json.Marshal(operation)
	}
	f.mu.Unlock()
	s := &service{blobs: blob.URL, orchestrator: orch.URL, http: http.DefaultClient, log: slog.New(slog.DiscardHandler), settings: testServiceSettings()}
	if err := s.projectPending(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.objects[operationPrefix+"/complete.json"]; ok {
		t.Fatal("legacy complete operation remains")
	}
	if _, ok := f.objects[operationPrefix+"/cancelled.json"]; ok {
		t.Fatal("legacy cancelled operation remains")
	}
	if _, ok := f.objects[operationPrefix+"/conflict.json"]; !ok {
		t.Fatal("conflicted operation was removed")
	}
}

func TestOperationScansTolerateListGetDeleteRace(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/list/") {
			writeJSON(w, http.StatusOK, map[string]any{"objects": []map[string]string{{"id": operationPrefix + "/gone.json"}}})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	s := &service{blobs: server.URL, http: server.Client(), log: slog.New(slog.DiscardHandler), settings: testServiceSettings()}
	if err := s.projectPending(t.Context()); err != nil {
		t.Fatalf("project pending: %v", err)
	}
	if hours, err := s.unfinishedHours(t.Context()); err != nil || len(hours) != 0 {
		t.Fatalf("unfinished hours = %v, %v", hours, err)
	}
	if err := s.completeProjectionOperations(t.Context(), time.Now().UTC().Truncate(time.Hour), 1); err != nil {
		t.Fatalf("complete projection: %v", err)
	}
	if complete, err := s.backfillGenerationComplete(t.Context(), 1); err != nil || !complete {
		t.Fatalf("backfill complete = %v, %v", complete, err)
	}
	if complete, err := s.recalculationProjectionComplete(context.Background(), map[time.Time]bool{}, 1); err != nil || !complete {
		t.Fatalf("recalculation complete = %v, %v", complete, err)
	}
}

func TestDeleteObjectMapsMissingToNotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }))
	defer server.Close()
	s := &service{blobs: server.URL, http: server.Client(), settings: testServiceSettings()}
	if err := s.deleteObject(t.Context(), "missing"); err != errNotFound {
		t.Fatalf("delete missing = %v", err)
	}
}
