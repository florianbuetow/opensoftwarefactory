package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type handlerTransport struct {
	h http.Handler
}

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func TestFunctionsRegistryPublishBinaryRoundTripConflictAndDescriptionEdit(t *testing.T) {
	blobs := newFakeBlobstore()
	inProcClient := &http.Client{Transport: handlerTransport{h: blobs}}

	limits, err := loadRegistryConfig("../../infra/kubernetes/base/registries/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	reg := &registry{
		registryLimits: limits,
		prefix:         agentsPrefix,
		files:          []string{"systemprompt.md", "agent.json"},
		blobs:          blobClient{base: "http://blobs.test", client: inProcClient},
		http:           inProcClient,
		logger:         slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}
	h := reg.routes()

	wasmBytes := []byte("\x00asm\x01\x00\x00\x00test-binary-payload")
	publishPayload := map[string]any{
		"files": map[string]any{
			"function.yaml": "description: \"initial\"\nsdk_version: \"v1\"\nprotocol_version: 1\n",
			"main.go":       "package main\n",
			"go.mod":        "module factory/function\n",
			"go.sum":        "",
			"tests.json":    map[string]any{"cases": []any{}},
			"build.json":    map[string]any{"wasm_sha256": "abc", "protocol_version": 1},
		},
		"wasm_base64": base64.StdEncoding.EncodeToString(wasmBytes),
	}

	raw, _ := json.Marshal(publishPayload)
	req := httptest.NewRequest(http.MethodPost, "/functions/test/score", bytes.NewReader(raw))
	req.Header.Set("X-Creator", "alice")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("publish v1: HTTP %d: %s", rec.Code, rec.Body.String())
	}

	// GET version returns text/JSON files only — never function.wasm!
	req = httptest.NewRequest(http.MethodGet, "/functions/test/score/v1", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("get v1: HTTP %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "function.wasm") {
		t.Fatalf("version JSON must not contain function.wasm: %s", rec.Body.String())
	}

	// GET /wasm returns exact raw binary bytes.
	req = httptest.NewRequest(http.MethodGet, "/functions/test/score/v1/wasm", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), wasmBytes) {
		t.Fatalf("wasm round trip failed: HTTP %d len=%d", rec.Code, rec.Body.Len())
	}

	// Publish v2 with base_version=v1 succeeds; stale base_version=v1 then conflicts with 409.
	publishPayload["base_version"] = "v1"
	raw2, _ := json.Marshal(publishPayload)
	req = httptest.NewRequest(http.MethodPost, "/functions/test/score", bytes.NewReader(raw2))
	req.Header.Set("X-Creator", "alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("publish v2: HTTP %d: %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/functions/test/score", bytes.NewReader(raw2))
	req.Header.Set("X-Creator", "bob")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 conflict on stale base_version, got %d", rec.Code)
	}

	// Description-only PATCH updates v1 description in place without creating v3.
	req = httptest.NewRequest(http.MethodPatch, "/functions/test/score/v1/description", bytes.NewBufferString(`{"description":"updated desc"}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch description: HTTP %d: %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/functions/test/score/v1", http.NoBody)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "updated desc") {
		t.Fatalf("expected updated description in v1: %s", rec.Body.String())
	}
}

func newTestFunctionsHandler(t *testing.T, blobsHandler, sqldbHandler http.Handler) http.Handler {
	t.Helper()
	limits := testRegistryLimits(t)
	blobsClient := &http.Client{Transport: handlerTransport{h: blobsHandler}}
	var httpClient *http.Client
	sqldbURL := ""
	if sqldbHandler != nil {
		httpClient = &http.Client{Transport: handlerTransport{h: sqldbHandler}}
		sqldbURL = "http://sqldb.test"
	} else {
		httpClient = blobsClient
	}
	reg := &registry{
		registryLimits: limits,
		prefix:         agentsPrefix,
		files:          []string{"systemprompt.md", "agent.json"},
		blobs:          blobClient{base: "http://blobs.test", client: blobsClient},
		sqldbURL:       sqldbURL,
		http:           httpClient,
		logger:         slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}
	return reg.routes()
}

func validFunctionPayload() map[string]any {
	wasmBytes := []byte("\x00asm\x01\x00\x00\x00payload")
	return map[string]any{
		"files": map[string]any{
			"function.yaml": "description: \"initial\"\nsdk_version: \"v1\"\nprotocol_version: 1\n",
			"main.go":       "package main\n",
			"go.mod":        "module factory/function\n",
			"go.sum":        "",
			"tests.json":    map[string]any{"cases": []any{}},
			"build.json":    map[string]any{"wasm_sha256": "abc", "protocol_version": 1},
		},
		"wasm_base64": base64.StdEncoding.EncodeToString(wasmBytes),
	}
}

func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return raw
}

type failingResponseWriter struct {
	header http.Header
	code   int
}

func (w *failingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *failingResponseWriter) WriteHeader(code int) {
	w.code = code
}

func (w *failingResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("broken pipe")
}

func TestFunctionsGetWASMValidationAndErrors(t *testing.T) {
	blobs := newFakeBlobstore()
	var failBlobGet bool
	blobHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failBlobGet && r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/blobs/") {
			http.Error(w, "blobstore down", http.StatusInternalServerError)
			return
		}
		blobs.ServeHTTP(w, r)
	})
	h := newTestFunctionsHandler(t, blobHandler, nil)

	// Validation and not-found paths.
	cases := []struct {
		path string
		want int
	}{
		{"/functions/onlyname/wasm", http.StatusBadRequest},
		{"/functions/BAD/v1/wasm", http.StatusBadRequest},
		{"/functions/test/score/notaver/wasm", http.StatusBadRequest},
		{"/functions/test/missing/v1/wasm", http.StatusNotFound},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, http.NoBody))
		if rec.Code != tc.want {
			t.Errorf("GET %s = %d, want %d (%s)", tc.path, rec.Code, tc.want, rec.Body.String())
		}
	}

	// Blobstore 500 -> 502.
	failBlobGet = true
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/functions/test/score/v1/wasm", http.NoBody))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("blobstore failure = %d, want 502", rec.Code)
	}
	failBlobGet = false

	// Publish valid function, then simulate response write failure.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/functions/test/score", bytes.NewReader(mustMarshalJSON(t, validFunctionPayload()))))
	if rec.Code != http.StatusCreated {
		t.Fatalf("publish v1 = %d: %s", rec.Code, rec.Body.String())
	}
	fw := &failingResponseWriter{}
	h.ServeHTTP(fw, httptest.NewRequest(http.MethodGet, "/functions/test/score/v1/wasm", http.NoBody))
	if fw.code != http.StatusOK {
		t.Fatalf("expected 200 header before write failure, got %d", fw.code)
	}
}

func TestFunctionsGetDependents(t *testing.T) {
	blobs := newFakeBlobstore()

	// Without sqldb configured.
	hNoDB := newTestFunctionsHandler(t, blobs, nil)
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/functions/onlyname/dependents", http.StatusBadRequest},
		{"/functions/BAD/v1/dependents", http.StatusBadRequest},
	} {
		rec := httptest.NewRecorder()
		hNoDB.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, http.NoBody))
		if rec.Code != tc.want {
			t.Errorf("GET %s = %d, want %d", tc.path, rec.Code, tc.want)
		}
	}

	rec := httptest.NewRecorder()
	hNoDB.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/functions/test/score/v1/dependents", http.NoBody))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"dependents":[]`) {
		t.Fatalf("no-sqldb dependents = %d %s", rec.Code, rec.Body.String())
	}

	// With sqldb configured.
	var sqldbMode string
	var seenQuery string
	sqldb := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQuery = r.URL.RawQuery
		switch sqldbMode {
		case "populated":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"references":[{"source":{"kind":"workflow","name":"wf","version":"v1"},"target":{"kind":"function","name":"test/score","version":"v1"}}]}`))
		case "empty":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		default:
			http.Error(w, "db error", http.StatusInternalServerError)
		}
	})
	hWithDB := newTestFunctionsHandler(t, blobs, sqldb)

	sqldbMode = "populated"
	rec = httptest.NewRecorder()
	hWithDB.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/functions/test/score/v1/dependents", http.NoBody))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"wf"`) {
		t.Fatalf("populated dependents = %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(seenQuery, "kind=function") || !strings.Contains(seenQuery, "name=test/score") || !strings.Contains(seenQuery, "version=v1") {
		t.Fatalf("unexpected sqldb query: %q", seenQuery)
	}

	sqldbMode = "empty"
	rec = httptest.NewRecorder()
	hWithDB.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/functions/test/score/v1/dependents", http.NoBody))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"dependents":[]`) {
		t.Fatalf("empty dependents = %d %s", rec.Code, rec.Body.String())
	}

	sqldbMode = "error"
	rec = httptest.NewRecorder()
	hWithDB.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/functions/test/score/v1/dependents", http.NoBody))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("sqldb error dependents = %d, want 502", rec.Code)
	}
}

