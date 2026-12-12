package main

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestEvaluationSetRetentionIsKeyedAndReplacedAtomically(t *testing.T) {
	srv := newTestServer(t, "")
	left := catalogTestTrace
	right := "01900000000070008000000000000002"
	set := evaluationSetIndex{ID: "set-1", Name: "Regression", RunIDs: []string{left, left}}
	if code, body := doJSON(t, http.MethodPut, srv.URL+"/api/evaluation-sets/set-1", set); code != http.StatusOK {
		t.Fatalf("put set = %d %s", code, body)
	}
	assertRetention(t, srv.URL, left, true, 1)
	assertRetention(t, srv.URL, right, false, 0)

	set.RunIDs = []string{right}
	if code, body := doJSON(t, http.MethodPut, srv.URL+"/api/evaluation-sets/set-1", set); code != http.StatusOK {
		t.Fatalf("replace set = %d %s", code, body)
	}
	assertRetention(t, srv.URL, left, false, 0)
	assertRetention(t, srv.URL, right, true, 1)

	if code, body := doJSON(t, http.MethodDelete, srv.URL+"/api/evaluation-sets/set-1", nil); code != http.StatusNoContent {
		t.Fatalf("delete set = %d %s", code, body)
	}
	assertRetention(t, srv.URL, right, false, 0)
}

func assertRetention(t *testing.T, base, trace string, retained bool, count int) {
	t.Helper()
	code, body := doJSON(t, http.MethodGet, base+"/api/run-retention/"+trace, nil)
	var got struct {
		EvaluationSets []map[string]string `json:"evaluation_sets"`
		Retained       bool                `json:"retained"`
	}
	if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil || got.Retained != retained || len(got.EvaluationSets) != count {
		t.Fatalf("retention %s = %d %s (%v)", trace, code, body, err)
	}
}
