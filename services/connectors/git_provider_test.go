package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestProviderPullRequestAPIsUseExactRemoteAndRotatedCredential(t *testing.T) {
	const namespace = "acme"
	cases := []struct {
		kind, path, response string
		number               int
	}{
		{kindGitLab, "/api/v4/projects/project-42/merge_requests", `{"iid":7,"web_url":"https://gitlab.example/p/merge_requests/7"}`, 7},
		{kindForgejo, "/api/v1/repos/acme/app/pulls", `{"number":8,"html_url":"https://forge.example/acme/app/pulls/8"}`, 8},
		{kindGitea, "/api/v1/repos/acme/app/pulls", `{"number":9,"html_url":"https://gitea.example/acme/app/pulls/9"}`, 9},
		{kindBitbucket, "/2.0/repositories/acme/app/pullrequests", `{"id":10,"links":{"html":{"href":"https://bitbucket.example/acme/app/pull-requests/10"}}}`, 10},
		{kindAzure, "/organization/platform/_apis/git/repositories/repository-42/pullrequests", `{"pullRequestId":11,"url":"https://azure.example/pr/11"}`, 11},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			requests := 0
			changePath := tc.path + "/" + strconv.Itoa(tc.number)
			commentPath := changePath + "/comments"
			if tc.kind == kindGitLab {
				commentPath = changePath + "/notes"
			} else if tc.kind == kindAzure {
				commentPath = changePath + "/threads"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				wantPath := tc.path
				if requests == 2 || requests == 3 {
					wantPath = changePath
				} else if requests == 4 {
					wantPath = commentPath
				}
				if r.URL.Path != wantPath {
					t.Errorf("path = %s, want %s", r.URL.Path, wantPath)
				}
				if tc.kind == kindAzure && r.URL.Query().Get("api-version") != "7.1" {
					t.Errorf("api-version = %q", r.URL.Query().Get("api-version"))
				}
				auth := r.Header.Get("Authorization") + r.Header.Get("PRIVATE-TOKEN")
				if auth == "" || (tc.kind != kindAzure && !strings.Contains(auth, "rotated-token")) {
					t.Errorf("credential header = %q", auth)
				}
				if r.Method != http.MethodGet {
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if requests < 3 && body["title"] != "Provider change" {
						t.Errorf("body = %v", body)
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.response))
			}))
			defer server.Close()

			w := newWorld(t)
			instance, cloneURL, repoNamespace, remoteID := server.URL, server.URL+"/acme/app.git", namespace, "acme/app"
			switch tc.kind {
			case kindGitLab:
				remoteID = "project-42"
			case kindAzure:
				instance, cloneURL, repoNamespace, remoteID = server.URL+"/organization", server.URL+"/organization/platform/_git/app", "platform", "repository-42"
			}
			w.repository("provider", map[string]any{
				"kind": tc.kind, "url": cloneURL, "instance": instance, "namespace": repoNamespace,
				"remote_id": remoteID, "credential": "read-write", "token": "rotated-token",
			})
			repo, err := w.s.loadRepository(t.Context(), "provider")
			if err != nil {
				t.Fatal(err)
			}
			provider := apiPullRequestProvider{s: w.s, kind: tc.kind}
			number, address, err := provider.open(t.Context(), &devPod{SourceBranch: "main", WorkBranch: "agent/change"}, &repo, "Provider change", "Body")
			if err != nil || number != tc.number {
				t.Fatalf("open = number %d, requests %d, err %v", number, requests, err)
			}
			pr := &pullRequest{Number: number, URL: address, Title: "Provider change", Body: "Updated body"}
			if err = provider.edit(t.Context(), &repo, pr); err != nil {
				t.Fatal(err)
			}
			if _, err = provider.read(t.Context(), &repo, pr); err != nil {
				t.Fatal(err)
			}
			if err = provider.comment(t.Context(), &repo, pr, "Reviewed"); err != nil || requests != 4 {
				t.Fatalf("lifecycle requests %d, err %v", requests, err)
			}
		})
	}
}

func TestProviderAPIErrorsScrubCredentials(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("secret-sentinel"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"secret-sentinel ` + encoded + ` refused"}`))
	}))
	defer server.Close()
	w := newWorld(t)
	w.repository("provider", map[string]any{
		"kind": kindGitea, "url": server.URL + "/acme/app.git", "credential": "read-write", "token": "secret-sentinel",
	})
	repo, err := w.s.loadRepository(t.Context(), "provider")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = (apiPullRequestProvider{s: w.s, kind: kindGitea}).open(t.Context(), &devPod{SourceBranch: "main", WorkBranch: "agent/change"}, &repo, "Title", "Body")
	if err == nil || strings.Contains(err.Error(), "secret-sentinel") || strings.Contains(err.Error(), encoded) {
		t.Fatalf("error did not scrub token: %v", err)
	}
}