func TestFunctionsCreateVersionValidationAndConflicts(t *testing.T) {
	blobs := newFakeBlobstore()
	h := newTestFunctionsHandler(t, blobs, nil)

	missingFilePayload := validFunctionPayload()
	filesMap, ok := missingFilePayload["files"].(map[string]any)
	if !ok {
		t.Fatal("expected files map in payload")
	}
	delete(filesMap, "main.go")

	baseVerMissingPayload := validFunctionPayload()
	baseVerMissingPayload["base_version"] = "v1"

	cases := []struct {
		name string
		path string
		body string
		want int
	}{
		{"invalid name", "/functions/BAD", string(mustMarshalJSON(t, validFunctionPayload())), http.StatusBadRequest},
		{"malformed json", "/functions/test/fn", `{bad`, http.StatusBadRequest},
		{"unknown field", "/functions/test/fn", `{"unknown":true}`, http.StatusBadRequest},
		{"empty wasm", "/functions/test/fn", `{"files":{},"wasm_base64":"   "}`, http.StatusUnprocessableEntity},
		{"invalid base64", "/functions/test/fn", `{"files":{},"wasm_base64":"!!!"}`, http.StatusUnprocessableEntity},
		{"bad wasm magic", "/functions/test/fn", `{"files":{},"wasm_base64":"` + base64.StdEncoding.EncodeToString([]byte("not-wasm")) + `"}`, http.StatusUnprocessableEntity},
		{"short wasm", "/functions/test/fn", `{"files":{},"wasm_base64":"` + base64.StdEncoding.EncodeToString([]byte("\x00as")) + `"}`, http.StatusUnprocessableEntity},
		{"missing text file", "/functions/test/fn", string(mustMarshalJSON(t, missingFilePayload)), http.StatusUnprocessableEntity},
		{"base_version missing entry", "/functions/test/fn", string(mustMarshalJSON(t, baseVerMissingPayload)), http.StatusNotFound},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)))
		if rec.Code != tc.want {
			t.Errorf("%s: POST %s = %d, want %d (%s)", tc.name, tc.path, rec.Code, tc.want, rec.Body.String())
		}
	}

	// Creator header precedence: X-Factory-Creator over X-Creator, and default "unknown".
	raw := mustMarshalJSON(t, validFunctionPayload())
	req := httptest.NewRequest(http.MethodPost, "/functions/test/creator-hdr", bytes.NewReader(raw))
	req.Header.Set("X-Factory-Creator", "factory-bot")
	req.Header.Set("X-Creator", "ignored")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"creator":"factory-bot"`) {
		t.Fatalf("factory creator = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/functions/test/default-creator", bytes.NewReader(raw)))
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"creator":"unknown"`) {
		t.Fatalf("default creator = %d %s", rec.Code, rec.Body.String())
	}

	// Folder conflict: test/creator-hdr exists, so test/creator-hdr/sub conflicts.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/functions/test/creator-hdr/sub", bytes.NewReader(raw)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("folder conflict = %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
}

