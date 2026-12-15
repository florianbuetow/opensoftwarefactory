package store_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

import (
	"opensoftwarefactory/function-runner/internal/config"
	"opensoftwarefactory/function-runner/internal/store"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func withInProcClient(t *testing.T, h http.Handler) {
	t.Helper()
	orig := http.DefaultTransport
	http.DefaultTransport = rtFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Result(), nil
	})
	t.Cleanup(func() { http.DefaultTransport = orig })
}

func TestBlobRegistryAndSQLDBClients(t *testing.T) {
	mux := http.NewServeMux()
	blobs := map[string][]byte{}
	mux.HandleFunc("POST /blobs/batch", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IDs []string `json:"ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		items := make(map[string]map[string]any, len(req.IDs))
		for _, id := range req.IDs {
			if d, ok := blobs[id]; ok {
				items[id] = map[string]any{"found": true, "data": d}
			} else {
				items[id] = map[string]any{"found": false}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	})
	mux.HandleFunc("/blobs/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/blobs/")
		switch r.Method {
		case http.MethodPut:
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(r.Body)
			blobs[id] = buf.Bytes()
			w.WriteHeader(http.StatusNoContent)
		case http.MethodGet:
			d, ok := blobs[id]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("ETag", `"rev1"`)
			w.Header().Set("X-Creator", "alice")
			w.Header().Set("X-Trace-Id", "t1")
			_, _ = w.Write(d)
		case http.MethodDelete:
			delete(blobs, id)
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("/functions/test/fn/v1/wasm", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("\x00asm"))
	})
	mux.HandleFunc("/functions/test/fn/v1", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(store.FunctionVersionResponse{Name: "test/fn", Version: "v1"})
	})
	mux.HandleFunc("/functions/test/fn", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(store.PublishResult{Name: "test/fn", Version: "v1", Creator: "alice"})
	})
	mux.HandleFunc("/api/function-artifacts/authorize", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"authorized": true})
	})
	mux.HandleFunc("/api/function-artifacts", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	var capturedBuildBody map[string]any
	mux.HandleFunc("/api/function-builds", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&capturedBuildBody)
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("/api/function-builds/b1", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_ = json.NewEncoder(w).Encode(store.BuildArtifactRecord{
			BuildID:          "b1",
			MetadataObjectID: "_function_builds/b1.json",
		})
	})
	var capturedDiagBody map[string]any
	mux.HandleFunc("/api/function-diagnostics", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_ = json.NewDecoder(r.Body).Decode(&capturedDiagBody)
			w.WriteHeader(http.StatusCreated)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"diagnostics": []store.DiagnosticRecord{{
			OperationID: "op1",
			ObjectID:    "_function_diagnostics/op1.json",
		}}})
	})
	mux.HandleFunc("/api/function-diagnostics/op1", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(store.DiagnosticRecord{
			OperationID: "op1",
			ObjectID:    "_function_diagnostics/op1.json",
		})
	})

	withInProcClient(t, mux)
	cfg := config.Config{
		BlobstoreTimeoutSeconds: 5,
		RegistryTimeoutSeconds:  5,
		SQLDBTimeoutSeconds:     5,
	}
	clients := store.NewClients(&cfg, "http://blob.local", "http://reg.local", "key1", "http://sql.local")
	ctx := context.Background()

	if err := clients.Blobs.Put(ctx, "runs/t1/a", []byte("hello"), "text/plain", "alice", "t1"); err != nil {
		t.Fatalf("Blobs.Put: %v", err)
	}
	batch, err := clients.Blobs.GetBatch(ctx, []string{"runs/t1/a", "runs/t1/missing"})
	if err != nil {
		t.Fatalf("Blobs.GetBatch: %v", err)
	}
	if len(batch) != 1 || string(batch["runs/t1/a"]) != "hello" {
		t.Fatalf("unexpected GetBatch result: %+v", batch)
	}
	emptyBatch, err := clients.Blobs.GetBatch(ctx, nil)
	if err != nil || len(emptyBatch) != 0 {
		t.Fatalf("unexpected empty GetBatch result: %+v, %v", emptyBatch, err)
	}
	obj, err := clients.Blobs.GetBounded(ctx, "runs/t1/a", 1024)
	if err != nil || string(obj.Data) != "hello" || obj.Revision != "rev1" {
		t.Fatalf("Blobs.GetBounded: %+v, %v", obj, err)
	}
	if _, err := clients.Blobs.GetBounded(ctx, "runs/t1/a", 2); err == nil {
		t.Fatal("expected size limit error")
	}
	if err := clients.Blobs.Delete(ctx, "runs/t1/a"); err != nil {
		t.Fatalf("Blobs.Delete: %v", err)
	}

	if _, err := clients.Registry.GetVersion(ctx, "test/fn", "v1"); err != nil {
		t.Fatalf("Registry.GetVersion: %v", err)
	}
	if wasm, err := clients.Registry.GetWASM(ctx, "test/fn", "v1", 1024); err != nil || string(wasm) != "\x00asm" {
		t.Fatalf("Registry.GetWASM: %q, %v", wasm, err)
	}
	if _, status, err := clients.Registry.Publish(ctx, "test/fn", "alice", store.PublishRequest{WASMBase64: "AGFzbQ=="}); err != nil || status != http.StatusCreated {
		t.Fatalf("Registry.Publish: %d, %v", status, err)
	}

	if err := clients.SQLDB.RecordRunArtifact(ctx, "runs/t1/a", "t1", "e1", "s1", 1, "alice"); err != nil {
		t.Fatalf("RecordRunArtifact: %v", err)
	}
	if _, ok, err := clients.SQLDB.Authorize(ctx, "t1", "e1", "runs/t1/a"); err != nil || !ok {
		t.Fatalf("Authorize: %v, %v", ok, err)
	}
	if err := clients.SQLDB.RegisterBuild(ctx, &store.BuildArtifactRecord{
		BuildID:          "b1",
		ObjectID:         "_function_builds/b1.wasm",
		MetadataObjectID: "_function_builds/b1.json",
		MetadataJSON:     `{"should":"never-be-sent-to-sqldb"}`,
	}); err != nil {
		t.Fatalf("RegisterBuild: %v", err)
	}
	if _, leaked := capturedBuildBody["metadata_json"]; leaked {
		t.Fatalf("RegisterBuild must not send metadata_json to sqldb: %+v", capturedBuildBody)
	}
	if capturedBuildBody["metadata_object_id"] != "_function_builds/b1.json" {
		t.Fatalf("RegisterBuild missing metadata_object_id: %+v", capturedBuildBody)
	}
	if rec, err := clients.SQLDB.GetBuild(ctx, "b1"); err != nil || rec.BuildID != "b1" || rec.MetadataObjectID != "_function_builds/b1.json" {
		t.Fatalf("GetBuild: %+v, %v", rec, err)
	}
	if err := clients.SQLDB.ReleaseBuild(ctx, "b1"); err != nil {
		t.Fatalf("ReleaseBuild: %v", err)
	}
	const diagObjID = "_function_diagnostics/op1.json"
	if err := clients.SQLDB.PutDiagnostic(ctx, &store.DiagnosticRecord{
		OperationID:    "op1",
		ObjectID:       diagObjID,
		Message:        "secret long message",
		DetailsJSON:    `{"details":"must-not-hit-sqldb"}`,
		SourceLocation: "main.go:42",
	}); err != nil {
		t.Fatalf("PutDiagnostic: %v", err)
	}
	if _, leaked := capturedDiagBody["message"]; leaked {
		t.Fatalf("PutDiagnostic must not send message to sqldb: %+v", capturedDiagBody)
	}
	if _, leaked := capturedDiagBody["details_json"]; leaked {
		t.Fatalf("PutDiagnostic must not send details_json to sqldb: %+v", capturedDiagBody)
	}
	if capturedDiagBody["object_id"] != diagObjID {
		t.Fatalf("PutDiagnostic missing object_id: %+v", capturedDiagBody)
	}
	if gotLoc, _ := capturedDiagBody["source_location"].(string); gotLoc != "main.go:42" {
		t.Fatalf("PutDiagnostic unexpected source_location: %q", gotLoc)
	}
	if rec, err := clients.SQLDB.GetDiagnostic(ctx, "op1"); err != nil || rec.OperationID != "op1" || rec.ObjectID != diagObjID {
		t.Fatalf("GetDiagnostic: %+v, %v", rec, err)
	}
	if list, err := clients.SQLDB.ListDiagnostics(ctx, "t1"); err != nil || len(list) != 1 || list[0].ObjectID != diagObjID {
		t.Fatalf("ListDiagnostics: %+v, %v", list, err)
	}
	// Error status branches (404 / 500)
	if _, err := clients.Blobs.GetBounded(ctx, "runs/t1/missing", 1024); err == nil {
		t.Fatal("expected 404 from Blobs.GetBounded")
	}
	notFoundMux := http.NewServeMux()
	notFoundMux.HandleFunc("/", http.NotFound)
	withInProcClient(t, notFoundMux)
	if _, err := clients.Registry.GetVersion(ctx, "a", "v1"); err == nil {
		t.Fatal("expected 404 from Registry.GetVersion")
	}
	if _, err := clients.Registry.GetWASM(ctx, "a", "v1", 1024); err == nil {
		t.Fatal("expected 404 from Registry.GetWASM")
	}
	if _, ok, err := clients.SQLDB.Authorize(ctx, "t", "e", "o"); err != nil || ok {
		t.Fatalf("expected authorized=false on 404, got ok=%v err=%v", ok, err)
	}
	if _, err := clients.SQLDB.GetBuild(ctx, "b"); err == nil {
		t.Fatal("expected 404 from SQLDB.GetBuild")
	}
	if err := clients.SQLDB.ReleaseBuild(ctx, "b"); err != nil {
		t.Fatalf("expected nil on 404 from SQLDB.ReleaseBuild, got %v", err)
	}
	if _, err := clients.SQLDB.GetDiagnostic(ctx, "d"); err == nil {
		t.Fatal("expected 404 from SQLDB.GetDiagnostic")
	}
	if err := clients.Blobs.Delete(ctx, "x"); err != nil {
		t.Fatalf("expected nil on 404 from Blobs.Delete, got %v", err)
	}
	errMux := http.NewServeMux()
	errMux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "downstream boom", http.StatusInternalServerError)
	})
	withInProcClient(t, errMux)
	if _, err := clients.Blobs.GetBounded(ctx, "x", 1024); err == nil {
		t.Fatal("expected 500 from Blobs.GetBounded")
	}
	if err := clients.Blobs.Put(ctx, "x", []byte("a"), "text/plain", "a", "t"); err == nil {
		t.Fatal("expected 500 from Blobs.Put")
	}
	if err := clients.Blobs.Delete(ctx, "x"); err == nil {
		t.Fatal("expected 500 from Blobs.Delete")
	}
	if _, err := clients.Registry.GetVersion(ctx, "a", "v1"); err == nil {
		t.Fatal("expected 500 from Registry.GetVersion")
	}
	if _, err := clients.Registry.GetWASM(ctx, "a", "v1", 1024); err == nil {
		t.Fatal("expected 500 from Registry.GetWASM")
	}
	if _, _, err := clients.Registry.Publish(ctx, "a", "alice", store.PublishRequest{}); err == nil {
		t.Fatal("expected 500 from Registry.Publish")
	}
	if _, _, err := clients.SQLDB.Authorize(ctx, "t", "e", "o"); err == nil {
		t.Fatal("expected 500 from SQLDB.Authorize")
	}
	if _, err := clients.SQLDB.GetBuild(ctx, "b"); err == nil {
		t.Fatal("expected 500 from SQLDB.GetBuild")
	}
	if err := clients.SQLDB.ReleaseBuild(ctx, "b"); err == nil {
		t.Fatal("expected 500 from SQLDB.ReleaseBuild")
	}
	if _, err := clients.SQLDB.GetDiagnostic(ctx, "d"); err == nil {
		t.Fatal("expected 500 from SQLDB.GetDiagnostic")
	}
	if _, err := clients.SQLDB.ListDiagnostics(ctx, "t"); err == nil {
		t.Fatal("expected 500 from SQLDB.ListDiagnostics")
	}
	if err := clients.SQLDB.PutDiagnostic(ctx, &store.DiagnosticRecord{OperationID: "d"}); err == nil {
		t.Fatal("expected 500 from SQLDB.PutDiagnostic")
	}
	_ = time.Second
}

type failingReadCloser struct {
	readErr  error
	closeErr error
}

func (f failingReadCloser) Read(_ []byte) (int, error) { return 0, f.readErr }
func (f failingReadCloser) Close() error               { return f.closeErr }

func withRoundTripper(t *testing.T, fn func(*http.Request) (*http.Response, error)) {
	t.Helper()
	orig := http.DefaultTransport
	http.DefaultTransport = rtFunc(fn)
	t.Cleanup(func() { http.DefaultTransport = orig })
}

func TestClientTransportDecodeAndBoundaryErrors(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{
		BlobstoreTimeoutSeconds: 5,
		RegistryTimeoutSeconds:  5,
		SQLDBTimeoutSeconds:     5,
	}

	t.Run("transport errors", func(t *testing.T) {
		withRoundTripper(t, func(_ *http.Request) (*http.Response, error) {
			return nil, errors.New("dial tcp refused")
		})
		clients := store.NewClients(&cfg, "http://blob.local", "http://reg.local", "key1", "http://sql.local")
		if _, err := clients.Blobs.GetBounded(ctx, "a", 10); err == nil {
			t.Fatal("expected transport error from GetBounded")
		}
		if _, err := clients.Blobs.GetBatch(ctx, []string{"a"}); err == nil {
			t.Fatal("expected transport error from GetBatch")
		}
		if err := clients.Blobs.Put(ctx, "a", []byte("x"), "", "", ""); err == nil {
			t.Fatal("expected transport error from Put")
		}
		if err := clients.Blobs.Delete(ctx, "a"); err == nil {
			t.Fatal("expected transport error from Delete")
		}
		if _, err := clients.Registry.GetVersion(ctx, "fn", "v1"); err == nil {
			t.Fatal("expected transport error from GetVersion")
		}
		if _, err := clients.Registry.GetWASM(ctx, "fn", "v1", 10); err == nil {
			t.Fatal("expected transport error from GetWASM")
		}
		if _, _, err := clients.Registry.Publish(ctx, "fn", "alice", store.PublishRequest{}); err == nil {
			t.Fatal("expected transport error from Publish")
		}
		if _, _, err := clients.SQLDB.Authorize(ctx, "t", "e", "o"); err == nil {
			t.Fatal("expected transport error from Authorize")
		}
		if _, err := clients.SQLDB.GetBuild(ctx, "b"); err == nil {
			t.Fatal("expected transport error from GetBuild")
		}
		if err := clients.SQLDB.ReleaseBuild(ctx, "b"); err == nil {
			t.Fatal("expected transport error from ReleaseBuild")
		}
		if _, err := clients.SQLDB.GetDiagnostic(ctx, "op"); err == nil {
			t.Fatal("expected transport error from GetDiagnostic")
		}
		if _, err := clients.SQLDB.ListDiagnostics(ctx, "t"); err == nil {
			t.Fatal("expected transport error from ListDiagnostics")
		}
		if err := clients.SQLDB.RecordRunArtifact(ctx, "o", "t", "e", "s", 1, "c"); err == nil {
			t.Fatal("expected transport error from RecordRunArtifact")
		}
	})

	t.Run("invalid base URL request errors", func(t *testing.T) {
		badURL := "http://bad\x7f.local"
		clients := store.NewClients(&cfg, badURL, badURL, "", badURL)
		if _, err := clients.Blobs.GetBounded(ctx, "a", 10); err == nil {
			t.Fatal("expected request error from GetBounded")
		}
		if _, err := clients.Blobs.GetBatch(ctx, []string{"a"}); err == nil {
			t.Fatal("expected request error from GetBatch")
		}
		if err := clients.Blobs.Put(ctx, "a", nil, "", "", ""); err == nil {
			t.Fatal("expected request error from Put")
		}
		if err := clients.Blobs.Delete(ctx, "a"); err == nil {
			t.Fatal("expected request error from Delete")
		}
		if _, err := clients.Registry.GetVersion(ctx, "fn", "v1"); err == nil {
			t.Fatal("expected request error from GetVersion")
		}
		if _, err := clients.Registry.GetWASM(ctx, "fn", "v1", 10); err == nil {
			t.Fatal("expected request error from GetWASM")
		}
		if _, _, err := clients.Registry.Publish(ctx, "fn", "", store.PublishRequest{}); err == nil {
			t.Fatal("expected request error from Publish")
		}
		if _, _, err := clients.SQLDB.Authorize(ctx, "t", "e", "o"); err == nil {
			t.Fatal("expected request error from Authorize")
		}
		if _, err := clients.SQLDB.GetBuild(ctx, "b"); err == nil {
			t.Fatal("expected request error from GetBuild")
		}
		if err := clients.SQLDB.ReleaseBuild(ctx, "b"); err == nil {
			t.Fatal("expected request error from ReleaseBuild")
		}
		if _, err := clients.SQLDB.GetDiagnostic(ctx, "op"); err == nil {
			t.Fatal("expected request error from GetDiagnostic")
		}
		if _, err := clients.SQLDB.ListDiagnostics(ctx, "t"); err == nil {
			t.Fatal("expected request error from ListDiagnostics")
		}
		if err := clients.SQLDB.RecordRunArtifact(ctx, "o", "t", "e", "s", 1, "c"); err == nil {
			t.Fatal("expected request error from RecordRunArtifact")
		}
	})

	t.Run("malformed JSON and status errors", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{not-json"))
		})
		withInProcClient(t, mux)
		clients := store.NewClients(&cfg, "http://blob.local", "http://reg.local", "key1", "http://sql.local")
		if _, err := clients.Blobs.GetBatch(ctx, []string{"a"}); err == nil {
			t.Fatal("expected decode error from GetBatch")
		}
		if _, err := clients.Registry.GetVersion(ctx, "fn", "v1"); err == nil {
			t.Fatal("expected decode error from GetVersion")
		}
		if _, _, err := clients.Registry.Publish(ctx, "fn", "alice", store.PublishRequest{}); err == nil {
			t.Fatal("expected decode error from Publish")
		}
		if _, _, err := clients.SQLDB.Authorize(ctx, "t", "e", "o"); err == nil {
			t.Fatal("expected decode error from Authorize")
		}
		if _, err := clients.SQLDB.GetBuild(ctx, "b"); err == nil {
			t.Fatal("expected decode error from GetBuild")
		}
		if _, err := clients.SQLDB.GetDiagnostic(ctx, "op"); err == nil {
			t.Fatal("expected decode error from GetDiagnostic")
		}
		if _, err := clients.SQLDB.ListDiagnostics(ctx, "t"); err == nil {
			t.Fatal("expected decode error from ListDiagnostics")
		}
		// GetBounded with maxBytes == 0 reads unbounded body.
		if obj, err := clients.Blobs.GetBounded(ctx, "a", 0); err != nil || string(obj.Data) != "{not-json" {
			t.Fatalf("expected unbounded GetBounded success, got %+v, %v", obj, err)
		}
		// GetWASM exceeding maxBytes.
		if _, err := clients.Registry.GetWASM(ctx, "fn", "v1", 2); err == nil {
			t.Fatal("expected size limit error from GetWASM")
		}
	})

	t.Run("GetBatch 500 and body read/close errors", func(t *testing.T) {
		clients := store.NewClients(&cfg, "http://blob.local", "http://reg.local", "key1", "http://sql.local")

		// ContentLength > maxBytes check on GetBounded.
		withRoundTripper(t, func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: 100,
				Header:        http.Header{},
				Body:          io.NopCloser(strings.NewReader("abc")),
			}, nil
		})
		if _, err := clients.Blobs.GetBounded(ctx, "a", 10); err == nil {
			t.Fatal("expected ContentLength limit error from GetBounded")
		}

		// Failing body Read and Close on 200 (bounded, unbounded, GetWASM) and on 500 (readErrorBody + closeBody).
		withRoundTripper(t, func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: -1,
				Header:        http.Header{},
				Body:          failingReadCloser{readErr: errors.New("read boom"), closeErr: errors.New("close boom")},
			}, nil
		})
		if _, err := clients.Blobs.GetBounded(ctx, "a", 10); err == nil {
			t.Fatal("expected read error from bounded GetBounded")
		}
		if _, err := clients.Blobs.GetBounded(ctx, "a", 0); err == nil {
			t.Fatal("expected read error from unbounded GetBounded")
		}
		if _, err := clients.Registry.GetWASM(ctx, "fn", "v1", 10); err == nil {
			t.Fatal("expected read error from GetWASM")
		}

		withRoundTripper(t, func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     http.Header{},
				Body:       failingReadCloser{readErr: errors.New("err body boom"), closeErr: errors.New("close boom")},
			}, nil
		})
		if _, err := clients.Blobs.GetBatch(ctx, []string{"a"}); err == nil {
			t.Fatal("expected 500 error from GetBatch")
		}
	})
}
