package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func newTestServer(t *testing.T, blobs string) *httptest.Server {
	raw, err := loadConfig("../../infra/kubernetes/base/sqldb/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := raw.resolve()
	if err != nil {
		t.Fatal(err)
	}
	return newTestServerWithConfig(t, blobs, &cfg)
}

func newTestServerWithConfig(t *testing.T, blobs string, cfg *resolvedConfig) *httptest.Server {
	t.Helper()
	db, err := openDB(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s := &service{
		db:     db,
		blobs:  blobs,
		http:   http.DefaultClient,
		log:    slog.New(slog.NewJSONHandler(io.Discard, nil)),
		config: *cfg,
	}
	srv := httptest.NewServer(s.routes())
	t.Cleanup(srv.Close)
	return srv
}

func doJSON(t *testing.T, method, url string, body any) (status int, data []byte) {
	t.Helper()
	var r io.Reader = http.NoBody
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err = io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, data
}

func TestLoadConfig(t *testing.T) {
	cfg, err := loadConfig("../../infra/kubernetes/base/sqldb/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := cfg.resolve()
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Runs.DefaultLimit != 10000 || resolved.Runs.MaxLimit != 10000 {
		t.Fatalf("run limits = %+v", resolved.Runs)
	}
	if resolved.Measurements.DefaultPageSize != 100 || resolved.Measurements.MaxPageSize != 1000 {
		t.Fatalf("measurement limits = %+v", resolved.Measurements)
	}
	if resolved.Configurations.DefaultPageSize != 100 || resolved.Configurations.MaxPageSize != 1000 {
		t.Fatalf("configuration limits = %+v", resolved.Configurations)
	}
	if resolved.Server.ReadHeaderTimeout != 10*time.Second || resolved.Server.IdleTimeout != 60*time.Second || resolved.Server.ShutdownTimeout != 10*time.Second || resolved.Server.MaxBodyBytes != 4<<20 {
		t.Fatalf("server config = %+v", resolved.Server)
	}
	if resolved.Backfill.RetryInterval != 3*time.Second || resolved.Backfill.HTTPTimeout != 30*time.Second || resolved.Backfill.MaxListBytes != 16<<20 || resolved.Backfill.MaxBlobBytes != 4<<20 {
		t.Fatalf("backfill config = %+v", resolved.Backfill)
	}

	validExtra := "server:\n  read_header_timeout_seconds: 10\n  idle_timeout_seconds: 60\n  shutdown_timeout_seconds: 10\n  max_body_bytes: 4194304\nbackfill:\n  retry_interval_seconds: 3\n  http_timeout_seconds: 30\n  max_list_bytes: 16777216\n  max_blob_bytes: 4194304\n"
	validBase := "runs:\n  default_limit: 10\n  max_limit: 20\nmeasurements:\n  default_page_size: 10\n  max_page_size: 20\nconfigurations:\n  default_page_size: 10\n  max_page_size: 20\n"
	for _, test := range []struct {
		name       string
		body       string
		missingKey string
	}{
		{"missing runs", "measurements:\n  default_page_size: 10\n  max_page_size: 20\nconfigurations:\n  default_page_size: 10\n  max_page_size: 20\n" + validExtra, "runs.default_limit"},
		{"missing run max", "runs:\n  default_limit: 10\nmeasurements:\n  default_page_size: 10\n  max_page_size: 20\n" + validExtra, "runs.max_limit"},
		{"missing measurements", "runs:\n  default_limit: 10\n  max_limit: 20\nconfigurations:\n  default_page_size: 10\n  max_page_size: 20\n" + validExtra, "measurements.default_page_size"},
		{"missing configurations", "runs:\n  default_limit: 10\n  max_limit: 20\nmeasurements:\n  default_page_size: 10\n  max_page_size: 20\n" + validExtra, "configurations.default_page_size"},
		{"missing measurement max", "runs:\n  default_limit: 10\n  max_limit: 20\nmeasurements:\n  default_page_size: 10\n" + validExtra, "measurements.max_page_size"},
		{"zero run default", "runs:\n  default_limit: 0\n  max_limit: 20\nmeasurements:\n  default_page_size: 10\n  max_page_size: 20\n" + validExtra, ""},
		{"inverted run limits", "runs:\n  default_limit: 21\n  max_limit: 20\nmeasurements:\n  default_page_size: 10\n  max_page_size: 20\n" + validExtra, ""},
		{"inverted measurement limits", "runs:\n  default_limit: 10\n  max_limit: 20\nmeasurements:\n  default_page_size: 21\n  max_page_size: 20\n" + validExtra, ""},
		{"overflowing measurement limit", fmt.Sprintf("runs:\n  default_limit: 10\n  max_limit: 20\nmeasurements:\n  default_page_size: 21\n  max_page_size: %d\n%s", math.MaxInt, validExtra), ""},
		{"missing server", validBase, "server.read_header_timeout_seconds"},
		{"missing backfill", validBase + "server:\n  read_header_timeout_seconds: 10\n  idle_timeout_seconds: 60\n  shutdown_timeout_seconds: 10\n  max_body_bytes: 4194304\n", "backfill.retry_interval_seconds"},
		{"zero backfill max blob", validBase + strings.Replace(validExtra, "max_blob_bytes: 4194304", "max_blob_bytes: 0", 1), ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(test.body), 0o600); err != nil {
				t.Fatal(err)
			}
			raw, err := loadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = raw.resolve(); err == nil {
				t.Fatal("resolve unexpectedly succeeded")
			} else if test.missingKey != "" && !strings.Contains(err.Error(), test.missingKey) {
				t.Fatalf("error %q does not name %s", err, test.missingKey)
			}
		})
	}
	for _, body := range []string{"", "runs:\n  default_limit: 10\n  max_limit: 20\n  extra: 30\nmeasurements:\n  default_page_size: 10\n  max_page_size: 20\n"} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(path); err == nil {
			t.Fatal("loadConfig unexpectedly succeeded")
		}
	}
	if _, err := loadConfig(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Fatal("loadConfig of missing file unexpectedly succeeded")
	}
}

