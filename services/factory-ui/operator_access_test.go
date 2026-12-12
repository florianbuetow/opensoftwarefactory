package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestPodCannotBorrowOperatorProxy(t *testing.T) {
	h := operatorAccess(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }), netip.MustParsePrefix("10.244.0.0/24"))
	for remote, want := range map[string]int{"10.244.0.33:4512": 403, "[::ffff:10.244.0.25]:7834": 403, "invalid": 403, "10.244.0.1:8082": 204, "127.0.0.1:8082": 204} {
		r := httptest.NewRequest("GET", "/api/agents/agents", http.NoBody)
		r.RemoteAddr = remote
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("%s returned %d want %d", remote, w.Code, want)
		}
	}
}
