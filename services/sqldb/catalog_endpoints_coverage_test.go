package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const catalogTestTrace = "01900000000070008000000000000001"

func TestCatalogEndpointsCoverSuccessAndValidationFailures(t *testing.T) {
	srv := newTestServer(t, "")
	for _, path := range []string{
		"/api/config-versions",
		"/api/config-versions?kind=run&name=x",
		"/api/config-entries",
		"/api/config-entries?kind=agent&limit=0",
		"/api/config-version-head",
		"/api/config-version-state",
		"/api/config-dependencies",
		"/api/config-dependents",
	} {
		if code, _ := doJSON(t, http.MethodGet, srv.URL+path, nil); code != http.StatusBadRequest {
			t.Errorf("GET %s = %d", path, code)
		}
	}
	if code, problem := rawRequest(t, http.MethodPut, srv.URL+"/api/config-versions", "{"); code != http.StatusBadRequest || !strings.Contains(string(problem), `"error"`) {
		t.Fatalf("malformed config version = %d", code)
	}
	row := ConfigVersionRow{ConfigIdentity: ConfigIdentity{Kind: "agent", Name: "test/reviewer", Version: "v1"}, Created: "2026-01-01T00:00:00Z", Creator: "test"}
	if code, body := doJSON(t, http.MethodPut, srv.URL+"/api/config-versions", row); code != http.StatusOK {
		t.Fatalf("put config version = %d %s", code, body)
	}
	for _, path := range []string{
		"/api/config-versions?kind=agent&name=test/reviewer",
		"/api/config-entries?kind=agent&limit=1",
		"/api/config-version-head?kind=agent&name=test/reviewer",
		"/api/config-version-state?kind=agent&name=test/reviewer&version=v1",
	} {
		if code, body := doJSON(t, http.MethodGet, srv.URL+path, nil); code != http.StatusOK {
			t.Errorf("GET %s = %d %s", path, code, body)
		}
	}
	if code, _ := doJSON(t, http.MethodGet, srv.URL+"/api/config-version-state?kind=agent&name=test/reviewer&version=v9", nil); code != http.StatusNotFound {
		t.Fatalf("missing state = %d", code)
	}
	if code, _ := doJSON(t, http.MethodDelete, srv.URL+"/api/config-versions?kind=agent&name=test/reviewer&version=v9", nil); code != http.StatusNotFound {
		t.Fatalf("missing delete = %d", code)
	}

	badRetirements := []configRetirementRequest{
		{},
		{RetirementID: "r1", Versions: []ConfigIdentity{{Kind: "agent", Name: "", Version: "v1"}}},
		{RetirementID: "r1", Versions: []ConfigIdentity{row.ConfigIdentity, row.ConfigIdentity}},
	}
	for _, body := range badRetirements {
		if code, _ := doJSON(t, http.MethodPost, srv.URL+"/api/config-retirements/prepare", body); code != http.StatusBadRequest {
			t.Errorf("bad retirement = %d", code)
		}
	}
	missing := configRetirementRequest{RetirementID: "r2", Versions: []ConfigIdentity{{Kind: "agent", Name: "missing", Version: "v1"}}}
	if code, _ := doJSON(t, http.MethodPost, srv.URL+"/api/config-retirements/prepare", missing); code != http.StatusNotFound {
		t.Fatalf("missing retirement = %d", code)
	}
	if code, _ := doJSON(t, http.MethodPost, srv.URL+"/api/config-retirements/commit", missing); code != http.StatusConflict {
		t.Fatalf("mismatched retirement = %d", code)
	}
	retirement := configRetirementRequest{RetirementID: "r3", Versions: []ConfigIdentity{row.ConfigIdentity}}
	if code, body := doJSON(t, http.MethodPost, srv.URL+"/api/config-retirements/prepare", retirement); code != http.StatusOK {
		t.Fatalf("prepare retirement = %d %s", code, body)
	}
	if code, body := doJSON(t, http.MethodPost, srv.URL+"/api/config-retirements/abort", retirement); code != http.StatusOK || !strings.Contains(string(body), `"state":"active"`) {
		t.Fatalf("abort retirement = %d %s", code, body)
	}
	retirement.RetirementID = "r4"
	if code, body := doJSON(t, http.MethodPost, srv.URL+"/api/config-retirements/prepare", retirement); code != http.StatusOK {
		t.Fatalf("second prepare = %d %s", code, body)
	}
	if code, body := doJSON(t, http.MethodPost, srv.URL+"/api/config-retirements/commit", retirement); code != http.StatusOK || !strings.Contains(string(body), `"state":"retired"`) {
		t.Fatalf("commit retirement = %d %s", code, body)
	}
	if code, _ := doJSON(t, http.MethodPut, srv.URL+"/api/config-versions", row); code != http.StatusConflict {
		t.Fatalf("retired version overwrite = %d", code)
	}
}