func TestOpenDBOnDiskAndHelpers(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sub", "factory.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		"completed":  "Completed",
		"failed":     "Failed",
		"blocked":    "Blocked",
		"cancelled":  "Cancelled",
		"terminated": "Terminated",
		"timed_out":  "TimedOut",
		"running":    "Running",
		"custom":     "custom",
	} {
		if got := titleStatus(in); got != want {
			t.Fatalf("titleStatus(%q) = %q, want %q", in, got, want)
		}
	}
	for _, bad := range []string{"", "abc", "1.2.3", "1e10", "-1", strings.Repeat("9", 65)} {
		if _, ok := parseDecimal(bad); ok {
			t.Fatalf("parseDecimal(%q) unexpectedly succeeded", bad)
		}
	}
	if r, ok := parseDecimal("0.00"); !ok || decimalString(r) != "0" {
		t.Fatalf("decimalString(0.00) = %v %v", r, ok)
	}
	t.Setenv("SQLDB_UNSET_TEST_VAR", "")
	if _, err := requiredEnv("SQLDB_UNSET_TEST_VAR"); err == nil {
		t.Fatal("expected error for unset requiredEnv")
	}
	t.Setenv("SQLDB_SET_TEST_VAR", "val")
	if got, err := requiredEnv("SQLDB_SET_TEST_VAR"); err != nil || got != "val" {
		t.Fatalf("requiredEnv set = (%q, %v)", got, err)
	}
}

