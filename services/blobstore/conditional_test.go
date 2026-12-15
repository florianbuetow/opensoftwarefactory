package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSkillObjectsHaveNoSizeLimit(t *testing.T) {
	s := &store{maxObjectBytes: testBlobLimits.MaxObjectBytes}
	if got := s.objectSizeLimit("skills/git/v1/large.txt"); got != 0 {
		t.Fatalf("skill size limit = %d, want unlimited", got)
	}
	if got := s.objectSizeLimit("runs/t-1/output"); got != testBlobLimits.MaxObjectBytes {
		t.Fatalf("ordinary object size limit = %d", got)
	}
	var skill bytes.Buffer
	if size, err := copyObject(&skill, strings.NewReader("123456"), 0); err != nil || size != 6 || skill.String() != "123456" {
		t.Fatalf("unlimited copy = %d %q %v", size, skill.String(), err)
	}
	var ordinary bytes.Buffer
	size, err := copyObject(&ordinary, strings.NewReader("123456"), 4)
	var tooLarge *http.MaxBytesError
	if size != 5 || !errors.As(err, &tooLarge) || tooLarge.Limit != 4 {
		t.Fatalf("limited copy = %d %T %v", size, err, err)
	}
}

func TestConcurrentCreateIfAbsentHasOneWinner(t *testing.T) {
	srv, _ := newTestServer(t)
	const writers = 24
	statuses := make(chan int, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, srv.URL+"/blobs/receipts/one", strings.NewReader(string(rune('a'+i))))
			if err != nil {
				t.Errorf("request: %v", err)
				return
			}
			req.Header.Set("If-None-Match", "*")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("PUT: %v", err)
				return
			}
			if err = resp.Body.Close(); err != nil {
				t.Errorf("PUT: %v", err)
			}
			statuses <- resp.StatusCode
		}()
	}
	wg.Wait()
	close(statuses)
	winners := 0
	for status := range statuses {
		switch status {
		case http.StatusNoContent:
			winners++
		case http.StatusPreconditionFailed:
		default:
			t.Fatalf("unexpected status %d", status)
		}
	}
	if winners != 1 {
		t.Fatalf("create winners = %d, want 1", winners)
	}
}

func TestConditionalPutRevisionAndValidation(t *testing.T) {
	srv, _ := newTestServer(t)
	url := srv.URL + "/blobs/accounting/current"
	created := do(t, http.MethodPut, url, "same", map[string]string{"If-None-Match": "*"})
	first := created.Header.Get("ETag")
	if created.StatusCode != http.StatusNoContent || first == "" || strings.HasPrefix(first, "W/") {
		t.Fatalf("create: %d ETag %q", created.StatusCode, first)
	}
	if got := do(t, http.MethodPut, url, "stale", map[string]string{"If-Match": `"stale"`}); got.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("stale replace: %d", got.StatusCode)
	}
	replaced := do(t, http.MethodPut, url, "same", map[string]string{"If-Match": first})
	second := replaced.Header.Get("ETag")
	if replaced.StatusCode != http.StatusNoContent || second == "" || second == first {
		t.Fatalf("replace: %d ETag %q after %q", replaced.StatusCode, second, first)
	}
	for name, headers := range map[string]map[string]string{
		"combined": {"If-None-Match": "*", "If-Match": second},
		"weak":     {"If-Match": "W/" + second},
		"list":     {"If-Match": second + `, "other"`},
		"bad-none": {"If-None-Match": `"anything"`},
	} {
		t.Run(name, func(t *testing.T) {
			if got := do(t, http.MethodPut, url, "bad", headers); got.StatusCode != http.StatusBadRequest {
				t.Fatalf("status %d", got.StatusCode)
			}
		})
	}
	missing := do(t, http.MethodPut, srv.URL+"/blobs/accounting/missing", "x", map[string]string{"If-Match": second})
	if missing.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("replace missing: %d", missing.StatusCode)
	}
	assertObjectAndMetaRevision(t, srv.URL, "accounting/current", "same", second)
}

