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

const (
	testMeasurementsPath = "/api/measurements"
	testTraceID          = "01900000000070008000000000000001"
)

func TestRunMeasurementsUsesTheIndexedKeyedEndpoint(t *testing.T) {
	trace := testTraceID
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/run-retention/"+trace {
			writeJSON(w, http.StatusOK, map[string]any{"trace_id": trace, "retained": true, "evaluation_sets": []map[string]string{{"id": "set-1", "name": "Regression"}}})
			return
		}
		if r.URL.Path == testMeasurementsPath {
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

func TestIndexedMeasurementsHydratesTextAndMissingViaBlobstoreBatch(t *testing.T) {
	trace := testTraceID
	fixture, blob, _ := newFixture(t)
	textVal := "long judge text"
	fixture.mu.Lock()
	fixture.objects[measurementObject(kindJudge, "j-text")], _ = json.Marshal(Measurement{
		SchemaVersion: 1, ID: "j-text", Kind: kindJudge, TraceID: trace,
		TextValue: &textVal, Status: statusDerived, Missing: []string{},
	})
	fixture.objects[measurementObject(kindJudge, "j-invalid")], _ = json.Marshal(Measurement{
		SchemaVersion: 1, ID: "j-invalid", Kind: kindJudge, TraceID: trace,
		Status: statusInvalid, Missing: []string{"/score/expected number"},
	})
	fixture.mu.Unlock()

	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != testMeasurementsPath {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"measurements": []map[string]any{
				{"id": "j-text", "kind": kindJudge, "trace_id": trace, "occurred_at": "2026-01-01T00:00:01Z", "status": statusDerived, "has_text": true},
				{"id": "j-invalid", "kind": kindJudge, "trace_id": trace, "occurred_at": "2026-01-01T00:00:02Z", "status": statusInvalid, "has_text": false},
				{"id": "j-num", "kind": kindJudge, "trace_id": trace, "occurred_at": "2026-01-01T00:00:03Z", "status": statusDerived, "number_value": 0.75, "has_text": false},
			},
			"next_cursor": "3",
		})
	}))
	t.Cleanup(index.Close)

	s := &service{
		blobs: blob.URL, sqldb: index.URL, http: http.DefaultClient,
		log:      slog.New(slog.NewJSONHandler(io.Discard, nil)),
		settings: testServiceSettings(),
	}
	srv := httptest.NewServer(s.routes())
	t.Cleanup(srv.Close)

	code, body := request(t, http.MethodGet, srv.URL+"/api/indexed-measurements?trace_id="+trace+"&kind=judge&limit=10", "")
	if code != http.StatusOK {
		t.Fatalf("indexed measurements = %d %s", code, body)
	}
	var page indexedMeasurementPage
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if page.NextCursor != "3" || len(page.Measurements) != 3 {
		t.Fatalf("page = %+v", page)
	}
	if page.Measurements[0].TextValue == nil || *page.Measurements[0].TextValue != textVal {
		t.Fatalf("m[0].TextValue = %v, want %q", page.Measurements[0].TextValue, textVal)
	}
	if len(page.Measurements[1].Missing) != 1 || page.Measurements[1].Missing[0] != "/score/expected number" {
		t.Fatalf("m[1].Missing = %v, want [/score/expected number]", page.Measurements[1].Missing)
	}
	if page.Measurements[2].NumberValue.String() != "0.75" || page.Measurements[2].TextValue != nil {
		t.Fatalf("m[2] = %+v", page.Measurements[2])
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