func TestConfigReferencesReplaceAndQueryByExactTarget(t *testing.T) {
	srv := newTestServer(t, "")
	source := ConfigIdentity{Kind: "agent", Name: "reviewer", Version: "v2"}
	skill := ConfigIdentity{Kind: "skill", Name: "git", Version: "v3"}
	policy := ConfigIdentity{Kind: "policy", Name: "security", Version: "v1"}
	for _, identity := range []ConfigIdentity{source, skill, policy} {
		if status, raw := doJSON(t, http.MethodPut, srv.URL+"/api/config-versions", ConfigVersionRow{ConfigIdentity: identity}); status != http.StatusOK {
			t.Fatalf("index %+v = %d %s", identity, status, raw)
		}
	}
	status, raw := doJSON(t, http.MethodPut, srv.URL+"/api/config-references", configReferencesRequest{Source: source, Targets: []ConfigIdentity{skill, policy, skill}})
	if status != http.StatusOK || !strings.Contains(string(raw), `"targets":2`) {
		t.Fatalf("put = %d %s", status, raw)
	}
	status, raw = doJSON(t, http.MethodGet, srv.URL+"/api/config-dependents?kind=skill&name=git&version=v3", nil)
	if status != http.StatusOK {
		t.Fatalf("get = %d %s", status, raw)
	}
	var got struct {
		References []ConfigReference `json:"references"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.References) != 1 || got.References[0].Source != source || got.References[0].Target != skill {
		t.Fatalf("references = %+v", got.References)
	}
	status, raw = doJSON(t, http.MethodGet, srv.URL+"/api/config-dependencies?kind=agent&name=reviewer&version=v2", nil)
	if status != http.StatusOK || !strings.Contains(string(raw), `"target":{"kind":"policy","name":"security","version":"v1"}`) || !strings.Contains(string(raw), `"target":{"kind":"skill","name":"git","version":"v3"}`) {
		t.Fatalf("dependencies = %d %s", status, raw)
	}
	if status, raw = doJSON(t, http.MethodPut, srv.URL+"/api/config-references", configReferencesRequest{Source: source, Targets: []ConfigIdentity{policy}}); status != http.StatusOK {
		t.Fatalf("replace = %d %s", status, raw)
	}
	status, raw = doJSON(t, http.MethodGet, srv.URL+"/api/config-dependents?kind=skill&name=git&version=v3", nil)
	if status != http.StatusOK || !strings.Contains(string(raw), `"references":[]`) {
		t.Fatalf("removed edge = %d %s", status, raw)
	}
}

func TestMutableSourcesReferenceOnlyActiveImmutableTargets(t *testing.T) {
	srv := newTestServer(t, "")
	target := ConfigIdentity{Kind: "workflow", Name: "review", Version: "v1"}
	if status, raw := doJSON(t, http.MethodPut, srv.URL+"/api/config-versions", ConfigVersionRow{ConfigIdentity: target}); status != http.StatusOK {
		t.Fatalf("index = %d %s", status, raw)
	}
	for _, kind := range []string{"run", "schedule", "binding"} {
		source := ConfigIdentity{Kind: kind, Name: kind + "-1", Version: "v1"}
		if status, raw := doJSON(t, http.MethodPut, srv.URL+"/api/config-references", configReferencesRequest{Source: source, Targets: []ConfigIdentity{target}}); status != http.StatusOK {
			t.Fatalf("%s source = %d %s", kind, status, raw)
		}
	}
	if status, raw := doJSON(t, http.MethodPut, srv.URL+"/api/config-references", configReferencesRequest{Source: ConfigIdentity{Kind: "run", Name: "r", Version: "v1"}, Targets: []ConfigIdentity{{Kind: "schedule", Name: "s", Version: "v1"}}}); status != http.StatusBadRequest {
		t.Fatalf("mutable target = %d %s", status, raw)
	}
}

func TestConfigReferencesRejectInvalidIdentitiesWithoutMutation(t *testing.T) {
	srv := newTestServer(t, "")
	valid := ConfigIdentity{Kind: "agent", Name: "reviewer", Version: "v1"}
	for name, body := range map[string]configReferencesRequest{
		"source": {Source: ConfigIdentity{Kind: "unknown", Name: "x", Version: "v1"}},
		"target": {Source: valid, Targets: []ConfigIdentity{{Kind: "skill", Name: "", Version: "v1"}}},
		"self":   {Source: valid, Targets: []ConfigIdentity{valid}},
	} {
		t.Run(name, func(t *testing.T) {
			if status, raw := doJSON(t, http.MethodPut, srv.URL+"/api/config-references", body); status != http.StatusBadRequest {
				t.Fatalf("put = %d %s", status, raw)
			}
		})
	}
	for _, query := range []string{"", "?kind=skill&name=git", "?kind=bad&name=git&version=v1"} {
		if status, raw := doJSON(t, http.MethodGet, srv.URL+"/api/config-dependents"+query, nil); status != http.StatusBadRequest {
			t.Fatalf("query %q = %d %s", query, status, raw)
		}
	}
}

func TestConfigVersionIndexReturnsBoundedEntryPages(t *testing.T) {
	srv := newTestServer(t, "")
	for _, row := range []ConfigVersionRow{
		{ConfigIdentity: ConfigIdentity{Kind: "agent", Name: "alpha", Version: "v1"}, Created: "2026-01-01T00:00:00Z", Creator: "seed"},
		{ConfigIdentity: ConfigIdentity{Kind: "agent", Name: "alpha", Version: "v2"}, Created: "2026-01-02T00:00:00Z", Creator: "tool-gateway"},
		{ConfigIdentity: ConfigIdentity{Kind: "agent", Name: "beta", Version: "v1"}},
		{ConfigIdentity: ConfigIdentity{Kind: "agent", Name: "gamma", Version: "v1"}},
		{ConfigIdentity: ConfigIdentity{Kind: "skill", Name: "alpha", Version: "v1"}},
	} {
		if status, raw := doJSON(t, http.MethodPut, srv.URL+"/api/config-versions", row); status != http.StatusOK {
			t.Fatalf("put %+v = %d %s", row, status, raw)
		}
	}
	status, raw := doJSON(t, http.MethodGet, srv.URL+"/api/config-entries?kind=agent&limit=2", nil)
	if status != http.StatusOK || !strings.Contains(string(raw), `"next_cursor":"beta"`) || !strings.Contains(string(raw), `"latest":"v2"`) || strings.Contains(string(raw), `"name":"gamma"`) {
		t.Fatalf("first page = %d %s", status, raw)
	}
	status, raw = doJSON(t, http.MethodGet, srv.URL+"/api/config-entries?kind=agent&limit=2&cursor=beta", nil)
	if status != http.StatusOK || !strings.Contains(string(raw), `"name":"gamma"`) || !strings.Contains(string(raw), `"query_complete":true`) {
		t.Fatalf("second page = %d %s", status, raw)
	}
	if status, raw = doJSON(t, http.MethodDelete, srv.URL+"/api/config-versions?kind=agent&name=alpha&version=v2", nil); status != http.StatusNoContent {
		t.Fatalf("delete = %d %s", status, raw)
	}
	status, raw = doJSON(t, http.MethodGet, srv.URL+"/api/config-entries?kind=agent&limit=1", nil)
	if status != http.StatusOK || !strings.Contains(string(raw), `"latest":"v1"`) {
		t.Fatalf("after delete = %d %s", status, raw)
	}
	for _, query := range []string{"?kind=bad", "?kind=agent&limit=0", "?kind=agent&limit=1001"} {
		if status, raw = doJSON(t, http.MethodGet, srv.URL+"/api/config-entries"+query, nil); status != http.StatusBadRequest {
			t.Fatalf("invalid %s = %d %s", query, status, raw)
		}
	}
}

func TestConfigRetirementIsAllOrNothingAndPreservesVersionHead(t *testing.T) {
	srv := newTestServer(t, "")
	v1 := ConfigIdentity{Kind: "agent", Name: "reviewer", Version: "v1"}
	v2 := ConfigIdentity{Kind: "agent", Name: "reviewer", Version: "v2"}
	for _, identity := range []ConfigIdentity{v1, v2} {
		if status, raw := doJSON(t, http.MethodPut, srv.URL+"/api/config-versions", ConfigVersionRow{ConfigIdentity: identity}); status != http.StatusOK {
			t.Fatalf("index %+v = %d %s", identity, status, raw)
		}
	}
	run := ConfigIdentity{Kind: "run", Name: "trace", Version: "execution"}
	if status, raw := doJSON(t, http.MethodPut, srv.URL+"/api/config-references", configReferencesRequest{Source: run, Targets: []ConfigIdentity{v2}}); status != http.StatusOK {
		t.Fatalf("reference = %d %s", status, raw)
	}
	retirement := configRetirementRequest{RetirementID: "retire-1", Versions: []ConfigIdentity{v1, v2}}
	if status, raw := doJSON(t, http.MethodPost, srv.URL+"/api/config-retirements/prepare", retirement); status != http.StatusConflict {
		t.Fatalf("referenced prepare = %d %s", status, raw)
	}
	for _, identity := range []ConfigIdentity{v1, v2} {
		status, raw := doJSON(t, http.MethodGet, srv.URL+"/api/config-version-state?kind=agent&name=reviewer&version="+identity.Version, nil)
		if status != http.StatusOK || !strings.Contains(string(raw), `"state":"active"`) {
			t.Fatalf("state after refused batch = %d %s", status, raw)
		}
	}
	if status, raw := doJSON(t, http.MethodPut, srv.URL+"/api/config-references", configReferencesRequest{Source: run, Targets: []ConfigIdentity{}}); status != http.StatusOK {
		t.Fatalf("clear reference = %d %s", status, raw)
	}
	if status, raw := doJSON(t, http.MethodPost, srv.URL+"/api/config-retirements/prepare", retirement); status != http.StatusOK {
		t.Fatalf("prepare = %d %s", status, raw)
	}
	if status, raw := doJSON(t, http.MethodPut, srv.URL+"/api/config-references", configReferencesRequest{Source: run, Targets: []ConfigIdentity{v1}}); status != http.StatusConflict {
		t.Fatalf("reference while retiring = %d %s", status, raw)
	}
	if status, raw := doJSON(t, http.MethodPost, srv.URL+"/api/config-retirements/commit", retirement); status != http.StatusOK {
		t.Fatalf("commit = %d %s", status, raw)
	}
	if status, raw := doJSON(t, http.MethodPut, srv.URL+"/api/config-versions", ConfigVersionRow{ConfigIdentity: v2}); status != http.StatusConflict {
		t.Fatalf("retired rewrite = %d %s", status, raw)
	}
	status, raw := doJSON(t, http.MethodGet, srv.URL+"/api/config-version-head?kind=agent&name=reviewer", nil)
	if status != http.StatusOK || !strings.Contains(string(raw), `"head":2`) {
		t.Fatalf("head = %d %s", status, raw)
	}
	status, raw = doJSON(t, http.MethodGet, srv.URL+"/api/config-versions?kind=agent&name=reviewer", nil)
	if status != http.StatusOK || !strings.Contains(string(raw), `"versions":[]`) {
		t.Fatalf("active versions = %d %s", status, raw)
	}
}

func TestConfigRetirementAbortRestoresAllVersions(t *testing.T) {
	srv := newTestServer(t, "")
	version := ConfigIdentity{Kind: "skill", Name: "git", Version: "v4"}
	if status, raw := doJSON(t, http.MethodPut, srv.URL+"/api/config-versions", ConfigVersionRow{ConfigIdentity: version}); status != http.StatusOK {
		t.Fatalf("index = %d %s", status, raw)
	}
	retirement := configRetirementRequest{RetirementID: "retire-abort", Versions: []ConfigIdentity{version}}
	if status, raw := doJSON(t, http.MethodPost, srv.URL+"/api/config-retirements/prepare", retirement); status != http.StatusOK {
		t.Fatalf("prepare = %d %s", status, raw)
	}
	if status, raw := doJSON(t, http.MethodPost, srv.URL+"/api/config-retirements/abort", retirement); status != http.StatusOK {
		t.Fatalf("abort = %d %s", status, raw)
	}
	status, raw := doJSON(t, http.MethodGet, srv.URL+"/api/config-version-state?kind=skill&name=git&version=v4", nil)
	if status != http.StatusOK || !strings.Contains(string(raw), `"state":"active"`) {
		t.Fatalf("state = %d %s", status, raw)
	}
}

func TestReferenceRegistrationRacesRetirementWithoutBreakingIntegrity(t *testing.T) {
	srv := newTestServer(t, "")
	target := ConfigIdentity{Kind: "workflow", Name: "review", Version: "v1"}
	if status, raw := doJSON(t, http.MethodPut, srv.URL+"/api/config-versions", ConfigVersionRow{ConfigIdentity: target}); status != http.StatusOK {
		t.Fatalf("index = %d %s", status, raw)
	}
	retirement := configRetirementRequest{RetirementID: "race-retirement", Versions: []ConfigIdentity{target}}
	reference := configReferencesRequest{Source: ConfigIdentity{Kind: "run", Name: "race-run", Version: "execution"}, Targets: []ConfigIdentity{target}}
	start := make(chan struct{})
	results := make(chan int, 2)
	request := func(path string, body any) {
		raw, err := json.Marshal(body)
		if err != nil {
			results <- 0
			return
		}
		<-start
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path, bytes.NewReader(raw))
		if err != nil {
			results <- 0
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			results <- 0
			return
		}
		status := resp.StatusCode
		if closeErr := resp.Body.Close(); closeErr != nil {
			results <- 0
			return
		}
		results <- status
	}
	go request("/api/config-retirements/prepare", retirement)
	go func() {
		raw, err := json.Marshal(reference)
		if err != nil {
			results <- 0
			return
		}
		<-start
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, srv.URL+"/api/config-references", bytes.NewReader(raw))
		if err != nil {
			results <- 0
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			results <- 0
			return
		}
		status := resp.StatusCode
		if closeErr := resp.Body.Close(); closeErr != nil {
			results <- 0
			return
		}
		results <- status
	}()
	close(start)
	first, second := <-results, <-results
	if (first == http.StatusOK) == (second == http.StatusOK) || (first != http.StatusConflict && second != http.StatusConflict) {
		t.Fatalf("race statuses = %d, %d; want one success and one conflict", first, second)
	}
}

func TestRunsLifecycleAndFilters(t *testing.T) {
	srv := newTestServer(t, "")

	if code, _ := doJSON(t, http.MethodGet, srv.URL+"/healthz", nil); code != http.StatusOK {
		t.Fatalf("healthz = %d", code)
	}
	if code, _ := doJSON(t, http.MethodPut, srv.URL+"/api/runs/t1", "{bad"); code != http.StatusBadRequest {
		t.Fatalf("bad json run = %d", code)
	}

	code, _ := doJSON(t, http.MethodPut, srv.URL+"/api/runs/t1", RunRow{
		Workflow: "demo/build", WorkflowVersion: 2, Started: "2026-11-27T01:00:00Z", Status: "Running", StartedBy: "flo", InputArtifact: "runs/t1/input",
	})
	if code != http.StatusOK {
		t.Fatalf("put start = %d", code)
	}
	// Partial finish update preserves workflow and started_at.
	code, _ = doJSON(t, http.MethodPut, srv.URL+"/api/runs/t1", RunRow{
		Status: "completed", Finished: "2026-11-27T01:05:00Z",
	})
	if code != http.StatusOK {
		t.Fatalf("put finish = %d", code)
	}
	code, data := doJSON(t, http.MethodGet, srv.URL+"/api/runs?started_after=2026-11-27T00:00:00Z&started_before=2026-11-27T02:00:00Z&workflow=demo/build&version=2&status=completed&limit=10", nil)
	if code != http.StatusOK {
		t.Fatalf("list runs = %d %s", code, data)
	}
	var listed struct {
		Runs []RunRow `json:"runs"`
	}
	if err := json.Unmarshal(data, &listed); err != nil || len(listed.Runs) != 1 {
		t.Fatalf("listed = %s %v", data, err)
	}
	if listed.Runs[0].TraceID != "t1" || listed.Runs[0].Workflow != "demo/build" || listed.Runs[0].Status != "Completed" || listed.Runs[0].Finished != "2026-11-27T01:05:00Z" {
		t.Fatalf("unexpected run row: %+v", listed.Runs[0])
	}
	if badCode, _ := doJSON(t, http.MethodGet, srv.URL+"/api/runs?limit=0", nil); badCode != http.StatusBadRequest {
		t.Fatalf("bad limit = %d", badCode)
	}
	if badCode, _ := doJSON(t, http.MethodGet, srv.URL+"/api/runs?version=0", nil); badCode != http.StatusBadRequest {
		t.Fatalf("bad version = %d", badCode)
	}
	for _, query := range []string{
		"?started_after=not-a-time",
		"?started_before=not-a-time",
		"?since=2026-11-27T00:00:00Z&started_after=2026-11-27T00:00:00Z",
		"?started_after=2026-11-28T00:00:00Z&started_before=2026-11-27T00:00:00Z",
	} {
		if badCode, body := doJSON(t, http.MethodGet, srv.URL+"/api/runs"+query, nil); badCode != http.StatusBadRequest {
			t.Fatalf("bad time query %s = %d %s", query, badCode, body)
		}
	}

	// Delete hides from GET /api/runs but preserves status for Metrics outcome joins.
	if delCode, _ := doJSON(t, http.MethodDelete, srv.URL+"/api/runs/t1", nil); delCode != http.StatusNoContent {
		t.Fatalf("delete = %d", delCode)
	}
	code, data = doJSON(t, http.MethodGet, srv.URL+"/api/runs", nil)
	if code != http.StatusOK {
		t.Fatalf("list after delete = %d", code)
	}
	_ = json.Unmarshal(data, &listed)
	if len(listed.Runs) != 0 {
		t.Fatalf("deleted run still listed: %+v", listed.Runs)
	}
}

func TestConfigReferenceRunMigrationUsesStableBoundedPages(t *testing.T) {
	srv := newTestServer(t, "")
	for _, trace := range []string{"trace-c", "trace-a", "trace-b"} {
		if status, raw := doJSON(t, http.MethodPut, srv.URL+"/api/runs/"+trace, RunRow{Workflow: "review", WorkflowVersion: 1, Started: "2026-01-01T00:00:00Z"}); status != http.StatusOK {
			t.Fatalf("put %s = %d %s", trace, status, raw)
		}
	}
	status, raw := doJSON(t, http.MethodGet, srv.URL+"/api/config-reference-migration/runs?limit=2", nil)
	if status != http.StatusOK || !strings.Contains(string(raw), `"trace_id":"trace-a"`) || !strings.Contains(string(raw), `"trace_id":"trace-b"`) || !strings.Contains(string(raw), `"next_cursor":"trace-b"`) || strings.Contains(string(raw), `"trace_id":"trace-c"`) {
		t.Fatalf("first page = %d %s", status, raw)
	}
	status, raw = doJSON(t, http.MethodGet, srv.URL+"/api/config-reference-migration/runs?limit=2&cursor=trace-b", nil)
	if status != http.StatusOK || !strings.Contains(string(raw), `"trace_id":"trace-c"`) || !strings.Contains(string(raw), `"next_cursor":""`) {
		t.Fatalf("second page = %d %s", status, raw)
	}
	if status, raw = doJSON(t, http.MethodGet, srv.URL+"/api/config-reference-migration/runs?limit=0", nil); status != http.StatusBadRequest {
		t.Fatalf("bad limit = %d %s", status, raw)
	}
}

func TestConfiguredListLimits(t *testing.T) {
	raw, err := loadConfig("../../infra/kubernetes/base/sqldb/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := raw.resolve()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Runs = resolvedRunLimits{DefaultLimit: 2, MaxLimit: 3}
	cfg.Measurements = resolvedMeasurementLimits{DefaultPageSize: 1, MaxPageSize: 2}
	srv := newTestServerWithConfig(t, "", &cfg)
	for i := 1; i <= 3; i++ {
		id := strconv.Itoa(i)
		if code, body := doJSON(t, http.MethodPut, srv.URL+"/api/runs/r"+id, RunRow{
			Workflow: "configured", Started: "2026-11-27T01:0" + id + ":00Z",
		}); code != http.StatusOK {
			t.Fatalf("put run %s = %d %s", id, code, body)
		}
		if code, body := doJSON(t, http.MethodPut, srv.URL+"/api/measurements/m"+id, MeasurementRow{
			Kind: "usage", TraceID: "r" + id, OccurredAt: "2026-11-27T01:0" + id + ":30Z",
		}); code != http.StatusOK {
			t.Fatalf("put measurement %s = %d %s", id, code, body)
		}
	}

	code, body := doJSON(t, http.MethodGet, srv.URL+"/api/runs", nil)
	var runs map[string][]RunRow
	if err := json.Unmarshal(body, &runs); code != http.StatusOK || err != nil || len(runs["runs"]) != 2 {
		t.Fatalf("default run limit = %d %s (%v)", code, body, err)
	}
	if code, body = doJSON(t, http.MethodGet, srv.URL+"/api/runs?limit=4", nil); code != http.StatusBadRequest || !strings.Contains(string(body), "between 1 and 3") {
		t.Fatalf("run maximum = %d %s", code, body)
	}

	code, body = doJSON(t, http.MethodGet, srv.URL+"/api/measurements", nil)
	var page map[string]json.RawMessage
	var measurements []MeasurementRow
	var nextCursor string
	if err := json.Unmarshal(body, &page); err == nil {
		err = json.Unmarshal(page["measurements"], &measurements)
		if err == nil {
			err = json.Unmarshal(page["next_cursor"], &nextCursor)
		}
		if code != http.StatusOK || err != nil || len(measurements) != 1 || nextCursor != "1" {
			t.Fatalf("default measurement page = %d %s (%v)", code, body, err)
		}
	} else {
		t.Fatalf("default measurement page = %d %s (%v)", code, body, err)
	}
	code, body = doJSON(t, http.MethodGet, srv.URL+"/api/measurements?cursor=1", nil)
	page, measurements, nextCursor = nil, nil, ""
	if err := json.Unmarshal(body, &page); err == nil {
		err = json.Unmarshal(page["measurements"], &measurements)
		if err == nil {
			err = json.Unmarshal(page["next_cursor"], &nextCursor)
		}
		if code != http.StatusOK || err != nil || len(measurements) != 1 || nextCursor != "2" {
			t.Fatalf("configured measurement cursor = %d %s (%v)", code, body, err)
		}
	} else {
		t.Fatalf("configured measurement cursor = %d %s (%v)", code, body, err)
	}
	if code, body = doJSON(t, http.MethodGet, srv.URL+"/api/measurements?limit=3", nil); code != http.StatusBadRequest || !strings.Contains(string(body), "between 1 and 2") {
		t.Fatalf("measurement maximum = %d %s", code, body)
	}
}

func TestMeasurementsConversionsAndSeries(t *testing.T) {
	srv := newTestServer(t, "")
	inTok, outTok, cachedTok, uncachedTok, reasonTok, dur := int64(100), int64(50), int64(20), int64(80), int64(10), int64(2500)
	score1, score2 := 0.8, 1.0
	okBool := true

	doJSON(t, http.MethodPut, srv.URL+"/api/runs/t-ok", RunRow{Workflow: "w/a", Started: "2026-11-27T01:00:00Z", Status: "Completed"})
	doJSON(t, http.MethodPut, srv.URL+"/api/runs/t-fail", RunRow{Workflow: "w/a", Started: "2026-11-27T01:10:00Z", Status: "Failed"})

	// Conversion validation & CRUD.
	if c, _ := doJSON(t, http.MethodPut, srv.URL+"/api/conversions", ConversionRow{FromCurrency: "USD"}); c != http.StatusBadRequest {
		t.Fatalf("bad conv = %d", c)
	}
	if c, _ := doJSON(t, http.MethodDelete, srv.URL+"/api/conversions?from_currency=USD", nil); c != http.StatusBadRequest {
		t.Fatalf("bad delete conv = %d", c)
	}
	doJSON(t, http.MethodPut, srv.URL+"/api/conversions", ConversionRow{FromCurrency: "USD", ToCurrency: "EUR", Rate: "0.9"})

	// Measurements & costs.
	doJSON(t, http.MethodPut, srv.URL+"/api/measurements/u1", MeasurementRow{
		Kind: "usage", TraceID: "t-ok", Workflow: "w/a", Agent: "a/1", Model: "m1", OccurredAt: "2026-11-27T01:01:00Z",
		InputTokens: &inTok, OutputTokens: &outTok, CachedInputTokens: &cachedTok, UncachedInputTokens: &uncachedTok, ReasoningTokens: &reasonTok, Status: "reported",
	})
	doJSON(t, http.MethodPut, srv.URL+"/api/costs/u1", CostRow{
		AmountNumerator: "10", AmountDenominator: "100", Currency: "USD", Status: "available", Generation: 2,
	})
	// Older generation must not overwrite newer cost.
	doJSON(t, http.MethodPut, srv.URL+"/api/costs/u1", CostRow{
		AmountNumerator: "999", AmountDenominator: "100", Currency: "USD", Status: "available", Generation: 1,
	})
	doJSON(t, http.MethodPut, srv.URL+"/api/measurements/u2", MeasurementRow{
		Kind: "usage", TraceID: "t-fail", Workflow: "w/a", Agent: "a/1", Model: "m1", OccurredAt: "2026-11-27T01:11:00Z",
		InputTokens: &inTok, OutputTokens: &outTok, Status: "reported",
	})
	doJSON(t, http.MethodPut, srv.URL+"/api/costs/u2", CostRow{
		AmountNumerator: "20", AmountDenominator: "100", Currency: "USD", Status: "available", Generation: 1,
	})
	doJSON(t, http.MethodPut, srv.URL+"/api/measurements/e1", MeasurementRow{
		Kind: "execution", TraceID: "t-ok", Workflow: "w/a", OccurredAt: "2026-11-27T01:05:00Z", DurationMS: &dur, Status: "reported",
	})
	doJSON(t, http.MethodPut, srv.URL+"/api/measurements/j1", MeasurementRow{
		Kind: "judge", TargetTraceID: "t-ok", ProducerTraceID: "t-judge", Agent: "judges/q", MetricName: "quality",
		OccurredAt: "2026-11-27T01:06:00Z", NumberValue: &score1, HasText: true, BoolValue: &okBool, Status: "reported",
	})
	doJSON(t, http.MethodPut, srv.URL+"/api/measurements/j2", MeasurementRow{
		Kind: "judge", TargetTraceID: "t-ok", ProducerTraceID: "t-judge", Agent: "judges/q", MetricName: "quality",
		OccurredAt: "2026-11-27T01:07:00Z", NumberValue: &score2, Status: "reported",
	})

	// List measurements with pagination and error paths.
	code, data := doJSON(t, http.MethodGet, srv.URL+"/api/measurements?kind=judge&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z&limit=1&cursor=0", nil)
	if code != http.StatusOK {
		t.Fatalf("list measurements = %d %s", code, data)
	}
	var mList struct {
		NextCursor   string           `json:"next_cursor"`
		Measurements []MeasurementRow `json:"measurements"`
	}
	if err := json.Unmarshal(data, &mList); err != nil || len(mList.Measurements) != 1 || mList.NextCursor != "1" {
		t.Fatalf("unexpected measurements list: %s", data)
	}
	if c, _ := doJSON(t, http.MethodGet, srv.URL+"/api/measurements?limit=0", nil); c != http.StatusBadRequest {
		t.Fatalf("bad limit = %d", c)
	}
	if c, _ := doJSON(t, http.MethodGet, srv.URL+"/api/measurements?cursor=-1", nil); c != http.StatusBadRequest {
		t.Fatalf("bad cursor = %d", c)
	}

	// Series validation errors.
	for _, q := range []string{
		"",
		"metric=cost&group_by=model&from=bad&to=2026-11-27T03:00:00Z",
		"metric=cost&group_by=model&from=2026-11-27T03:00:00Z&to=2026-11-27T01:00:00Z",
		"metric=cost&group_by=model&outcome=weird&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z",
		"metric=cost&group_by=bogus&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z",
		"metric=duration_ms&group_by=model&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z",
	} {
		if c, _ := doJSON(t, http.MethodGet, srv.URL+"/api/series?"+q, nil); c != http.StatusBadRequest {
			t.Fatalf("expected 400 for %q, got %d", q, c)
		}
	}

	// Cost in EUR filtered to completed runs: 0.10 USD * 0.9 = 0.09 EUR.
	code, data = doJSON(t, http.MethodGet, srv.URL+"/api/series?metric=cost&group_by=model&currency=EUR&outcome=completed&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z", nil)
	if code != http.StatusOK {
		t.Fatalf("cost series = %d %s", code, data)
	}
	var res struct {
		Series []seriesLine `json:"series"`
	}
	if err := json.Unmarshal(data, &res); err != nil || len(res.Series) != 1 || res.Series[0].ExactTotal.Decimal != "0.09" {
		t.Fatalf("unexpected cost series: %s", data)
	}

	// Token, duration, and judge quality metrics across groupings and failed outcome.
	for _, q := range []string{
		"metric=duration_ms&group_by=workflow&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z",
		"metric=input_tokens&group_by=agent&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z",
		"metric=output_tokens&group_by=run&outcome=failed&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z",
		"metric=cached_input_tokens&group_by=model&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z",
		"metric=uncached_input_tokens&group_by=workflow&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z",
		"metric=reasoning_tokens&group_by=model&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z",
		"metric=quality&group_by=run&outcome=completed&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z",
	} {
		if c, body := doJSON(t, http.MethodGet, srv.URL+"/api/series?"+q, nil); c != http.StatusOK {
			t.Fatalf("series %q = %d %s", q, c, body)
		}
	}

	// Delete conversion -> EUR conversion now missing for USD usage.
	if c, _ := doJSON(t, http.MethodDelete, srv.URL+"/api/conversions?from_currency=USD&to_currency=EUR", nil); c != http.StatusNoContent {
		t.Fatalf("delete conv = %d", c)
	}
	code, data = doJSON(t, http.MethodGet, srv.URL+"/api/series?metric=cost&group_by=workflow&currency=EUR&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z", nil)
	if code != http.StatusOK || !strings.Contains(string(data), `"missing":2`) {
		t.Fatalf("cost after delete conv = %d %s", code, data)
	}
}

func TestBackfillFromBlobstore(t *testing.T) {
	blobs := map[string]string{
		"runs/r1/run.json":                            `{"trace_id":"r1","workflow":"demo/a","workflow_version":1,"started":"2026-11-27T01:00:00Z","started_by":"flo","input_artifact":"runs/r1/input"}`,
		"runs/r1/metadata.json":                       `{"status":"completed","finished":"2026-11-27T01:02:00Z","error":""}`,
		"workflow-executions/exec1.json":              `{"trace_id":"r1","workflow":"demo/a","workflow_version":1,"started_at":"2026-11-27T01:00:00Z","closed_at":"2026-11-27T01:02:00Z","status":"completed"}`,
		"workflow-executions/exec-removed.json":       `{"trace_id":"r-old","workflow":"demo/a","workflow_version":1,"started_at":"2026-11-26T01:00:00Z","closed_at":"2026-11-26T01:02:00Z","status":"failed"}`,
		"measurement-config/conversions/usd-eur.json": `{"from_currency":"USD","to_currency":"EUR","rate":"0.9"}`,
		"measurements/usage/u1.json":                  `{"id":"u1","kind":"usage","trace_id":"r1","workflow":"demo/a","model":"m1","occurred_at":"2026-11-27T01:01:00Z","input_tokens":10,"output_tokens":5,"status":"reported"}`,
		"measurements/execution/e-old.json":           `{"id":"e-old","kind":"execution","trace_id":"01900000000070008000000000000009","workflow":"demo/a","occurred_at":"2026-11-27T01:01:00Z","duration_ms":7,"status":"reported"}`,
		"evaluation-sets/set-old.json":                `{"id":"set-old","name":"Old regression set","runs":[{"trace_id":"01900000000070008000000000000009"}]}`,
		"measurements/execution/e1.json":              `{"id":"e1","kind":"execution","trace_id":"r1","workflow":"demo/a","occurred_at":"2026-11-27T01:02:00Z","duration_ms":1200,"status":"reported"}`,
		"measurements/judge/j1.json":                  `{"id":"j1","kind":"judge","trace_id":"r1","workflow":"demo/a","metric_name":"notes","occurred_at":"2026-11-27T01:02:30Z","text_value":"detailed explanation stored in blobstore","status":"reported"}`,
		"measurement-costs/u1.json":                   `{"usage_id":"u1","amount_numerator":"1","amount_denominator":"10","currency":"USD","status":"available","generation":1}`,
	}
	blobSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/list/") {
			prefix := strings.TrimPrefix(r.URL.Path, "/list/")
			if prefix == "runs" {
				writeJSON(w, http.StatusOK, map[string]any{"directories": []string{"r1"}})
				return
			}
			objs := []map[string]string{}
			for k := range blobs {
				if strings.HasPrefix(k, prefix+"/") {
					objs = append(objs, map[string]string{"id": k})
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"objects": objs})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/blobs/") {
			id := strings.TrimPrefix(r.URL.Path, "/blobs/")
			if v, ok := blobs[id]; ok {
				_, _ = w.Write([]byte(v))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer blobSrv.Close()

	srv := newTestServer(t, blobSrv.URL)
	if code, body := doJSON(t, http.MethodPost, srv.URL+"/api/backfill", nil); code != http.StatusOK {
		t.Fatalf("backfill = %d %s", code, body)
	}
	if code, body := doJSON(t, http.MethodGet, srv.URL+"/api/run-measurements/01900000000070008000000000000009", nil); code != http.StatusOK || !strings.Contains(string(body), `"duration_ms":7`) {
		t.Fatalf("old measurement aggregate = %d %s", code, body)
	}
	if code, body := doJSON(t, http.MethodGet, srv.URL+"/api/run-retention/01900000000070008000000000000009", nil); code != http.StatusOK || !strings.Contains(string(body), `"retained":true`) {
		t.Fatalf("old evaluation set retention = %d %s", code, body)
	}
	code, data := doJSON(t, http.MethodGet, srv.URL+"/api/runs", nil)
	if code != http.StatusOK || !strings.Contains(string(data), `"trace_id":"r1"`) || strings.Contains(string(data), `"r-old"`) {
		t.Fatalf("runs after backfill = %d %s", code, data)
	}
	code, data = doJSON(t, http.MethodGet, srv.URL+"/api/measurements?kind=judge", nil)
	if code != http.StatusOK || !strings.Contains(string(data), `"has_text":true`) {
		t.Fatalf("backfilled judge measurement has_text = %d %s", code, data)
	}
	code, data = doJSON(t, http.MethodGet, srv.URL+"/api/series?metric=cost&group_by=workflow&currency=EUR&outcome=completed&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z", nil)
	if code != http.StatusOK || !strings.Contains(string(data), `"decimal":"0.09"`) {
		t.Fatalf("cost after backfill = %d %s", code, data)
	}

	// Error paths: blobstore 500 -> POST /api/backfill returns 502.
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failSrv.Close()
	srvFail := newTestServer(t, failSrv.URL)
	if c, _ := doJSON(t, http.MethodPost, srvFail.URL+"/api/backfill", nil); c != http.StatusBadGateway {
		t.Fatalf("backfill 500 = %d", c)
	}

	// Bad JSON & missing fields on write endpoints.
	if c, _ := doJSON(t, http.MethodPut, srv.URL+"/api/measurements/m-bad", "{bad"); c != http.StatusBadRequest {
		t.Fatalf("bad measurement json = %d", c)
	}
	if c, _ := doJSON(t, http.MethodPut, srv.URL+"/api/costs/c-bad", "{bad"); c != http.StatusBadRequest {
		t.Fatalf("bad cost json = %d", c)
	}
	if c, _ := doJSON(t, http.MethodPut, srv.URL+"/api/conversions", "{bad"); c != http.StatusBadRequest {
		t.Fatalf("bad conv json = %d", c)
	}
	// Missing/unavailable cost rows increment missing count cleanly.
	doJSON(t, http.MethodPut, srv.URL+"/api/measurements/u-miss", MeasurementRow{
		Kind: "usage", TraceID: "r1", Workflow: "demo/a", Model: "m1", OccurredAt: "2026-11-27T01:03:00Z", Status: "reported",
	})
	doJSON(t, http.MethodPut, srv.URL+"/api/costs/u-miss", CostRow{
		AmountNumerator: "bad", AmountDenominator: "0", Currency: "USD", Status: "available", Generation: 1,
	})
	doJSON(t, http.MethodPut, srv.URL+"/api/measurements/u-unavail", MeasurementRow{
		Kind: "usage", TraceID: "r1", Workflow: "demo/a", Model: "m1", OccurredAt: "2026-11-27T01:04:00Z", Status: "reported",
	})
	doJSON(t, http.MethodPut, srv.URL+"/api/costs/u-unavail", CostRow{
		Status: "unavailable", Generation: 1,
	})
	code, data = doJSON(t, http.MethodGet, srv.URL+"/api/series?metric=cost&group_by=agent&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z", nil)
	if code != http.StatusOK || !strings.Contains(string(data), `"missing":3`) {
		t.Fatalf("cost missing counts = %d %s", code, data)
	}
	// Missing numeric values increment missing count cleanly.
	code, data = doJSON(t, http.MethodGet, srv.URL+"/api/series?metric=reasoning_tokens&group_by=workflow&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z", nil)
	if code != http.StatusOK || !strings.Contains(string(data), `"missing":3`) {
		t.Fatalf("numeric missing counts = %d %s", code, data)
	}
}

func TestBackfillLoopAndErrorPaths(t *testing.T) {
	// Empty 404 blobstore returns nil from backfillLoop cleanly.
	emptyBlobs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer emptyBlobs.Close()
	db, err := openDB(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig("../../infra/kubernetes/base/sqldb/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := cfg.resolve()
	if err != nil {
		t.Fatal(err)
	}
	s := &service{
		db:     db,
		blobs:  emptyBlobs.URL,
		http:   http.DefaultClient,
		log:    slog.New(slog.NewJSONHandler(io.Discard, nil)),
		config: resolved,
	}
	s.backfillLoop(t.Context())

	// Closed DB exercises 500 error paths across handlers cleanly.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	for _, tc := range []struct {
		body         any
		method, path string
	}{
		{nil, http.MethodGet, "/api/runs"},
		{RunRow{Workflow: "w"}, http.MethodPut, "/api/runs/t1"},
		{nil, http.MethodDelete, "/api/runs/t1"},
		{nil, http.MethodGet, "/api/measurements"},
		{MeasurementRow{Kind: "usage"}, http.MethodPut, "/api/measurements/m1"},
		{CostRow{Status: "available"}, http.MethodPut, "/api/costs/u1"},
		{ConversionRow{FromCurrency: "USD", ToCurrency: "EUR", Rate: "0.9"}, http.MethodPut, "/api/conversions"},
		{nil, http.MethodDelete, "/api/conversions?from_currency=USD&to_currency=EUR"},
		{nil, http.MethodGet, "/api/series?metric=cost&group_by=model&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z"},
		{nil, http.MethodGet, "/api/series?metric=duration_ms&group_by=workflow&from=2026-11-27T00:00:00Z&to=2026-11-27T03:00:00Z"},
	} {
		if c, _ := doJSON(t, tc.method, srv.URL+tc.path, tc.body); c != http.StatusInternalServerError {
			t.Fatalf("%s %s on closed db = %d, want 500", tc.method, tc.path, c)
		}
	}
}

func TestListRunsFiltersBySource(t *testing.T) {
	srv := newTestServer(t, "")
	for _, r := range []RunRow{
		{TraceID: "t1", Workflow: "ops/triage", WorkflowVersion: 1, Started: "2026-12-01T08:00:00Z", Status: "Completed", StartedBy: "scheduler", Source: "schedule:s1"},
		{TraceID: "t2", Workflow: "ops/triage", WorkflowVersion: 1, Started: "2026-12-01T09:00:00Z", Status: "Failed", StartedBy: "scheduler", Source: "schedule:s1"},
		{TraceID: "t3", Workflow: "ops/triage", WorkflowVersion: 1, Started: "2026-12-01T10:00:00Z", Status: "Completed", StartedBy: "scheduler", Source: "schedule:s2"},
		{TraceID: "t4", Workflow: "ops/triage", WorkflowVersion: 1, Started: "2026-12-01T11:00:00Z", Status: "Completed", StartedBy: "flo", Source: ""},
	} {
		if code, body := doJSON(t, http.MethodPut, srv.URL+"/api/runs/"+r.TraceID, r); code != http.StatusOK {
			t.Fatalf("put %s = %d %s", r.TraceID, code, body)
		}
	}
	code, data := doJSON(t, http.MethodGet, srv.URL+"/api/runs?source=schedule:s1", nil)
	if code != http.StatusOK {
		t.Fatalf("get runs by source = %d %s", code, data)
	}
	var out struct {
		Runs []RunRow `json:"runs"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Runs) != 2 || out.Runs[0].TraceID != "t2" || out.Runs[1].TraceID != "t1" {
		t.Fatalf("filtered runs = %+v", out.Runs)
	}
}
