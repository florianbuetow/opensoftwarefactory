package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFunctionBuildsDiagnosticsArtifactsAndReferences(t *testing.T) {
	rawCfg, err := loadConfig("../../infra/kubernetes/base/sqldb/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := rawCfg.resolve()
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s := &service{
		db:     db,
		http:   http.DefaultClient,
		log:    slog.New(slog.NewJSONHandler(io.Discard, nil)),
		config: cfg,
	}
	h := s.routes()

	// 1. Register workflow and function versions, then link via config references.
	for _, ver := range []string{
		`{"kind":"workflow","name":"test/demo","version":"v1","creator":"alice"}`,
		`{"kind":"function","name":"test/score","version":"v1","creator":"alice"}`,
	} {
		req := httptest.NewRequest(http.MethodPut, "/api/config-versions", bytes.NewBufferString(ver))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("putConfigVersion %s: HTTP %d: %s", ver, rec.Code, rec.Body.String())
		}
	}
	refBody := `{"source":{"kind":"workflow","name":"test/demo","version":"v1"},"targets":[{"kind":"function","name":"test/score","version":"v1"}]}`
	req := httptest.NewRequest(http.MethodPut, "/api/config-references", bytes.NewBufferString(refBody))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("putConfigReferences function target: HTTP %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Build artifact register / get / expired / delete.
	buildBody := `{"build_id":"b1","creator":"alice","draft_fingerprint":"fp1","object_id":"_function_builds/b1.wasm","wasm_sha256":"abc","wasm_size":1024,"metadata_object_id":"_function_builds/b1.meta.json","created_at":"2026-01-01T00:00:00Z","expires_at":"2026-01-01T00:10:00Z"}`
	req = httptest.NewRequest(http.MethodPost, "/api/function-builds", bytes.NewBufferString(buildBody))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("postFunctionBuild: HTTP %d: %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/function-builds/b1", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"_function_builds/b1.meta.json"`)) {
		t.Fatalf("getFunctionBuild: HTTP %d: %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/function-builds/expired?before=2026-01-02T00:00:00Z", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"b1"`)) {
		t.Fatalf("listExpiredFunctionBuilds: HTTP %d: %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodDelete, "/api/function-builds/b1", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("deleteFunctionBuild: HTTP %d", rec.Code)
	}

	// 3. Function diagnostics put / get / list.
	diagBody := `{"operation_id":"op-1","timestamp":"2026-01-01T00:00:00Z","severity":"error","phase":"execute","error_code":"guest_panic","object_id":"runs/t-1/diag-op-1.json","trace_id":"t-1","step_id":"s-1","outcome":"failed","duration_ms":12}`
	req = httptest.NewRequest(http.MethodPost, "/api/function-diagnostics", bytes.NewBufferString(diagBody))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("postFunctionDiagnostic: HTTP %d: %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/function-diagnostics/op-1", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"runs/t-1/diag-op-1.json"`)) {
		t.Fatalf("getFunctionDiagnostic: HTTP %d: %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/function-diagnostics?trace_id=t-1", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"op-1"`)) {
		t.Fatalf("listFunctionDiagnostics: HTTP %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Run artifacts registration & authorization.
	artBody := `{"object_id":"runs/t-1/produce","trace_id":"t-1","execution_id":"e-1","step_id":"produce","round":1,"creator":"agent:test/echo@v1"}`
	req = httptest.NewRequest(http.MethodPost, "/api/function-artifacts", bytes.NewBufferString(artBody))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("postRunArtifact: HTTP %d: %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/function-artifacts/authorize?trace_id=t-1&object_id=runs/t-1/produce", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var authResp struct {
		Authorized bool `json:"authorized"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &authResp)
	if !authResp.Authorized {
		t.Fatalf("expected authorized=true, got %s", rec.Body.String())
	}

	// Foreign trace must not be authorized.
	req = httptest.NewRequest(http.MethodGet, "/api/function-artifacts/authorize?trace_id=t-other&object_id=runs/t-1/produce", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	authResp.Authorized = true
	_ = json.Unmarshal(rec.Body.Bytes(), &authResp)
	if authResp.Authorized {
		t.Fatalf("expected authorized=false for foreign trace")
	}

	// Deleting run cleans up diagnostics and run_artifacts.
	req = httptest.NewRequest(http.MethodDelete, "/api/runs/t-1", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("deleteRun: HTTP %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/function-diagnostics/op-1", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected diagnostic cleaned up on run delete, got %d", rec.Code)
	}
}

func newFunctionTestService(t *testing.T) (*service, http.Handler) {
	t.Helper()
	rawCfg, err := loadConfig("../../infra/kubernetes/base/sqldb/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := rawCfg.resolve()
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s := &service{
		db:     db,
		http:   http.DefaultClient,
		log:    slog.New(slog.NewJSONHandler(io.Discard, nil)),
		config: cfg,
	}
	h := s.routes()
	return s, h
}

func TestFunctionHandlersValidationAndEdgeCases(t *testing.T) {
	s, h := newFunctionTestService(t)

	// postFunctionBuild: bad JSON and missing required fields.
	for _, body := range []string{`{invalid`, `{"build_id":"","object_id":"obj"}`, `{"build_id":"b1","object_id":""}`} {
		req := httptest.NewRequest(http.MethodPost, "/api/function-builds", bytes.NewBufferString(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("postFunctionBuild(%s): got %d, want 400", body, rec.Code)
		}
	}

	// getFunctionBuild: missing id (direct handler call) and not found.
	req := httptest.NewRequest(http.MethodGet, "/api/function-builds/", http.NoBody)
	req.SetPathValue("id", "   ")
	rec := httptest.NewRecorder()
	s.getFunctionBuild(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("getFunctionBuild empty id: got %d, want 400", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/function-builds/missing", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("getFunctionBuild missing: got %d, want 404", rec.Code)
	}

	// deleteFunctionBuild: missing id (direct handler call).
	req = httptest.NewRequest(http.MethodDelete, "/api/function-builds/", http.NoBody)
	req.SetPathValue("id", " ")
	rec = httptest.NewRecorder()
	s.deleteFunctionBuild(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("deleteFunctionBuild empty id: got %d, want 400", rec.Code)
	}

	// listExpiredFunctionBuilds: default "before" (current UTC time) returns only already-expired builds.
	for _, b := range []string{
		`{"build_id":"b-old","creator":"alice","object_id":"_function_builds/old.wasm","expires_at":"2020-01-01T00:00:00Z"}`,
		`{"build_id":"b-future","creator":"alice","object_id":"_function_builds/future.wasm","expires_at":"2099-01-01T00:00:00Z"}`,
	} {
		req = httptest.NewRequest(http.MethodPost, "/api/function-builds", bytes.NewBufferString(b))
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("seed build %s: got %d: %s", b, rec.Code, rec.Body.String())
		}
	}
	req = httptest.NewRequest(http.MethodGet, "/api/function-builds/expired", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"b-old"`)) || bytes.Contains(rec.Body.Bytes(), []byte(`"b-future"`)) {
		t.Fatalf("listExpiredFunctionBuilds default before: HTTP %d: %s", rec.Code, rec.Body.String())
	}

	// postFunctionDiagnostic: bad JSON, missing operation_id, and truncated=true round-trip.
	for _, body := range []string{`{invalid`, `{"operation_id":"  "}`} {
		req = httptest.NewRequest(http.MethodPost, "/api/function-diagnostics", bytes.NewBufferString(body))
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("postFunctionDiagnostic(%s): got %d, want 400", body, rec.Code)
		}
	}
	truncDiag := `{"operation_id":"op-trunc","timestamp":"2026-01-01T00:00:00Z","severity":"warn","phase":"execute","trace_id":"t-trunc","outcome":"ok","truncated":true}`
	req = httptest.NewRequest(http.MethodPost, "/api/function-diagnostics", bytes.NewBufferString(truncDiag))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("postFunctionDiagnostic truncated: got %d: %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/api/function-diagnostics/op-trunc", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"truncated":true`)) {
		t.Fatalf("getFunctionDiagnostic truncated: HTTP %d: %s", rec.Code, rec.Body.String())
	}

	// getFunctionDiagnostic: missing id (direct handler call).
	req = httptest.NewRequest(http.MethodGet, "/api/function-diagnostics/", http.NoBody)
	req.SetPathValue("id", "")
	rec = httptest.NewRecorder()
	s.getFunctionDiagnostic(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("getFunctionDiagnostic empty id: got %d, want 400", rec.Code)
	}

	// listFunctionDiagnostics: missing trace_id.
	req = httptest.NewRequest(http.MethodGet, "/api/function-diagnostics", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("listFunctionDiagnostics missing trace_id: got %d, want 400", rec.Code)
	}

	// postRunArtifact: bad JSON, missing fields, and explicit created_at.
	for _, body := range []string{`{invalid`, `{"object_id":"","trace_id":"t-1"}`, `{"object_id":"runs/t-1/a","trace_id":""}`} {
		req = httptest.NewRequest(http.MethodPost, "/api/function-artifacts", bytes.NewBufferString(body))
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("postRunArtifact(%s): got %d, want 400", body, rec.Code)
		}
	}
	explicitArt := `{"object_id":"runs/t-2/out","trace_id":"t-2","created_at":"2026-01-01T00:00:00Z"}`
	req = httptest.NewRequest(http.MethodPost, "/api/function-artifacts", bytes.NewBufferString(explicitArt))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || !bytes.Contains(rec.Body.Bytes(), []byte(`"2026-01-01T00:00:00Z"`)) {
		t.Fatalf("postRunArtifact explicit created_at: HTTP %d: %s", rec.Code, rec.Body.String())
	}

	// authorizeRunArtifact: missing query params.
	for _, target := range []string{
		"/api/function-artifacts/authorize?trace_id=t-2",
		"/api/function-artifacts/authorize?object_id=runs/t-2/out",
	} {
		req = httptest.NewRequest(http.MethodGet, target, http.NoBody)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("authorizeRunArtifact(%s): got %d, want 400", target, rec.Code)
		}
	}
}

func TestFunctionHandlersReturnInternalErrorWhenDatabaseIsClosed(t *testing.T) {
	s, h := newFunctionTestService(t)
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		method string
		target string
		body   string
	}{
		{
			name:   "postFunctionBuild",
			method: http.MethodPost,
			target: "/api/function-builds",
			body:   `{"build_id":"b1","object_id":"_function_builds/b1.wasm"}`,
		},
		{
			name:   "getFunctionBuild",
			method: http.MethodGet,
			target: "/api/function-builds/b1",
		},
		{
			name:   "deleteFunctionBuild",
			method: http.MethodDelete,
			target: "/api/function-builds/b1",
		},
		{
			name:   "listExpiredFunctionBuilds",
			method: http.MethodGet,
			target: "/api/function-builds/expired",
		},
		{
			name:   "postFunctionDiagnostic",
			method: http.MethodPost,
			target: "/api/function-diagnostics",
			body:   `{"operation_id":"op-1","severity":"error","phase":"execute","outcome":"failed"}`,
		},
		{
			name:   "getFunctionDiagnostic",
			method: http.MethodGet,
			target: "/api/function-diagnostics/op-1",
		},
		{
			name:   "listFunctionDiagnostics",
			method: http.MethodGet,
			target: "/api/function-diagnostics?trace_id=t-1",
		},
		{
			name:   "postRunArtifact",
			method: http.MethodPost,
			target: "/api/function-artifacts",
			body:   `{"object_id":"runs/t-1/out","trace_id":"t-1"}`,
		},
		{
			name:   "authorizeRunArtifact",
			method: http.MethodGet,
			target: "/api/function-artifacts/authorize?trace_id=t-1&object_id=runs/t-1/out",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var body io.Reader = http.NoBody
			if tc.body != "" {
				body = bytes.NewBufferString(tc.body)
			}
			req := httptest.NewRequest(tc.method, tc.target, body)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("%s on closed db: got %d (%s), want 500", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestFunctionEndpointsValidationAndErrors(t *testing.T) {
	rawCfg, err := loadConfig("../../infra/kubernetes/base/sqldb/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := rawCfg.resolve()
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	s := &service{
		db:     db,
		http:   http.DefaultClient,
		log:    slog.New(slog.NewJSONHandler(io.Discard, nil)),
		config: cfg,
	}
	h := s.routes()

	badCases := []struct {
		method string
		path   string
		body   string
		status int
	}{
		{http.MethodPost, "/api/function-builds", "{bad", http.StatusBadRequest},
		{http.MethodPost, "/api/function-builds", `{"build_id":""}`, http.StatusBadRequest},
		{http.MethodGet, "/api/function-builds/missing", "", http.StatusNotFound},
		{http.MethodPost, "/api/function-diagnostics", "{bad", http.StatusBadRequest},
		{http.MethodPost, "/api/function-diagnostics", `{"operation_id":""}`, http.StatusBadRequest},
		{http.MethodGet, "/api/function-diagnostics", "", http.StatusBadRequest},
		{http.MethodPost, "/api/function-artifacts", "{bad", http.StatusBadRequest},
		{http.MethodPost, "/api/function-artifacts", `{"object_id":""}`, http.StatusBadRequest},
		{http.MethodGet, "/api/function-artifacts/authorize", "", http.StatusBadRequest},
	}
	for _, tc := range badCases {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("%s %s: got %d, want %d (%s)", tc.method, tc.path, rec.Code, tc.status, rec.Body.String())
		}
	}

	// Default before timestamp in listExpiredFunctionBuilds and truncated=true diagnostic.
	req := httptest.NewRequest(http.MethodGet, "/api/function-builds/expired", http.NoBody)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expired default: HTTP %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/function-diagnostics", bytes.NewBufferString(`{"operation_id":"op-trunc","timestamp":"2026-01-01T00:00:00Z","severity":"info","phase":"execute","outcome":"ok","trace_id":"t-2","truncated":true}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("post truncated diag: HTTP %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/function-diagnostics/op-trunc", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"truncated":true`)) {
		t.Fatalf("get truncated diag: HTTP %d: %s", rec.Code, rec.Body.String())
	}

	// Direct calls with empty path values.
	for _, fn := range []http.HandlerFunc{s.getFunctionBuild, s.deleteFunctionBuild, s.getFunctionDiagnostic} {
		rec := httptest.NewRecorder()
		fn(rec, httptest.NewRequest(http.MethodGet, "/", http.NoBody))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("empty path value: got %d, want 400", rec.Code)
		}
	}

	// Closed DB exercises internal error branches.
	_ = db.Close()
	errCases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/function-builds", `{"build_id":"b2","object_id":"o2"}`},
		{http.MethodGet, "/api/function-builds/b2", ""},
		{http.MethodDelete, "/api/function-builds/b2", ""},
		{http.MethodGet, "/api/function-builds/expired", ""},
		{http.MethodPost, "/api/function-diagnostics", `{"operation_id":"op-x"}`},
		{http.MethodGet, "/api/function-diagnostics/op-x", ""},
		{http.MethodGet, "/api/function-diagnostics?trace_id=t-1", ""},
		{http.MethodPost, "/api/function-artifacts", `{"object_id":"o1","trace_id":"t-1"}`},
		{http.MethodGet, "/api/function-artifacts/authorize?trace_id=t-1&object_id=o1", ""},
	}
	for _, tc := range errCases {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("closed db %s %s: got %d, want 500", tc.method, tc.path, rec.Code)
		}
	}
}
