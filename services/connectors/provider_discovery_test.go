package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestProviderDiscoveryListsCapabilitiesWithoutReturningCredentials(t *testing.T) {
	cases := []struct{ kind, path, body, namespace, remoteID string }{
		{kindGitLab, "/api/v4/projects", `[{"id":42,"path_with_namespace":"acme/platform/app","http_url_to_repo":"INSTANCE/acme/platform/app.git","default_branch":"main","permissions":{"project_access":{"access_level":40}}}]`, "acme/platform", "42"},
		{kindForgejo, "/api/v1/user/repos", `[{"id":43,"full_name":"acme/app","clone_url":"INSTANCE/acme/app.git","default_branch":"main","permissions":{"pull":true,"push":true,"admin":true}}]`, "acme", "43"},
		{kindGitea, "/api/v1/user/repos", `[{"id":44,"full_name":"acme/app","clone_url":"INSTANCE/acme/app.git","default_branch":"trunk","permissions":{"pull":true,"push":false,"admin":false}}]`, "acme", "44"},
		{kindBitbucket, "/2.0/repositories", `{"values":[{"uuid":"{45}","full_name":"acme/app","mainbranch":{"name":"main"},"links":{"clone":[{"name":"https","href":"INSTANCE/acme/app.git"}]}}]}`, "acme", "{45}"},
		{kindAzure, "/org/_apis/git/repositories", `{"value":[{"id":"46","name":"app","remoteUrl":"INSTANCE/org/project/_git/app","defaultBranch":"refs/heads/main","project":{"name":"project"}}]}`, "project", "46"},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			serverURL := ""
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.path {
					t.Errorf("path = %s, want %s", r.URL.Path, tc.path)
				}
				auth := r.Header.Get("Authorization") + r.Header.Get("PRIVATE-TOKEN")
				if !strings.Contains(auth, "discovery-token") && tc.kind != kindAzure {
					t.Errorf("authorization = %q", auth)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(strings.ReplaceAll(tc.body, "INSTANCE", serverURL)))
			}))
			defer server.Close()
			serverURL = server.URL
			instance := server.URL
			if tc.kind == kindAzure {
				instance += "/org"
			}
			w := newWorld(t)
			status, out := w.call(http.MethodPost, "/api/git/providers/"+tc.kind+"/discover", map[string]any{"instance": instance, "token": "discovery-token"})
			if status != http.StatusOK {
				t.Fatalf("status %d: %v", status, out)
			}
			repos, ok := out["repositories"].([]any)
			if !ok || len(repos) != 1 {
				t.Fatalf("repositories = %v", out)
			}
			repo, ok := repos[0].(map[string]any)
			if !ok {
				t.Fatalf("repository shape = %T", repos[0])
			}
			encoded, _ := json.Marshal(out)
			if repo["namespace"] != tc.namespace || repo["remote_id"] != tc.remoteID || strings.Contains(string(encoded), "discovery-token") {
				t.Fatalf("repository = %v", repo)
			}
			if _, ok := repo["capabilities"].(map[string]any); !ok {
				t.Fatalf("capabilities = %v", repo["capabilities"])
			}
		})
	}
}

func TestProviderDiscoveryPaginatesAndRejectsChangedOrigin(t *testing.T) {
	page := 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		page++
		w.Header().Set("Content-Type", "application/json")
		if page == 1 {
			w.Header().Set("Link", `<`+server.URL+`/api/v4/projects?page=2>; rel="next"`)
		}
		_, _ = w.Write([]byte(`[{"id":` + string(rune('0'+page)) + `,"path_with_namespace":"acme/app` + string(rune('0'+page)) + `","http_url_to_repo":"` + server.URL + `/acme/app.git"}]`))
	}))
	defer server.Close()
	w := newWorld(t)
	status, out := w.call(http.MethodPost, "/api/git/providers/gitlab/discover", map[string]any{"instance": server.URL, "token": "token"})
	repos, ok := out["repositories"].([]any)
	if status != http.StatusOK || !ok || len(repos) != 2 || page != 2 {
		t.Fatalf("pagination: status %d, pages %d, %v", status, page, out)
	}

	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[]`)) }))
	defer evil.Close()
	page = 0
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", `<`+evil.URL+`/api/v4/projects>; rel="next"`)
		_, _ = w.Write([]byte(`[]`))
	})
	status, out = w.call(http.MethodPost, "/api/git/providers/gitlab/discover", map[string]any{"instance": server.URL, "token": "secret-sentinel"})
	encoded, _ := json.Marshal(out)
	if status != http.StatusBadGateway || strings.Contains(string(encoded), "secret-sentinel") {
		t.Fatalf("changed origin: status %d %s", status, encoded)
	}
}

func TestProviderDiscoveryPaginationHeadersStayOnCurrentOrigin(t *testing.T) {
	current, err := url.Parse("https://dev.azure.com/org/_apis/git/repositories?api-version=7.1")
	if err != nil {
		t.Fatal(err)
	}
	header := http.Header{"X-Ms-Continuationtoken": []string{"next cursor"}}
	next := discoveryHeaderNext(kindAzure, current, header)
	parsed, err := url.Parse(next)
	if err != nil || parsed.Host != current.Host || parsed.Query().Get("continuationToken") != "next cursor" {
		t.Fatalf("Azure next = %q, err %v", next, err)
	}
	header = http.Header{"X-Next-Page": []string{"3"}}
	next = discoveryHeaderNext(kindGitLab, current, header)
	parsed, err = url.Parse(next)
	if err != nil || parsed.Query().Get("page") != "3" {
		t.Fatalf("GitLab next = %q, err %v", next, err)
	}
}

func TestProviderDiscoveryErrorsRedactEncodedCredential(t *testing.T) {
	token := "developer@example.com:secret-token"
	encoded := base64.StdEncoding.EncodeToString([]byte(token))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(token + " " + encoded))
	}))
	defer server.Close()
	w := newWorld(t)
	status, out := w.call(http.MethodPost, "/api/git/providers/bitbucket/discover", map[string]any{"instance": server.URL, "token": token})
	answer, _ := json.Marshal(out)
	if status != http.StatusBadGateway || strings.Contains(string(answer), token) || strings.Contains(string(answer), encoded) {
		t.Fatalf("redaction: status %d %s", status, answer)
	}
}

func TestDiscoveryRejectsCloneIdentityFromAnotherHost(t *testing.T) {
	row := map[string]any{"id": float64(42), "path_with_namespace": "acme/app", "http_url_to_repo": "https://evil.example/acme/app.git"}
	if repo, ok := decodeDiscoveredRepository(kindGitLab, "https://gitlab.example", row); ok {
		t.Fatalf("changed clone host accepted: %#v", repo)
	}
	bitbucket := map[string]any{"uuid": "{42}", "full_name": "acme/app", "links": map[string]any{"clone": []any{map[string]any{"name": "https", "href": "https://bitbucket.org/acme/app.git"}}}}
	if repo, ok := decodeDiscoveredRepository(kindBitbucket, "https://bitbucket.org", bitbucket); !ok || repo.RemoteID != "{42}" {
		t.Fatalf("Bitbucket clone identity rejected: %#v", repo)
	}
	instance, err := url.Parse("https://bitbucket.org")
	if err != nil {
		t.Fatal(err)
	}
	start := discoveryStart(kindBitbucket, instance)
	if !strings.HasPrefix(start, "https://api.bitbucket.org/2.0/") {
		t.Fatalf("Bitbucket discovery API = %q", start)
	}
}