func TestEvaluationSetEndpointsCoverInvalidAndMissingInputs(t *testing.T) {
	srv := newTestServer(t, "")
	if code, problem := rawRequest(t, http.MethodPut, srv.URL+"/api/evaluation-sets/set-1", "{"); code != http.StatusBadRequest || !strings.Contains(string(problem), `"error"`) {
		t.Fatalf("malformed set = %d", code)
	}
	for _, set := range []evaluationSetIndex{
		{ID: "set-1"},
		{ID: "set-1", Name: "Regression", RunIDs: []string{"bad"}},
	} {
		if code, _ := doJSON(t, http.MethodPut, srv.URL+"/api/evaluation-sets/set-1", set); code != http.StatusBadRequest {
			t.Errorf("invalid set = %d", code)
		}
	}
	if code, _ := doJSON(t, http.MethodDelete, srv.URL+"/api/evaluation-sets/missing", nil); code != http.StatusNotFound {
		t.Fatalf("missing set delete = %d", code)
	}
	if code, _ := doJSON(t, http.MethodGet, srv.URL+"/api/run-retention/bad", nil); code != http.StatusBadRequest {
		t.Fatalf("invalid retention trace = %d", code)
	}
}

func TestNewIndexedEndpointsFailCleanlyWhenDatabaseIsClosed(t *testing.T) {
	raw, err := loadConfig("../../infra/kubernetes/base/sqldb/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	config, err := raw.resolve()
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	s := &service{db: db, log: slog.New(slog.NewJSONHandler(io.Discard, nil)), config: config}
	srv := httptest.NewServer(s.routes())
	t.Cleanup(srv.Close)
	trace := catalogTestTrace
	for _, request := range []struct {
		body   any
		method string
		path   string
	}{
		{evaluationSetIndex{ID: "set-1", Name: "Regression", RunIDs: []string{trace}}, http.MethodPut, "/api/evaluation-sets/set-1"},
		{nil, http.MethodDelete, "/api/evaluation-sets/set-1"},
		{nil, http.MethodGet, "/api/run-retention/" + trace},
		{nil, http.MethodGet, "/api/run-measurements/" + trace},
		{nil, http.MethodGet, "/api/config-version-head?kind=agent&name=x"},
		{nil, http.MethodGet, "/api/config-version-state?kind=agent&name=x&version=v1"},
		{nil, http.MethodGet, "/api/config-versions?kind=agent&name=x"},
		{nil, http.MethodGet, "/api/config-entries?kind=agent&limit=1"},
		{ConfigVersionRow{ConfigIdentity: ConfigIdentity{Kind: "agent", Name: "x", Version: "v1"}}, http.MethodPut, "/api/config-versions"},
		{nil, http.MethodDelete, "/api/config-versions?kind=agent&name=x&version=v1"},
		{configReferencesRequest{Source: ConfigIdentity{Kind: "agent", Name: "x", Version: "v1"}}, http.MethodPut, "/api/config-references"},
		{nil, http.MethodGet, "/api/config-dependencies?kind=agent&name=x&version=v1"},
		{nil, http.MethodGet, "/api/config-dependents?kind=agent&name=x&version=v1"},
		{configRetirementRequest{RetirementID: "r1", Versions: []ConfigIdentity{{Kind: "agent", Name: "x", Version: "v1"}}}, http.MethodPost, "/api/config-retirements/prepare"},
		{configRetirementRequest{RetirementID: "r1", Versions: []ConfigIdentity{{Kind: "agent", Name: "x", Version: "v1"}}}, http.MethodPost, "/api/config-retirements/commit"},
	} {
		if code, _ := doJSON(t, request.method, srv.URL+request.path, request.body); code != http.StatusInternalServerError {
			t.Errorf("%s %s = %d", request.method, request.path, code)
		}
	}
}

func rawRequest(t *testing.T, method, url, body string) (code int, payload []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			t.Errorf("closing response: %v", closeErr)
		}
	}()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, data
}
