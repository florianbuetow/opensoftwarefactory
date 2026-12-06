package store

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

import "opensoftwarefactory/integrations/internal/domain"

func TestHTTPBlobStoreAndKubeSecretStore(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	blobs := map[string]struct {
		rev  string
		data []byte
	}{}
	blobSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/list/") && r.Method == http.MethodGet {
			prefix := strings.TrimPrefix(r.URL.Path, "/list/")
			var objs []map[string]string
			for k := range blobs {
				if strings.HasPrefix(k, prefix) {
					objs = append(objs, map[string]string{"id": k})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"objects": objs})
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/blobs/")
		switch r.Method {
		case http.MethodGet:
			b, ok := blobs[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("ETag", `"`+b.rev+`"`)
			_, _ = w.Write(b.data)
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			ifNone := r.Header.Get("If-None-Match")
			ifMatch := strings.Trim(r.Header.Get("If-Match"), `"`)
			cur, exists := blobs[id]
			if ifNone == "*" && exists {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			if ifMatch != "" && (!exists || cur.rev != ifMatch) {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			rev := "rev-" + string(rune('1'+len(blobs)))
			blobs[id] = struct {
				rev  string
				data []byte
			}{rev: rev, data: body}
			w.Header().Set("ETag", `"`+rev+`"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			if _, ok := blobs[id]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(blobs, id)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(blobSrv.Close)

	bs := NewHTTPBlobStore(blobSrv.URL, blobSrv.Client(), 16<<20)
	if _, _, err := bs.GetWithRevision(t.Context(), "instances/a.json"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	rev1, err := bs.PutIfAbsent(t.Context(), "instances/a.json", []byte(`{"id":"a"}`), "test")
	if err != nil || rev1 == "" {
		t.Fatalf("PutIfAbsent err=%v rev=%q", err, rev1)
	}
	if _, dupErr := bs.PutIfAbsent(t.Context(), "instances/a.json", []byte(`{"id":"a"}`), "test"); !errors.Is(dupErr, domain.ErrPreconditionFailed) {
		t.Fatalf("expected ErrPreconditionFailed on duplicate PutIfAbsent, got %v", dupErr)
	}
	if _, staleErr := bs.PutIfMatch(t.Context(), "instances/a.json", []byte(`{}`), "test", "wrong"); !errors.Is(staleErr, domain.ErrPreconditionFailed) {
		t.Fatalf("expected ErrPreconditionFailed on stale PutIfMatch, got %v", staleErr)
	}
	rev2, err := bs.PutIfMatch(t.Context(), "instances/a.json", []byte(`{"id":"a2"}`), "test", rev1)
	if err != nil || rev2 == "" {
		t.Fatalf("PutIfMatch err=%v", err)
	}
	list, err := bs.List(t.Context(), "instances/")
	if err != nil || len(list) != 1 || list[0] != "instances/a.json" {
		t.Fatalf("List=%v err=%v", list, err)
	}
	if putErr := bs.PutJSON(t.Context(), "cursors/a.json", map[string]int{"x": 1}, "test"); putErr != nil {
		t.Fatalf("PutJSON err=%v", putErr)
	}
	if delErr := bs.Delete(t.Context(), "instances/a.json"); delErr != nil {
		t.Fatalf("Delete err=%v", delErr)
	}
	if delErr := bs.Delete(t.Context(), "instances/a.json"); delErr != nil {
		t.Fatalf("second delete expected nil (idempotent 404), got %v", delErr)
	}

	// KubeSecretStore apply/read/delete cycle.
	tokPath := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tokPath, []byte("kube-tok"), 0o600)
	var secMu sync.Mutex
	secrets := map[string]map[string]string{}
	kubeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secMu.Lock()
		defer secMu.Unlock()
		switch {
		case r.Method == http.MethodPut:
			if _, ok := secrets["osf-connector-a"]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var body struct {
				StringData map[string]string `json:"stringData"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			secrets["osf-connector-a"] = body.StringData
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost:
			var body struct {
				StringData map[string]string `json:"stringData"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			secrets["osf-connector-a"] = body.StringData
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet:
			sec, ok := secrets["osf-connector-a"]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			encoded := map[string]string{}
			for k, v := range sec {
				encoded[k] = v
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": encoded})
		case r.Method == http.MethodDelete:
			if _, ok := secrets["osf-connector-a"]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(secrets, "osf-connector-a")
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(kubeSrv.Close)

	ks, err := NewKubeSecretStore(kubeSrv.URL, "osf", tokPath, 30*time.Second, 4<<20)
	if err != nil {
		t.Fatalf("NewKubeSecretStore err=%v", err)
	}
	ks.http = kubeSrv.Client()
	if _, secErr := ks.Secret(t.Context(), "osf-connector-a"); !errors.Is(secErr, domain.ErrNotFound) {
		t.Fatalf("expected secret ErrNotFound, got %v", secErr)
	}
	if applyErr := ks.ApplySecret(t.Context(), "osf-connector-a", map[string]string{"k": "v"}, map[string]string{"token": "dG9r"}); applyErr != nil {
		t.Fatalf("ApplySecret err=%v", applyErr)
	}
	// Note K8s encodes/decodes base64 in real clusters; test both decode paths via ApplySecret base64 value.
	gotSec, err := ks.Secret(t.Context(), "osf-connector-a")
	if err != nil || gotSec["token"] != "tok" {
		t.Fatalf("Secret=%v err=%v", gotSec, err)
	}
	if err := ks.DeleteSecret(t.Context(), "osf-connector-a"); err != nil {
		t.Fatalf("DeleteSecret err=%v", err)
	}
	if err := ks.DeleteSecret(t.Context(), "osf-connector-a"); err != nil {
		t.Fatalf("DeleteSecret 404 should ignore not found, got %v", err)
	}
	if _, err := NewKubeSecretStore("://bad", "ns", tokPath, 30*time.Second, 4<<20); err == nil {
		t.Fatal("expected invalid kube url error")
	}
	if _, err := bs.PutIfMatch(t.Context(), "x", []byte("{}"), "c", ""); err == nil {
		t.Fatal("expected empty revision error")
	}
	if _, _, getErr := bs.GetWithRevision(t.Context(), "x"); !errors.Is(getErr, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound")
	}

	// Missing kube token file and invalid blobstore base URL fail cleanly.
	missingTokKS, mkErr := NewKubeSecretStore(kubeSrv.URL, "osf", filepath.Join(t.TempDir(), "missing-tok"), 30*time.Second, 4<<20)
	if mkErr != nil {
		t.Fatalf("NewKubeSecretStore=%v", mkErr)
	}
	missingTokKS.http = kubeSrv.Client()
	if _, secGetErr := missingTokKS.Secret(t.Context(), "any"); secGetErr == nil {
		t.Fatal("expected missing token file error")
	}
	badBS := NewHTTPBlobStore("://bad-url", blobSrv.Client(), 16<<20)
	if _, _, badErr := badBS.GetWithRevision(t.Context(), "x"); badErr == nil {
		t.Fatal("expected bad blobstore url error")
	}
	if _, badPutErr := badBS.PutIfAbsent(t.Context(), "x", []byte("{}"), "c"); badPutErr == nil {
		t.Fatal("expected bad blobstore put error")
	}
	if badPutJSON := badBS.PutJSON(t.Context(), "x", map[string]int{"a": 1}, "c"); badPutJSON == nil {
		t.Fatal("expected bad blobstore PutJSON error")
	}
	if _, badList := badBS.List(t.Context(), "x"); badList == nil {
		t.Fatal("expected bad blobstore List error")
	}
	if badDel := badBS.Delete(t.Context(), "x"); badDel == nil {
		t.Fatal("expected bad blobstore Delete error")
	}
}
