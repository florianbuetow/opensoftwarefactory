package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestManagementHTTPFailureResponses(t *testing.T) {
	workflows := storeWorkflows(t, sampleConfig)
	for name, index := range map[string]*httptest.Server{
		"refused": httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad filter"})
		})),
		"unreachable": nil,
	} {
		t.Run(name, func(t *testing.T) {
			url := "http://127.0.0.1:1"
			client := http.DefaultClient
			if index != nil {
				defer index.Close()
				url, client = index.URL, index.Client()
			}
			s := &server{workflows: workflows, sqldbURL: url, httpClient: client, sqldbTimeout: time.Second, maxBodyBytes: testMaxBodyBytes, logger: slog.New(slog.DiscardHandler), limits: testOperationalLimits()}
			srv := httptest.NewServer(s.routes())
			defer srv.Close()
			code, _ := call(t, http.MethodGet, srv.URL+"/api/runs", "")
			want := http.StatusBadRequest
			if name == "unreachable" {
				want = http.StatusBadGateway
			}
			if code != want {
				t.Fatalf("list = %d, want %d", code, want)
			}
		})
	}
	s := &server{workflows: workflows, maxBodyBytes: testMaxBodyBytes, logger: slog.New(slog.DiscardHandler), limits: testOperationalLimits()}
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	for body, want := range map[string]int{
		`{bad`:                      http.StatusBadRequest,
		`{"steps":[]} {"steps":[]}`: http.StatusBadRequest,
		`{"steps":[{"id":"a","service":"agent","agent":"x"}]}`: http.StatusUnprocessableEntity,
	} {
		if code, _ := call(t, http.MethodPost, srv.URL+"/api/workflows/candidate/validate", body); code != want {
			t.Errorf("validate %q = %d, want %d", body, code, want)
		}
	}
	for path := range map[string]bool{"/api/schedules": true, "/api/intake/bindings": true} {
		if code, _ := call(t, http.MethodGet, srv.URL+path, ""); code != http.StatusServiceUnavailable {
			t.Errorf("%s = %d", path, code)
		}
	}
}
