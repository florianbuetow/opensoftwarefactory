package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGitHubMCPProxyInjectsAppTokenAndStreams(t *testing.T) {
	w := newWorld(t)
	pemStr, pub := generateTestRSAPEM(t)
	hub := newFakeGitHubAppServer(t, pub)
	hub.now = w.s.now
	app, err := newGitHubApp("12345", "factory-bot", pemStr, "", hub.srv.URL, hub.srv.Client(), w.s.now, testGitHubAppConfig)
	if err != nil {
		t.Fatal(err)
	}
	w.s.githubApp = app
	w.s.githubAPI = hub.srv.URL
	w.s.githubGitBase = hub.srv.URL

	// Unconnected / plain / public repositories are rejected cleanly.
	w.repository("plain-repo", map[string]any{"url": "http://git-host:8080/plain.git"})
	st, _ := w.call("POST", "/api/github/mcp/plain-repo", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	if st != 409 {
		t.Fatalf("plain repo status=%d, want 409", st)
	}
	st, _ = w.call("POST", "/api/github/mcp/missing", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	if st != 404 {
		t.Fatalf("missing repo status=%d, want 404", st)
	}

	// Register an App-backed repo.
	st, _ = w.call("POST", "/api/git/github/app/select", map[string]any{
		"name": "claims", "installation_id": 42, "full_name": "acme/claims",
	})
	if st != 200 {
		t.Fatalf("select status=%d", st)
	}

	const modeJSON = "json"
	var gotMethod, gotAuth, gotCookie, gotProto, gotSess string
	mode := modeJSON
	mcpUpstream := httptest.NewServer(http.HandlerFunc(func(wr http.ResponseWriter, req *http.Request) {
		gotMethod = req.Method
		gotAuth = req.Header.Get("Authorization")
		gotCookie = req.Header.Get("Cookie")
		gotProto = req.Header.Get("MCP-Protocol-Version")
		gotSess = req.Header.Get("Mcp-Session-Id")
		switch mode {
		case "sse":
			wr.Header().Set("Content-Type", "text/event-stream")
			wr.Header().Set("Mcp-Session-Id", "sess-2")
			wr.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(wr, "data: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{}}\n\n")
		case "redirect":
			http.Redirect(wr, req, "https://evil.example/mcp", http.StatusFound)
		case "error-leak":
			wr.Header().Set("Content-Type", "application/json")
			wr.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(wr, `{"error":"upstream rejected `+hub.currentToken+`"}`)
		default:
			wr.Header().Set("Content-Type", "application/json")
			wr.Header().Set("Mcp-Session-Id", "sess-1")
			_, _ = io.WriteString(wr, `{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`)
		}
	}))
	defer mcpUpstream.Close()
	w.s.githubMCPURL = mcpUpstream.URL

	// GET returns 405 matching streamable-http behavior.
	getRec := httptest.NewRecorder()
	w.handler.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/github/mcp/claims", http.NoBody))
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status=%d", getRec.Code)
	}

	// Spoofed Authorization and Cookie headers are stripped and replaced with the App installation token.
	postReq := httptest.NewRequest(http.MethodPost, "/api/github/mcp/claims", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	postReq.Header.Set("Authorization", "Bearer ghp_spoofed")
	postReq.Header.Set("Cookie", "session=evil")
	postReq.Header.Set("MCP-Protocol-Version", "2025-11-25")
	postReq.Header.Set("Mcp-Session-Id", "client-sess")
	postReq.Header.Set("Content-Type", "application/json")
	postRec := httptest.NewRecorder()
	w.handler.ServeHTTP(postRec, postReq)
	if postRec.Code != 200 || gotAuth != "Bearer "+hub.currentToken || gotCookie != "" || gotProto != "2025-11-25" || gotSess != "client-sess" {
		t.Fatalf("code=%d auth=%q cookie=%q proto=%q sess=%q", postRec.Code, gotAuth, gotCookie, gotProto, gotSess)
	}
	if postRec.Header().Get("Mcp-Session-Id") != "sess-1" {
		t.Fatalf("response session header=%q", postRec.Header().Get("Mcp-Session-Id"))
	}

	// SSE stream passes through with headers.
	mode = "sse"
	sseReq := httptest.NewRequest(http.MethodPost, "/api/github/mcp/claims", bytes.NewBufferString(`{"jsonrpc":"2.0","id":2,"method":"tools/call"}`))
	sseRec := httptest.NewRecorder()
	w.handler.ServeHTTP(sseRec, sseReq)
	if sseRec.Code != 200 || sseRec.Header().Get("Content-Type") != "text/event-stream" || !strings.Contains(sseRec.Body.String(), `"id":2`) {
		t.Fatalf("sse code=%d ct=%q body=%q", sseRec.Code, sseRec.Header().Get("Content-Type"), sseRec.Body.String())
	}

	// DELETE session teardown forwards with App token.
	mode = modeJSON
	delReq := httptest.NewRequest(http.MethodDelete, "/api/github/mcp/claims", http.NoBody)
	delReq.Header.Set("Mcp-Session-Id", "sess-2")
	delRec := httptest.NewRecorder()
	w.handler.ServeHTTP(delRec, delReq)
	if delRec.Code != 200 || gotMethod != http.MethodDelete || gotSess != "sess-2" {
		t.Fatalf("delete code=%d method=%s sess=%q", delRec.Code, gotMethod, gotSess)
	}

	// Upstream redirect is rejected before following.
	mode = "redirect"
	redirRec := httptest.NewRecorder()
	w.handler.ServeHTTP(redirRec, httptest.NewRequest(http.MethodPost, "/api/github/mcp/claims", bytes.NewBufferString(`{}`)))
	if redirRec.Code != 502 {
		t.Fatalf("redirect status=%d", redirRec.Code)
	}

	// Upstream errors scrub the installation token.
	mode = "error-leak"
	errRec := httptest.NewRecorder()
	w.handler.ServeHTTP(errRec, httptest.NewRequest(http.MethodPost, "/api/github/mcp/claims", bytes.NewBufferString(`{}`)))
	if errRec.Code != 502 || strings.Contains(errRec.Body.String(), hub.currentToken) {
		t.Fatalf("error code=%d body=%s", errRec.Code, errRec.Body.String())
	}

	// Token rotation re-mints transparently when clock approaches expiry.
	w.advance(58 * time.Minute)
	mode = modeJSON
	rotRec := httptest.NewRecorder()
	w.handler.ServeHTTP(rotRec, httptest.NewRequest(http.MethodPost, "/api/github/mcp/claims", bytes.NewBufferString(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)))
	if rotRec.Code != 200 || hub.mintCount < 2 || gotAuth != "Bearer "+hub.currentToken {
		t.Fatalf("rotation code=%d mintCount=%d gotAuth=%q want=%q", rotRec.Code, hub.mintCount, gotAuth, hub.currentToken)
	}
	var parsed map[string]any
	if err := json.Unmarshal(rotRec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid json response: %v", err)
	}
}
