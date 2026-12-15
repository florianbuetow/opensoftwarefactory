package main

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type evaluationRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn evaluationRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func TestIndexedMeasurementEndpointsRejectInvalidQueries(t *testing.T) {
	s := &service{
		log:      slog.New(slog.NewJSONHandler(io.Discard, nil)),
		settings: serviceSettings{MeasurementMaxLimit: 10, MaxJSONResponseBytes: 100},
	}
	handler := s.routes()
	for _, test := range []struct {
		path string
		code int
	}{
		{"/api/indexed-measurements?trace_id=bad&limit=1", http.StatusBadRequest},
		{"/api/indexed-measurements?kind=text&limit=1", http.StatusBadRequest},
		{"/api/indexed-measurements?limit=0", http.StatusBadRequest},
		{"/api/indexed-measurements?limit=11", http.StatusBadRequest},
		{"/api/run-measurements/bad", http.StatusBadRequest},
		{"/api/run-retention/bad", http.StatusBadRequest},
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, test.path, http.NoBody))
		if recorder.Code != test.code {
			t.Errorf("GET %s = %d, want %d", test.path, recorder.Code, test.code)
		}
	}
}

func TestMeasurementIndexProxyFailsClosed(t *testing.T) {
	trace := testTraceID
	for _, test := range []struct {
		client *http.Client
		name   string
		sqldb  string
		limit  int64
		code   int
	}{
		{nil, "missing index", "", 100, http.StatusServiceUnavailable},
		{http.DefaultClient, "invalid URL", ":", 100, http.StatusInternalServerError},
		{&http.Client{Transport: evaluationRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("offline")
		})}, "unreachable", "http://sqldb", 100, http.StatusBadGateway},
		{&http.Client{Transport: evaluationRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", 20))), Header: http.Header{}, Request: request}, nil
		})}, "oversized", "http://sqldb", 5, http.StatusBadGateway},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := &service{
				sqldb: test.sqldb, http: test.client, log: slog.New(slog.NewJSONHandler(io.Discard, nil)),
				settings: serviceSettings{MaxJSONResponseBytes: test.limit},
			}
			recorder := httptest.NewRecorder()
			s.routes().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/run-measurements/"+trace, http.NoBody))
			if recorder.Code != test.code {
				t.Fatalf("status = %d, want %d", recorder.Code, test.code)
			}
		})
	}
}

func TestEvaluationSetIndexClientsHandleUnavailableAndErrorResponses(t *testing.T) {
	set := &EvaluationSet{ID: "set-1", Name: "Regression", Runs: []RunSnapshot{{TraceID: testTraceID}}}
	missing := &service{}
	if err := missing.putEvaluationSetIndex(t.Context(), set); err == nil {
		t.Fatal("put succeeded without index")
	}
	if err := missing.deleteEvaluationSetIndex(t.Context(), set.ID); err == nil {
		t.Fatal("delete succeeded without index")
	}
	for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
		s := &service{
			sqldb: "http://sqldb",
			http: &http.Client{Transport: evaluationRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: status, Body: http.NoBody, Header: http.Header{}, Request: request}, nil
			})},
		}
		putErr := s.putEvaluationSetIndex(t.Context(), set)
		if (status == http.StatusOK) != (putErr == nil) {
			t.Fatalf("put status %d, err %v", status, putErr)
		}
	}
	for _, status := range []int{http.StatusNoContent, http.StatusNotFound, http.StatusInternalServerError} {
		s := &service{
			sqldb: "http://sqldb",
			http: &http.Client{Transport: evaluationRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: status, Body: http.NoBody, Header: http.Header{}, Request: request}, nil
			})},
		}
		deleteErr := s.deleteEvaluationSetIndex(t.Context(), set.ID)
		if (status != http.StatusInternalServerError) != (deleteErr == nil) {
			t.Fatalf("delete status %d, err %v", status, deleteErr)
		}
	}
}

func TestIndexedMeasurementsHydrationSkipsBatchWhenUnneededAndFailsClosedOnBatchError(t *testing.T) {
	trace := testTraceID
	batchCalls := 0
	blobs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		batchCalls++
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(blobs.Close)

	indexPayload := `{"measurements":[{"id":"m-1","kind":"usage","trace_id":"` + trace + `","occurred_at":"2026-01-01T00:00:01Z","status":"reported","has_text":false}],"next_cursor":""}`
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, indexPayload)
	}))
	t.Cleanup(index.Close)

	s := &service{
		blobs: blobs.URL, sqldb: index.URL, http: http.DefaultClient,
		log:      slog.New(slog.NewJSONHandler(io.Discard, nil)),
		settings: testServiceSettings(),
	}
	handler := s.routes()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/indexed-measurements?trace_id="+trace+"&limit=10", http.NoBody))
	if rec.Code != http.StatusOK || batchCalls != 0 {
		t.Fatalf("no-hydration status=%d batchCalls=%d body=%s", rec.Code, batchCalls, rec.Body.String())
	}

	indexPayload = `{"measurements":[{"id":"m-2","kind":"judge","trace_id":"` + trace + `","occurred_at":"2026-01-01T00:00:01Z","status":"derived","has_text":true}],"next_cursor":""}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/indexed-measurements?trace_id="+trace+"&limit=10", http.NoBody))
	if rec.Code != http.StatusBadGateway || batchCalls != 1 {
		t.Fatalf("hydration-error status=%d batchCalls=%d body=%s", rec.Code, batchCalls, rec.Body.String())
	}
}
