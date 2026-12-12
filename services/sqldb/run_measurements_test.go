package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestRunMeasurementAggregateIsKeyedNumericAndPreservesMissing(t *testing.T) {
	srv := newTestServer(t, "")
	trace := catalogTestTrace
	other := "01900000000070008000000000000002"
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	rows := []MeasurementRow{
		{ID: "u1", Kind: "usage", TraceID: trace, OccurredAt: now, InputTokens: ptrInt64(10), OutputTokens: ptrInt64(4), Status: "reported"},
		{ID: "e1", Kind: "execution", TraceID: trace, OccurredAt: now, DurationMS: ptrInt64(120), Status: "derived"},
		{ID: "j1", Kind: "judge", TraceID: trace, OccurredAt: now, MetricName: "quality", NumberValue: ptrFloat64(0.8), Status: "reported"},
		{ID: "bad", Kind: "judge", TraceID: trace, OccurredAt: now, MetricName: "quality", NumberValue: ptrFloat64(99), Status: "invalid"},
		{ID: "other", Kind: "usage", TraceID: other, OccurredAt: now, InputTokens: ptrInt64(500), Status: "reported"},
	}
	for _, row := range rows {
		if code, body := doJSON(t, http.MethodPut, srv.URL+"/api/measurements/"+row.ID, row); code != http.StatusOK {
			t.Fatalf("put measurement = %d %s", code, body)
		}
	}
	if code, body := doJSON(t, http.MethodPut, srv.URL+"/api/costs/u1", CostRow{
		UsageID: "u1", AmountNumerator: "1", AmountDenominator: "2", Currency: "EUR", Status: "available",
	}); code != http.StatusOK {
		t.Fatalf("put cost = %d %s", code, body)
	}
	code, body := doJSON(t, http.MethodGet, srv.URL+"/api/run-measurements/"+trace, nil)
	var got runMeasurementAggregate
	if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil {
		t.Fatalf("aggregate = %d %s (%v)", code, body, err)
	}
	if got.MeasurementCount != 3 || got.Values["input_tokens"] != 10 || got.Values["output_tokens"] != 4 || got.Values["duration_ms"] != 120 || got.Values["judge.quality"] != 0.8 || got.Costs["EUR"].Amount != "0.5" || got.Costs["EUR"].AmountNumerator != "1" || got.Costs["EUR"].AmountDenominator != "2" {
		t.Fatalf("aggregate = %+v", got)
	}
	if len(got.Missing) == 0 || got.Values["reasoning_tokens"] != 0 {
		t.Fatalf("missing numeric values were converted to zero: %+v", got)
	}
	code, body = doJSON(t, http.MethodGet, srv.URL+"/api/measurements?trace_id="+trace+"&limit=10", nil)
	var page struct {
		Measurements []MeasurementRow `json:"measurements"`
	}
	if err := json.Unmarshal(body, &page); code != http.StatusOK || err != nil || len(page.Measurements) != 4 {
		t.Fatalf("trace-filtered measurements = %d %s (%v)", code, body, err)
	}
	if code, _ = doJSON(t, http.MethodGet, srv.URL+"/api/run-measurements/not-a-trace", nil); code != http.StatusBadRequest {
		t.Fatalf("invalid trace = %d", code)
	}
	code, body = doJSON(t, http.MethodGet, srv.URL+"/api/run-measurements/"+other, nil)
	var missingCost runMeasurementAggregate
	if err := json.Unmarshal(body, &missingCost); code != http.StatusOK || err != nil || !missingCost.Costs["unknown"].Missing {
		t.Fatalf("missing cost aggregate = %d %s (%v)", code, body, err)
	}
	emptyTrace := "01900000000070008000000000000003"
	code, body = doJSON(t, http.MethodGet, srv.URL+"/api/run-measurements/"+emptyTrace, nil)
	var empty runMeasurementAggregate
	if err := json.Unmarshal(body, &empty); code != http.StatusOK || err != nil || empty.MeasurementCount != 0 || len(empty.Missing) != 6 {
		t.Fatalf("empty aggregate = %d %s (%v)", code, body, err)
	}
}

func ptrInt64(value int64) *int64       { return &value }
func ptrFloat64(value float64) *float64 { return &value }