func TestStartupRecoversInterruptedPut(t *testing.T) {
	for _, published := range []bool{false, true} {
		t.Run(map[bool]string{false: "before-publish", true: "after-publish"}[published], func(t *testing.T) {
			root := t.TempDir()
			object := filepath.Join(root, "objects", "receipts", "event")
			if err := os.MkdirAll(filepath.Dir(object), 0o750); err != nil {
				t.Fatal(err)
			}
			stage, err := os.CreateTemp(filepath.Dir(object), ".upload-*")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = stage.WriteString("recovered"); err != nil {
				t.Fatal(err)
			}
			if err = stage.Sync(); err != nil {
				t.Fatal(err)
			}
			if err = stage.Close(); err != nil {
				t.Fatal(err)
			}
			stagePath := stage.Name()
			if published {
				if err = os.Rename(stagePath, object); err != nil {
					t.Fatal(err)
				}
			}
			transactions := filepath.Join(root, "transactions")
			if err = os.MkdirAll(transactions, 0o750); err != nil {
				t.Fatal(err)
			}
			m := Meta{ID: "receipts/event", Size: int64(len("recovered")), Created: time.Now().UTC(), Revision: "recovered-revision", TraceID: "trace-recovered"}
			j := transactionJournal{Operation: "put", ID: m.ID, Stage: stagePath, Meta: m}
			if err = writeJSONAtomic(filepath.Join(transactions, "interrupted.json"), j); err != nil {
				t.Fatal(err)
			}
			h, err := newHandler(root, slog.New(slog.DiscardHandler), testBlobLimits, "")
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(h)
			defer srv.Close()
			assertObjectAndMetaRevision(t, srv.URL, m.ID, "recovered", `"recovered-revision"`)
			waitForTraceIndex(t, root)
			if entries, err := os.ReadDir(transactions); err != nil || len(entries) != 0 {
				t.Fatalf("journals after recovery: %v %v", entries, err)
			}
		})
	}
}

func TestStartupRecoversInterruptedDelete(t *testing.T) {
	root := t.TempDir()
	h, err := newHandler(root, slog.New(slog.DiscardHandler), testBlobLimits, "")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	put := do(t, http.MethodPut, srv.URL+"/blobs/runs/delete-me", "old", map[string]string{headerTrace: "delete-trace"})
	if put.StatusCode != http.StatusNoContent {
		t.Fatalf("PUT: %d", put.StatusCode)
	}
	srv.Close()
	j := transactionJournal{Operation: "delete", ID: "runs/delete-me", PreviousTrace: "delete-trace"}
	if err = writeJSONAtomic(filepath.Join(root, "transactions", "interrupted-delete.json"), j); err != nil {
		t.Fatal(err)
	}
	h, err = newHandler(root, slog.New(slog.DiscardHandler), testBlobLimits, "")
	if err != nil {
		t.Fatal(err)
	}
	srv = httptest.NewServer(h)
	defer srv.Close()
	if got := do(t, http.MethodGet, srv.URL+"/blobs/runs/delete-me", "", nil); got.StatusCode != http.StatusNotFound {
		t.Fatalf("GET after recovery: %d", got.StatusCode)
	}
	if got := traced(t, srv.URL, "delete-trace"); len(got) != 0 {
		t.Fatalf("trace after recovery: %+v", got)
	}
	waitForTraceIndex(t, root)
}

func assertObjectAndMetaRevision(t *testing.T, base, id, wantBody, wantETag string) {
	t.Helper()
	get := do(t, http.MethodGet, base+"/blobs/"+id, "", nil)
	if get.StatusCode != http.StatusOK || string(get.Body) != wantBody || get.Header.Get("ETag") != wantETag {
		t.Fatalf("GET: %d body %q ETag %q", get.StatusCode, get.Body, get.Header.Get("ETag"))
	}
	metaResp := do(t, http.MethodGet, base+"/meta/"+id, "", nil)
	var m Meta
	if err := json.Unmarshal(metaResp.Body, &m); err != nil || metaResp.StatusCode != http.StatusOK {
		t.Fatalf("meta: %d %v", metaResp.StatusCode, err)
	}
	if quoteETag(m.Revision) != wantETag || m.Size != int64(len(wantBody)) {
		t.Fatalf("meta %+v, GET ETag %q", m, wantETag)
	}
	head := do(t, http.MethodHead, base+"/blobs/"+id, "", nil)
	if head.StatusCode != http.StatusOK || head.Header.Get("ETag") != wantETag {
		t.Fatalf("HEAD: %d ETag %q", head.StatusCode, head.Header.Get("ETag"))
	}
}

