package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

var mcpRequestHeaders = []string{
	"Accept",
	"Content-Type",
	"Mcp-Session-Id",
	"MCP-Protocol-Version",
	"Last-Event-ID",
}

var mcpResponseHeaders = []string{
	"Content-Type",
	"Mcp-Session-Id",
	"MCP-Protocol-Version",
	"Cache-Control",
}

// proxyGitHubMCP authenticates streamable-http calls from mcp-gateway to the shared
// github-mcp-server using a freshly validated short-lived GitHub App installation token.
func (s *service) proxyGitHubMCP(w http.ResponseWriter, r *http.Request) {
	if s.githubApp == nil {
		s.fail(w, 422, errors.New("GitHub App is not configured on this Factory"))
		return
	}
	target := strings.TrimSpace(s.githubMCPURL)
	if target == "" {
		s.fail(w, 502, errors.New("GITHUB_MCP_URL is not configured"))
		return
	}
	repo, err := s.loadRepository(r.Context(), r.PathValue("repo"))
	if errors.Is(err, errNotFound) {
		s.fail(w, 404, errors.New("this repository does not exist"))
		return
	}
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	if repo.Kind != kindGitHub || repo.GitHubInstallationID == nil || *repo.GitHubInstallationID <= 0 {
		s.fail(w, 409, fmt.Errorf("repository %q is not connected through a GitHub App installation", repo.Name))
		return
	}
	token, err := s.githubApp.installationToken(r.Context(), *repo.GitHubInstallationID)
	if err != nil {
		s.fail(w, 502, err)
		return
	}

	var body []byte
	if r.Method != http.MethodDelete {
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, int64(s.cfg.githubMaxMCPBodyBytes)))
		if err != nil {
			s.fail(w, 400, fmt.Errorf("reading MCP request body: %w", err))
			return
		}
	}
	var reader io.Reader = http.NoBody
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	// Target URL is operator-configured GITHUB_MCP_URL.
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, target, reader)
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	for _, key := range mcpRequestHeaders {
		if val := r.Header.Get(key); val != "" {
			upReq.Header.Set(key, val)
		}
	}
	// Strip any caller-provided Authorization/Cookie headers; only inject the installation token.
	upReq.Header.Del("Cookie")
	upReq.Header.Set("Authorization", "Bearer "+token)

	resp, err := noRedirectClient(s.http).Do(upReq)
	if err != nil {
		s.fail(w, 502, fmt.Errorf("reaching GitHub MCP server: %s", scrubSecret(err.Error(), token)))
		return
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			s.log.Warn("closing GitHub MCP response body failed", "error", closeErr)
		}
	}()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		s.fail(w, 502, errors.New("GitHub MCP server redirected unexpectedly"))
		return
	}
	copyMCPHeaders(w.Header(), resp.Header, mcpResponseHeaders)
	if resp.StatusCode >= 400 {
		errData, readErr := io.ReadAll(io.LimitReader(resp.Body, s.cfg.githubMaxMCPErrorBytes))
		if readErr != nil {
			s.fail(w, 502, fmt.Errorf("reading GitHub MCP error response: %s", scrubSecret(readErr.Error(), token)))
			return
		}
		w.WriteHeader(resp.StatusCode)
		if _, writeErr := io.WriteString(w, scrubSecret(string(errData), token)); writeErr != nil {
			s.log.Warn("writing GitHub MCP error response failed", "error", writeErr)
		}
		return
	}
	w.WriteHeader(resp.StatusCode)
	streamMCPBody(w, resp.Body)
}

func copyMCPHeaders(dst, src http.Header, keys []string) {
	for _, key := range keys {
		if val := src.Get(key); val != "" {
			dst.Set(key, val)
		}
	}
}

func streamMCPBody(w http.ResponseWriter, body io.Reader) {
	flusher, canFlush := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}
