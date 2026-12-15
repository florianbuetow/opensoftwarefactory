package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type sqldbRequest struct {
	method      string
	path        string
	query       string
	contentType string
	body        []byte
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSQLDBSynchronizationRequests(t *testing.T) {
	requests := make(chan sqldbRequest, 5)
	sqldb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading request body: %v", err)
		}
		requests <- sqldbRequest{
			method:      r.Method,
			path:        r.URL.Path,
			query:       r.URL.RawQuery,
			contentType: r.Header.Get("Content-Type"),
			body:        body,
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(sqldb.Close)

	s := &service{sqldb: sqldb.URL, http: sqldb.Client(), settings: testServiceSettings()}
	text := "very long explanation that must stay in blobstore"
	judge := &Measurement{
		ID:         "judge-1",
		Kind:       kindJudge,
		TraceID:    runA,
		OccurredAt: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC),
		MetricName: "verdict",
		TextValue:  &text,
		Status:     statusDerived,
		Missing:    []string{"extra/detail"},
		RawUsage:   json.RawMessage(`{"prompt_tokens":10}`),
	}
	usage := &Measurement{
		ID:      "usage-1",
		Kind:    kindUsage,
		TraceID: runA,
		Status:  statusReported,
		Missing: []string{},
	}
	cost := &CurrentCost{UsageID: "usage-1", Status: costAvailable}
	conversion := &Conversion{FromCurrency: currencyEUR, ToCurrency: currencyUSD, Rate: "1.25"}
	key := ConversionKey{FromCurrency: currencyUSD, ToCurrency: currencyEUR}

	s.syncMeasurementToSQLDB(t.Context(), judge)
	s.syncMeasurementToSQLDB(t.Context(), usage)
	s.syncCostToSQLDB(t.Context(), cost)
	s.syncConversionToSQLDB(t.Context(), conversion)
	s.deleteConversionFromSQLDB(t.Context(), key)

	wants := []sqldbRequest{
		{method: http.MethodPut, path: "/api/measurements/judge-1", contentType: "application/json"},
		{method: http.MethodPut, path: "/api/measurements/usage-1", contentType: "application/json"},
		{method: http.MethodPut, path: "/api/costs/usage-1", contentType: "application/json"},
		{method: http.MethodPut, path: "/api/conversions", contentType: "application/json"},
		{method: http.MethodDelete, path: "/api/conversions", query: "from_currency=USD&to_currency=EUR"},
	}
	for i, want := range wants {
		var got sqldbRequest
		select {
		case got = <-requests:
		default:
			t.Fatalf("request %d was not sent", i)
		}
		if got.method != want.method || got.path != want.path || got.query != want.query || got.contentType != want.contentType {
			t.Errorf("request %d = %+v, want %+v", i, got, want)
		}
		switch i {
		case 0:
			var decoded map[string]any
			if err := json.Unmarshal(got.body, &decoded); err != nil {
				t.Fatalf("unmarshal judge body: %v", err)
			}
			if _, ok := decoded["text_value"]; ok {
				t.Errorf("judge sqldb payload must not contain text_value: %s", got.body)
			}
			if _, ok := decoded["missing"]; ok {
				t.Errorf("judge sqldb payload must not contain missing: %s", got.body)
			}
			if _, ok := decoded["raw_usage"]; ok {
				t.Errorf("judge sqldb payload must not contain raw_usage: %s", got.body)
			}
			if decoded["has_text"] != true || decoded["id"] != "judge-1" || decoded["kind"] != kindJudge {
				t.Errorf("judge sqldb payload = %s", got.body)
			}
		case 1:
			var decoded map[string]any
			if err := json.Unmarshal(got.body, &decoded); err != nil {
				t.Fatalf("unmarshal usage body: %v", err)
			}
			if decoded["has_text"] != false || decoded["id"] != "usage-1" {
				t.Errorf("usage sqldb payload = %s", got.body)
			}
		case 2:
			var decoded CurrentCost
			if err := json.Unmarshal(got.body, &decoded); err != nil || decoded.UsageID != cost.UsageID || decoded.Status != cost.Status {
				t.Errorf("cost body = %s, error = %v", got.body, err)
			}
		case 3:
			var decoded Conversion
			if err := json.Unmarshal(got.body, &decoded); err != nil || decoded != *conversion {
				t.Errorf("conversion body = %s, error = %v", got.body, err)
			}
		}
	}
}

func TestSQLDBSynchronizationIgnoresIncompleteInputs(t *testing.T) {
	attempted := false
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		attempted = true
		return nil, errors.New("unexpected request")
	})}
	s := &service{sqldb: "http://sqldb", http: client, settings: testServiceSettings()}
	s.syncMeasurementToSQLDB(t.Context(), nil)
	s.syncMeasurementToSQLDB(t.Context(), &Measurement{Kind: kindUsage})
	s.syncCostToSQLDB(t.Context(), nil)
	s.syncCostToSQLDB(t.Context(), &CurrentCost{})
	s.syncConversionToSQLDB(t.Context(), nil)

	empty := &service{}
	empty.syncMeasurementToSQLDB(t.Context(), &Measurement{ID: "usage-1"})
	empty.syncCostToSQLDB(t.Context(), &CurrentCost{UsageID: "usage-1"})
	empty.syncConversionToSQLDB(t.Context(), &Conversion{})
	empty.deleteConversionFromSQLDB(t.Context(), ConversionKey{})
	if attempted {
		t.Fatal("incomplete synchronization input sent an HTTP request")
	}
}