func TestSlowDownloadDoesNotBlockMutation(t *testing.T) {
	srv, _ := newTestServer(t)
	url := srv.URL + "/blobs/large"
	response := do(t, http.MethodPut, url, strings.Repeat("a", 16<<20), nil)
	if response.StatusCode != http.StatusNoContent {
		t.Fatal(response.Status)
	}
	// The download stays open, with its body unread, while the object is replaced.
	downloadRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	download, err := http.DefaultClient.Do(downloadRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := download.Body.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()
	oldRevision := download.Header.Get("ETag")
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPut, url, strings.NewReader("replacement"))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("If-Match", oldRevision)
	client := &http.Client{Timeout: 2 * time.Second}
	changed, err := client.Do(request)
	if err != nil {
		t.Fatalf("slow download blocked the writer: %v", err)
	}
	if err = changed.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if changed.StatusCode != http.StatusNoContent || changed.Header.Get("ETag") == oldRevision {
		t.Fatalf("replacement failed: %s", changed.Status)
	}
	prefix := make([]byte, 8)
	if _, err = io.ReadFull(download.Body, prefix); err != nil || string(prefix) != "aaaaaaaa" {
		t.Fatalf("download lost its original snapshot: %q, %v", prefix, err)
	}
}

func TestSlowUploadDoesNotBlockOtherKeys(t *testing.T) {
	srv, _ := newTestServer(t)
	pr, pw := io.Pipe()
	uploadDone := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, srv.URL+"/blobs/slow/a", pr)
		if err != nil {
			uploadDone <- err
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			uploadDone <- err
			return
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			uploadDone <- fmt.Errorf("unexpected status %s", resp.Status)
			return
		}
		uploadDone <- nil
	}()
	// Write one chunk so the server has started reading the slow PUT body.
	if _, err := pw.Write([]byte("part1-")); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 2 * time.Second}
	otherReq, err := http.NewRequestWithContext(t.Context(), http.MethodPut, srv.URL+"/blobs/fast/b", strings.NewReader("hello"))
	if err != nil {
		t.Fatal(err)
	}
	otherResp, err := client.Do(otherReq)
	if err != nil {
		t.Fatalf("slow upload blocked unrelated PUT: %v", err)
	}
	_ = otherResp.Body.Close()
	if otherResp.StatusCode != http.StatusNoContent {
		t.Fatalf("unrelated PUT status = %s", otherResp.Status)
	}
	if _, err := pw.Write([]byte("part2")); err != nil {
		t.Fatal(err)
	}
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-uploadDone; err != nil {
		t.Fatalf("slow upload failed: %v", err)
	}
}

func TestConcurrentPutAndDeleteInSameDirectoryNeverPrunesActiveDir(t *testing.T) {
	srv, _ := newTestServer(t)
	const workers = 6
	const iterations = 25

	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			client := &http.Client{Timeout: 5 * time.Second}
			for i := range iterations {
				key := fmt.Sprintf("workflow-events/w%d-k%d.json", workerID, i)
				putReq, err := http.NewRequestWithContext(t.Context(), http.MethodPut, srv.URL+"/blobs/"+key, strings.NewReader(`{"ok":true}`))
				if err != nil {
					errCh <- err
					return
				}
				putResp, err := client.Do(putReq)
				if err != nil {
					errCh <- err
					return
				}
				body, _ := io.ReadAll(putResp.Body)
				_ = putResp.Body.Close()
				if putResp.StatusCode != http.StatusNoContent {
					errCh <- fmt.Errorf("PUT %s: %d %s", key, putResp.StatusCode, string(body))
					return
				}

				delReq, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, srv.URL+"/blobs/"+key, http.NoBody)
				if err != nil {
					errCh <- err
					return
				}
				delResp, err := client.Do(delReq)
				if err != nil {
					errCh <- err
					return
				}
				delBody, _ := io.ReadAll(delResp.Body)
				_ = delResp.Body.Close()
				if delResp.StatusCode != http.StatusNoContent {
					errCh <- fmt.Errorf("DELETE %s: %d %s", key, delResp.StatusCode, string(delBody))
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
