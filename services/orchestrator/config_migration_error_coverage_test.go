package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type failingScheduleListStore struct{ *schedMemStore }

func (s failingScheduleListStore) List(context.Context, string) (dirs, objects []string, err error) {
	return nil, nil, errors.New("schedule list failed")
}

func TestConfigVersionLookupAndMigrationEvidenceErrors(t *testing.T) {
	for name, response := range map[string]struct {
		body   string
		status int
	}{
		"missing":   {status: http.StatusOK, body: `{"versions":[]}`},
		"malformed": {status: http.StatusOK, body: `{`},
		"refused":   {status: http.StatusServiceUnavailable, body: `{}`},
	} {
		t.Run(name, func(t *testing.T) {
			index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(response.status)
				writeManagementTestResponse(t, w, response.body)
			}))
			defer index.Close()
			s := &server{sqldbURL: index.URL, httpClient: index.Client(), sqldbTimeout: time.Second, maxBodyBytes: testMaxBodyBytes, logger: slog.New(slog.DiscardHandler)}
			active, err := s.configVersionActive(t.Context(), configReference{Kind: configurationWorkflowKind, Name: "missing", Version: "v1"})
			if name == "missing" {
				if err != nil || active {
					t.Fatalf("missing = %v %v", active, err)
				}
			} else if err == nil {
				t.Fatalf("%s answer accepted", name)
			}
		})
	}
	store := newMemStore()
	store.data["runs/"+assignmentTraceID+"/metadata.json"] = []byte(`{"workflow":{}}`)
	s := &server{blobs: store}
	if _, err := s.migrationRunMetadata(t.Context(), assignmentTraceID); err == nil {
		t.Fatal("metadata without pinned workflow accepted")
	}
	if _, err := s.migrationRunMetadata(t.Context(), "missing"); err == nil {
		t.Fatal("missing metadata accepted")
	}
}

func TestMigrationReportsUnavailableAutomationStoresAndAuthorizedFailure(t *testing.T) {
	schedulerStore := failingScheduleListStore{newSchedMemStore()}
	intakeStore := newMemIntakeStore()
	intakeStore.listErr = errors.New("binding list failed")
	s := &server{logger: slog.New(slog.DiscardHandler), registryKey: "registry", workflows: &workflowStore{config: Config{}}, sqldbURL: "http://127.0.0.1:1", httpClient: http.DefaultClient, sqldbTimeout: time.Second}
	s.scheduler = newSchedulerService(s, schedulerStore, schedulerSettings{})
	s.intake = newIntakeService(intakeStore, nil, nil, slog.New(slog.DiscardHandler), "factory", "github", "integration", testMaxBodyBytes, intakeSettings{})
	_, _, _, errorsFound, err := s.migrateAutomationReferences(t.Context(), map[configReference]bool{})
	if err != nil || len(errorsFound) != 2 {
		t.Fatalf("automation errors = %v %v", errorsFound, err)
	}
	mux := http.NewServeMux()
	s.registerConfigMigration(mux)
	req := httptest.NewRequest(http.MethodPost, "/internal/config-references/migrate", http.NoBody)
	req.Header.Set("X-Factory-Registry-Key", "registry")
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("migration without workflow store = %d", recorder.Code)
	}
}