func TestFunctionsCreateVersionStorageAndIndexErrors(t *testing.T) {
	raw := mustMarshalJSON(t, validFunctionPayload())

	t.Run("activeVersions list failure", func(t *testing.T) {
		failList := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "list down", http.StatusInternalServerError)
		})
		h := newTestFunctionsHandler(t, failList, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/functions/test/fn", bytes.NewReader(raw)))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("got %d, want 502", rec.Code)
		}
	})

	t.Run("folderConflict list failure", func(t *testing.T) {
		calls := 0
		blobHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 1 {
				http.NotFound(w, r)
				return
			}
			http.Error(w, "parent list down", http.StatusInternalServerError)
		})
		h := newTestFunctionsHandler(t, blobHandler, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/functions/test/fn", bytes.NewReader(raw)))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("got %d, want 502", rec.Code)
		}
	})

	t.Run("indexedVersionHead failure", func(t *testing.T) {
		blobs := newFakeBlobstore()
		sqldb := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == testConfigVersionsPath {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"versions":[]}`))
				return
			}
			http.Error(w, "head down", http.StatusInternalServerError)
		})
		h := newTestFunctionsHandler(t, blobs, sqldb)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/functions/test/fn", bytes.NewReader(raw)))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("got %d, want 502", rec.Code)
		}
	})

	for _, failFile := range []string{"function.wasm", "main.go", "build.json"} {
		t.Run("put failure rolls back on "+failFile, func(t *testing.T) {
			blobs := newFakeBlobstore()
			blobHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+failFile) {
					http.Error(w, "put failed", http.StatusInternalServerError)
					return
				}
				blobs.ServeHTTP(w, r)
			})
			h := newTestFunctionsHandler(t, blobHandler, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/functions/test/fn", bytes.NewReader(raw)))
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("got %d, want 502", rec.Code)
			}
			blobs.mu.Lock()
			remaining := len(blobs.data)
			blobs.mu.Unlock()
			if remaining != 0 {
				t.Fatalf("expected rollback to remove all written blobs, %d remain", remaining)
			}
		})
	}

	t.Run("sqldb index success and failure rollback", func(t *testing.T) {
		blobs := newFakeBlobstore()
		var failIndex bool
		sqldb := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == testConfigVersionsPath:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"versions":[]}`))
			case r.Method == http.MethodGet && r.URL.Path == "/api/config-version-head":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"head":0}`))
			case r.Method == http.MethodPut && r.URL.Path == testConfigVersionsPath:
				if failIndex {
					http.Error(w, "index failed", http.StatusInternalServerError)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		})
		h := newTestFunctionsHandler(t, blobs, sqldb)

		// Success with sqldb indexing.
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/functions/test/indexed", bytes.NewReader(raw)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("indexed publish = %d: %s", rec.Code, rec.Body.String())
		}

		// Failure during sqldb indexing rolls back the new version.
		failIndex = true
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/functions/test/rollback", bytes.NewReader(raw)))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("failed index publish = %d, want 502", rec.Code)
		}
		blobs.mu.Lock()
		_, exists := blobs.data["functions/test/rollback/v1/build.json"]
		blobs.mu.Unlock()
		if exists {
			t.Fatal("expected rollback to delete functions/test/rollback/v1/build.json")
		}
	})
}

func TestFunctionsPatchDescriptionValidationAndErrors(t *testing.T) {
	blobs := newFakeBlobstore()
	var failGet, failPut bool
	blobHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failGet && r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/blobs/") {
			http.Error(w, "get down", http.StatusInternalServerError)
			return
		}
		if failPut && r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/blobs/") {
			http.Error(w, "put down", http.StatusInternalServerError)
			return
		}
		blobs.ServeHTTP(w, r)
	})
	h := newTestFunctionsHandler(t, blobHandler, nil)

	for _, tc := range []struct {
		path string
		body string
		want int
	}{
		{"/functions/test/score/v1/other", `{"description":"x"}`, http.StatusNotFound},
		{"/functions/onlyname/description", `{"description":"x"}`, http.StatusBadRequest},
		{"/functions/BAD/v1/description", `{"description":"x"}`, http.StatusBadRequest},
		{"/functions/test/score/badver/description", `{"description":"x"}`, http.StatusBadRequest},
		{"/functions/test/score/v1/description", `{bad`, http.StatusBadRequest},
		{"/functions/test/missing/v1/description", `{"description":"x"}`, http.StatusNotFound},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, tc.path, strings.NewReader(tc.body)))
		if rec.Code != tc.want {
			t.Errorf("PATCH %s = %d, want %d (%s)", tc.path, rec.Code, tc.want, rec.Body.String())
		}
	}

	// Blobstore get 500 -> 502.
	failGet = true
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/functions/test/score/v1/description", strings.NewReader(`{"description":"x"}`)))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("get error = %d, want 502", rec.Code)
	}
	failGet = false

	// Seed a corrupt function.yaml directly -> 422.
	blobs.mu.Lock()
	blobs.data["functions/test/corrupt/v1/function.yaml"] = []byte(":\n\t[invalid yaml")
	blobs.meta["functions/test/corrupt/v1/function.yaml"] = objectMeta{ID: "functions/test/corrupt/v1/function.yaml"}
	blobs.mu.Unlock()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/functions/test/corrupt/v1/description", strings.NewReader(`{"description":"x"}`)))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("corrupt yaml = %d, want 422 (%s)", rec.Code, rec.Body.String())
	}

	// Empty creator in metadata falls back to X-Factory-Creator header.
	blobs.mu.Lock()
	blobs.data["functions/test/nocreator/v1/function.yaml"] = []byte("description: old\n")
	blobs.meta["functions/test/nocreator/v1/function.yaml"] = objectMeta{ID: "functions/test/nocreator/v1/function.yaml"}
	blobs.mu.Unlock()
	req := httptest.NewRequest(http.MethodPatch, "/functions/test/nocreator/v1/description", strings.NewReader(`{"description":"new"}`))
	req.Header.Set("X-Factory-Creator", "editor")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch with header creator = %d: %s", rec.Code, rec.Body.String())
	}
	blobs.mu.Lock()
	gotCreator := blobs.meta["functions/test/nocreator/v1/function.yaml"].Creator
	blobs.mu.Unlock()
	if gotCreator != "editor" {
		t.Fatalf("creator = %q, want editor", gotCreator)
	}

	// Blobstore put 500 -> 502.
	failPut = true
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/functions/test/nocreator/v1/description", strings.NewReader(`{"description":"fail"}`)))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("put error = %d, want 502", rec.Code)
	}
}
