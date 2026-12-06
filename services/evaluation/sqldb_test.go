package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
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
	requests := make(chan sqldbRequest, 4)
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
	measurement := json.RawMessage(`{"id":"usage-1","kind":"usage"}`)
	cost := &CurrentCost{UsageID: "usage-1", Status: costAvailable}
	conversion := &Conversion{FromCurrency: currencyEUR, ToCurrency: currencyUSD, Rate: "1.25"}
	key := ConversionKey{FromCurrency: currencyUSD, ToCurrency: currencyEUR}

	s.syncMeasurementToSQLDB(t.Context(), measurement)
	s.syncCostToSQLDB(t.Context(), cost)
	s.syncConversionToSQLDB(t.Context(), conversion)
	s.deleteConversionFromSQLDB(t.Context(), key)

	wants := []sqldbRequest{
		{method: http.MethodPut, path: "/api/measurements/usage-1", contentType: "application/json", body: measurement},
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
			if !bytes.Equal(got.body, want.body) {
				t.Errorf("measurement body = %s", got.body)
			}
		case 1:
			var decoded CurrentCost
			if err := json.Unmarshal(got.body, &decoded); err != nil || decoded.UsageID != cost.UsageID || decoded.Status != cost.Status {
				t.Errorf("cost body = %s, error = %v", got.body, err)
			}
		case 2:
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
	s.syncMeasurementToSQLDB(t.Context(), json.RawMessage(`{"kind":"usage"}`))
	s.syncMeasurementToSQLDB(t.Context(), json.RawMessage(`{`))
	s.syncCostToSQLDB(t.Context(), nil)
	s.syncCostToSQLDB(t.Context(), &CurrentCost{})
	s.syncConversionToSQLDB(t.Context(), nil)

	empty := &service{}
	empty.syncMeasurementToSQLDB(t.Context(), json.RawMessage(`{"id":"usage-1"}`))
	empty.syncCostToSQLDB(t.Context(), &CurrentCost{UsageID: "usage-1"})
	empty.syncConversionToSQLDB(t.Context(), &Conversion{})
	empty.deleteConversionFromSQLDB(t.Context(), ConversionKey{})
	if attempted {
		t.Fatal("incomplete synchronization input sent an HTTP request")
	}
}
