package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRunMeasurementsUsesTheIndexedKeyedEndpoint(t *testing.T) {
	trace := "01900000000070008000000000000001"
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/run-retention/"+trace {
			writeJSON(w, http.StatusOK, map[string]any{"trace_id": trace, "retained": true, "evaluation_sets": []map[string]string{{"id": "set-1", "name": "Regression"}}})
			return
		}
		if r.URL.Path == "/api/measurements" {
			if r.URL.Query().Get("trace_id") != trace || r.URL.Query().Get("kind") != "judge" || r.URL.Query().Get("limit") != "7" {
				t.Fatalf("index query = %s", r.URL.RawQuery)
			}
			writeJSON(w, http.StatusOK, map[string]any{"measurements": []any{}, "next_cursor": ""})
			return
		}
		if r.URL.Path != "/api/run-measurements/"+trace {
			t.Fatalf("index path = %s", r.URL.Path)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"trace_id": trace, "measurement_count": 1, "values": map[string]float64{"duration_ms": 4}, "missing": []string{"input_tokens"},
		})
	}))
	t.Cleanup(index.Close)
	s := &service{
		http: http.DefaultClient, sqldb: index.URL, log: slog.New(slog.NewJSONHandler(io.Discard, nil)),
		settings: serviceSettings{MaxJSONResponseBytes: 4096, MeasurementMaxLimit: 100},
	}
	srv := httptest.NewServer(s.routes())
	t.Cleanup(srv.Close)

	if code, body := request(t, http.MethodGet, srv.URL+"/api/run-measurements/"+trace, ""); code != http.StatusOK || len(body) == 0 {
		t.Fatalf("aggregate = %d %s", code, body)
	}
	if code, _ := request(t, http.MethodGet, srv.URL+"/api/run-measurements/not-a-trace", ""); code != http.StatusBadRequest {
		t.Fatalf("invalid trace = %d", code)
	}
	if code, body := request(t, http.MethodGet, srv.URL+"/api/indexed-measurements?trace_id="+trace+"&kind=judge&limit=7", ""); code != http.StatusOK || len(body) == 0 {
		t.Fatalf("indexed list = %d %s", code, body)
	}
	if code, body := request(t, http.MethodGet, srv.URL+"/api/run-retention/"+trace, ""); code != http.StatusOK || !strings.Contains(string(body), `"retained":true`) {
		t.Fatalf("retention = %d %s", code, body)
	}
}

func TestEvaluationSetWritesMembershipIndexBeforeSuccess(t *testing.T) {
	_, blob, orch := newFixture(t)
	indexed := make(chan map[string]any, 1)
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path == "" {
			t.Fatalf("index request = %s %s", r.Method, r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		indexed <- body
		writeJSON(w, http.StatusOK, body)
	}))
	t.Cleanup(index.Close)
	settings := testServiceSettings()
	s := &service{
		blobs: blob.URL, orchestrator: orch.URL, sqldb: index.URL, http: http.DefaultClient,
		log: slog.New(slog.NewJSONHandler(io.Discard, nil)), settings: settings,
	}
	srv := httptest.NewServer(s.routes())
	t.Cleanup(srv.Close)
	body := `{"name":"Regression","description":"","run_ids":["` + runA + `"]}`
	if code, response := request(t, http.MethodPost, srv.URL+"/api/sets", body); code != http.StatusCreated {
		t.Fatalf("create set = %d %s", code, response)
	}
	got := <-indexed
	runIDs, ok := got["run_ids"].([]any)
	if !ok || len(runIDs) != 1 || runIDs[0] != runA {
		t.Fatalf("indexed membership = %+v", got)
	}
}

func TestEvaluationSetCreateFailsBeforeStorageWhenMembershipIndexFails(t *testing.T) {
	fixture, blob, orch := newFixture(t)
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(index.Close)
	settings := testServiceSettings()
	s := &service{
		blobs: blob.URL, orchestrator: orch.URL, sqldb: index.URL, http: http.DefaultClient,
		log: slog.New(slog.NewJSONHandler(io.Discard, nil)), settings: settings,
	}
	srv := httptest.NewServer(s.routes())
	t.Cleanup(srv.Close)
	body := `{"name":"Regression","description":"","run_ids":["` + runA + `"]}`
	if code, response := request(t, http.MethodPost, srv.URL+"/api/sets", body); code != http.StatusBadGateway {
		t.Fatalf("create set = %d %s", code, response)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	for id := range fixture.objects {
		if strings.HasPrefix(id, setPrefix+"/") {
			t.Fatalf("failed indexed create stored %s", id)
		}
	}
}

func TestMeasurementReadRefusesPartialObject(t *testing.T) {
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write([]byte("12345")); err != nil {
			t.Error(err)
		}
	}))
	defer store.Close()
	s := &service{http: store.Client(), blobs: store.URL}
	s.settings.MaxBlobBytes = 4
	if result, err := s.readObject(t.Context(), "measurements/test"); err == nil || len(result.Data) != 0 {
		t.Fatal("oversized measurement returned partial data")
	}
	s.settings.MaxBlobBytes = 5
	if result, err := s.readObject(t.Context(), "measurements/test"); err != nil || string(result.Data) != "12345" {
		t.Fatalf("complete measurement: %q, %v", result.Data, err)
	}
}
