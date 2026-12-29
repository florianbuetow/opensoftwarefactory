package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// The provider and Git helper are independent of connector persistence. Drop
// the response before or after their simulated write and keep counting across
// connector restarts. Only local helper traffic may reach an actual socket.
type interruptedPublication struct {
	podHost   string
	operation string
	applied   bool
	attempts  int
	effects   int
}

func (p *interruptedPublication) RoundTrip(req *http.Request) (*http.Response, error) {
	operation := "create"
	if req.URL.Host == p.podHost {
		if req.URL.Path != "/push" || p.operation != publishPush {
			return http.DefaultTransport.RoundTrip(req)
		}
		operation = publishPush
	} else if strings.HasSuffix(req.URL.Path, "/notes") || strings.HasSuffix(req.URL.Path, "/comments") || strings.HasSuffix(req.URL.Path, "/threads") {
		operation = "comment"
	}
	if req.Body != nil {
		if err := req.Body.Close(); err != nil {
			return nil, err
		}
	}
	if req.Method != http.MethodPost {
		return nil, fmt.Errorf("unexpected provider request %s", req.Method)
	}
	if operation == p.operation {
		p.attempts++
		if p.applied {
			p.effects++
		}
		return nil, io.ErrUnexpectedEOF
	}
	// Establish the provider's change request before interrupting a comment.
	const opened = `{"number":7,"id":7,"iid":7,"pullRequestId":7,"html_url":"https://example.test/7","web_url":"https://example.test/7","url":"https://example.test/7","links":{"html":{"href":"https://example.test/7"}}}`
	return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader(opened)), Header: make(http.Header)}, nil
}

func TestProviderPublicationResponseLoss(t *testing.T) {
	for _, host := range []struct{ name, kind, url string }{
		{"github-app", kindGitHub, ""},
		{"github-token", kindGitHub, "https://github.com/acme/claims"},
		{"gitlab.com", kindGitLab, "https://gitlab.com/acme/sub/claims.git"},
		{"gitlab-self", kindGitLab, "https://gitlab.example/acme/sub/claims.git"},
		{"forgejo", kindForgejo, "https://forge.example/acme/claims.git"},
		{"codeberg", kindForgejo, "https://codeberg.org/acme/claims.git"},
		{"gitea", kindGitea, "https://gitea.example/acme/claims.git"},
		{"bitbucket", kindBitbucket, "https://bitbucket.org/acme/claims.git"},
		{"azure", kindAzure, "https://dev.azure.com/acme/team/_git/claims"},
	} {
		for _, op := range []string{publishPush, "create", "comment"} {
			for _, applied := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/applied-%t", host.name, op, applied), func(t *testing.T) {
					w := newWorld(t)
					if host.name == "github-app" {
						pemStr, pub := generateTestRSAPEM(t)
						hub := newFakeGitHubAppServer(t, pub)
						hub.now = w.s.now
						app, err := newGitHubApp("12345", "factory-bot", pemStr, hub.srv.URL, hub.srv.Client(), w.s.now, testGitHubAppConfig)
						if err != nil {
							t.Fatal(err)
						}
						w.s.githubApp, w.s.githubAPI, w.s.githubGitBase = app, hub.srv.URL, hub.srv.URL
						if status, out := w.call("POST", "/api/git/github/app/select", map[string]any{"name": "test-web", "installation_id": 42, "full_name": "acme/claims"}); status != 200 {
							t.Fatalf("select %d %v", status, out)
						}
					} else {
						w.repository("test-web", map[string]any{"kind": host.kind, "url": host.url, "credential": "read-write", "token": secret, "approve_publish": false})
					}
					remote := &interruptedPublication{podHost: strings.TrimPrefix(w.pod.srv.URL, "http://"), operation: op, applied: applied}
					w.s.http = &http.Client{Transport: remote}
					w.s.podHTTP = w.s.http
					checkInterruptedPublication(t, w, remote)
				})
			}
		}
	}
}

func checkInterruptedPublication(t *testing.T, w *world, remote *interruptedPublication) {
	t.Helper()
	const (
		pushTool    = "push_branch"
		createTool  = "create_pull_request"
		commentTool = "comment_on_pull_request"
		run         = "run-loss"
	)
	agent := "test/pod-publisher@v1"
	id := w.devpod(map[string]any{"repository": "test-web", "work_branch": "test/web-" + run, "run": run})
	args := map[string]any{"title": "Test", "body": "once"}
	tool := pushTool
	if remote.operation != publishPush {
		if ok, _, msg := w.tool(id, run, agent, tool, nil); !ok {
			t.Fatal(msg)
		}
		tool = createTool
		if remote.operation == "comment" {
			if ok, _, msg := w.tool(id, run, agent, tool, args); !ok {
				t.Fatal(msg)
			}
			agent = "test/pod-inspector@v1"
			tool = commentTool
			delete(args, "title")
		}
	} else {
		args = map[string]any{}
	}
	payload := map[string]any{"tool": tool, "args": args, "agent": agent, "run": run, "operation_id": "lost-1"}
	path := "/api/devpods/" + id + "/tool"
	_, first := w.call("POST", path, payload)
	if first["ok"] != false || !strings.Contains(as[string](t, first["error"]), "unresolved") || remote.attempts != 1 {
		t.Fatalf("first %v attempts %d", first, remote.attempts)
	}
	prior := w.s
	w.s = w.start(prior.registry)
	w.s.http, w.s.githubApp, w.s.githubAPI = prior.http, prior.githubApp, prior.githubAPI
	w.s.podHTTP = prior.podHTTP
	w.handler = w.s.routes()
	_, retry := w.call("POST", path, payload)
	if retry["ok"] != false || !strings.Contains(as[string](t, retry["error"]), "unknown or in-flight") || remote.attempts != 1 || (remote.effects == 1) != remote.applied {
		t.Fatalf("retry %v attempts %d effects %d", retry, remote.attempts, remote.effects)
	}
	t.Logf("attempts=%d effects=%d retry=refused state=unresolved", remote.attempts, remote.effects)
}
