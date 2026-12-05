package transport

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTransportClientRetryRedirectAndScrub(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/retry":
			if attempts.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "slow down")
				return
			}
			_, _ = io.WriteString(w, `{"ok":true}`)
		case "/graphql":
			_, _ = io.WriteString(w, `{"errors":[{"message":"bad token sec-abc"}]}`)
		case "/graphql-ok":
			_, _ = io.WriteString(w, `{"data":{"ok":true}}`)
		case "/bad-json":
			_, _ = io.WriteString(w, `{bad`)
		case "/json-ok":
			_, _ = io.WriteString(w, `{"hello":"world"}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "failed with sec-abc")
		}
	}))
	t.Cleanup(srv.Close)

	tc := NewClient(srv.Client(), 5*time.Second, 1<<20)

	// Redirect refused.
	if _, err := tc.Do(t.Context(), http.MethodGet, srv.URL+"/redirect", nil, nil); err == nil {
		t.Fatal("expected redirect refusal error")
	}

	// 429 retried and succeeds on 2nd attempt.
	var res map[string]bool
	if _, err := tc.DoJSON(t.Context(), http.MethodGet, srv.URL+"/retry", nil, nil, &res); err != nil || !res["ok"] || attempts.Load() != 2 {
		t.Fatalf("retry result=%v err=%v attempts=%d", res, err, attempts.Load())
	}

	// Secret scrubbed from GraphQL and HTTP errors.
	if err := tc.DoGraphQL(t.Context(), srv.URL+"/graphql", map[string]string{"Authorization": "Bearer sec-abc"}, "query {}", nil, nil, "sec-abc"); err == nil || strings.Contains(err.Error(), "sec-abc") {
		t.Fatalf("expected scrubbed GraphQL error, got %v", err)
	}
	if _, err := tc.DoJSON(t.Context(), http.MethodGet, srv.URL+"/other", nil, nil, nil, "sec-abc"); err == nil || strings.Contains(err.Error(), "sec-abc") {
		t.Fatalf("expected scrubbed JSON error, got %v", err)
	}

	var okOut map[string]string
	if _, err := tc.DoJSON(t.Context(), http.MethodGet, srv.URL+"/json-ok", nil, nil, &okOut); err != nil || okOut["hello"] != "world" {
		t.Fatalf("okOut=%v err=%v", okOut, err)
	}
	if _, err := ValidateHTTPURL("ftp://example.com"); err == nil {
		t.Fatal("expected ftp scheme error")
	}
	if _, err := ValidateHTTPURL("https://example.com/hook"); err != nil {
		t.Fatalf("expected valid url, got %v", err)
	}
	if tc.HTTPClient() == nil || tc.MaxResponseBytes() != 1<<20 {
		t.Fatal("accessors mismatch")
	}
	if got := parseRetryAfter("3", 5*time.Second); got != 3*time.Second {
		t.Fatalf("parseRetryAfter=%v", got)
	}
	if got := parseRetryAfter("99", 5*time.Second); got != 5*time.Second {
		t.Fatalf("parseRetryAfter cap=%v", got)
	}
	var gqlOut struct {
		OK bool `json:"ok"`
	}
	if err := tc.DoGraphQL(t.Context(), srv.URL+"/graphql-ok", nil, "query {}", map[string]any{"x": 1}, &gqlOut); err != nil || !gqlOut.OK {
		t.Fatalf("DoGraphQL ok=%+v err=%v", gqlOut, err)
	}
	if err := tc.DoGraphQL(t.Context(), srv.URL+"/bad-json", nil, "query {}", nil, &gqlOut); err == nil {
		t.Fatal("expected DoGraphQL JSON decode error")
	}
	if _, err := tc.DoJSON(t.Context(), http.MethodPost, srv.URL+"/bad-json", nil, map[string]string{"a": "b"}, &res); err == nil {
		t.Fatal("expected DoJSON decode error")
	}
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := sleepWithContext(cancelCtx, time.Second); err == nil {
		t.Fatal("expected canceled sleepWithContext error")
	}
}
