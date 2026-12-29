package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const providerTestTime = "2026-12-15T10:00:00Z"

func TestProviderPollPaginationRotatesCredentialsAndKeepsRemoteIdentity(t *testing.T) {
	cases := []struct {
		response func(page int) string
		header   func(page int, base string) http.Header
		kind     string
	}{
		{kind: kindGitLab, response: func(page int) string {
			return fmt.Sprintf(`[{"id":%d,"project_id":42,"action_name":"pushed to","created_at":"2026-12-15T10:0%d:00Z"}]`, page, page)
		}, header: func(page int, _ string) http.Header {
			if page == 1 {
				return http.Header{"X-Next-Page": []string{"2"}}
			}
			return http.Header{}
		}},
		{kind: kindForgejo, response: func(page int) string {
			return fmt.Sprintf(`[{"id":%d,"op_type":"push","created":"2026-12-15T10:0%d:00Z","repo":{"id":42,"full_name":"acme/app"}}]`, page, page)
		}, header: func(page int, base string) http.Header {
			if page == 1 {
				return http.Header{"Link": []string{"<" + base + "/api/v1/repos/acme/app/activities/feeds?page=2>; rel=\"next\""}}
			}
			return http.Header{}
		}},
		{kind: kindAzure, response: func(page int) string {
			return fmt.Sprintf(`{"value":[{"pullRequestId":%d,"creationDate":"2026-12-15T10:0%d:00Z"}]}`, page, page)
		}, header: func(page int, _ string) http.Header {
			if page == 1 {
				return http.Header{"X-MS-ContinuationToken": []string{"next"}}
			}
			return http.Header{}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			page := 0
			var world *world
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				page++
				auth := r.Header.Get("Authorization") + r.Header.Get("PRIVATE-TOKEN")
				want := "poll-token"
				if page == 2 {
					want = "rotated-token"
				}
				if tc.kind == kindAzure {
					want = base64.StdEncoding.EncodeToString([]byte(":" + want))
				}
				if !strings.Contains(auth, want) {
					t.Errorf("page %d authorization = %q", page, auth)
				}
				for key, values := range tc.header(page, server.URL) {
					w.Header()[key] = values
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.response(page)))
				if page == 1 {
					_ = world.s.kube.ApplySecret(t.Context(), credentialSecret("poll"), map[string]string{"app": "test"}, map[string]string{"token": "rotated-token"})
				}
			}))
			defer server.Close()
			world = newWorld(t)
			instance, cloneURL, namespace := server.URL, server.URL+"/acme/app.git", "acme"
			if tc.kind == kindAzure {
				instance, cloneURL = server.URL+"/org", server.URL+"/org/acme/_git/app"
			}
			world.repository("poll", map[string]any{"kind": tc.kind, "url": cloneURL, "instance": instance, "namespace": namespace, "remote_id": "42", "credential": "read", "token": "poll-token"})
			repo, err := world.s.loadRepository(t.Context(), "poll")
			if err != nil {
				t.Fatal(err)
			}
			events, _, err := world.s.collectProviderEvents(t.Context(), &repo, time.Time{})
			if err != nil || len(events) != 2 || page != 2 {
				t.Fatalf("pages=%d events=%d err=%v", page, len(events), err)
			}
		})
	}
}

func TestProviderPollRejectsPaginationCyclesAndChangedRemote(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", `<`+server.URL+`/api/v4/projects/42/events?sort=asc&per_page=100&after=0001-01-01>; rel="next"`)
		_, _ = w.Write([]byte(`[{"id":1,"project_id":99,"action_name":"pushed to","created_at":"2026-12-15T10:00:00Z"}]`))
	}))
	defer server.Close()
	w := newWorld(t)
	w.repository("gitlab-cycle", map[string]any{"kind": kindGitLab, "url": server.URL + "/acme/app.git", "instance": server.URL, "namespace": "acme", "remote_id": "42", "credential": "read", "token": "token"})
	repo, err := w.s.loadRepository(t.Context(), "gitlab-cycle")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = w.s.collectProviderEvents(t.Context(), &repo, time.Time{}); err == nil || !strings.Contains(err.Error(), "different repository identity") {
		t.Fatalf("changed remote error = %v", err)
	}

	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `<`+server.URL+r.URL.RequestURI()+`>; rel="next"`)
		_, _ = w.Write([]byte(`[]`))
	})
	if _, _, err = w.s.collectProviderEvents(t.Context(), &repo, time.Time{}); err == nil || !strings.Contains(err.Error(), "repeated pagination") {
		t.Fatalf("cycle error = %v", err)
	}
}

func TestBitbucketUsesSeparateFixedAPIAndCloneHosts(t *testing.T) {
	repo := repository{Kind: kindBitbucket, Instance: "https://bitbucket.org", Namespace: "acme", RemoteID: "{42}", URL: "https://bitbucket.org/acme/app.git"}
	if got := providerAPIBase(kindBitbucket, repo.Instance); got != "https://api.bitbucket.org" {
		t.Fatalf("API base = %q", got)
	}
	provider := apiPullRequestProvider{kind: kindBitbucket}
	valid := "https://api.bitbucket.org/2.0/repositories/acme/app/pullrequests?page=2"
	if _, err := provider.safeEndpoint(&repo, valid); err != nil {
		t.Fatalf("valid API endpoint: %v", err)
	}
	if _, err := provider.safeEndpoint(&repo, "https://bitbucket.org/2.0/repositories/acme/app/pullrequests"); err == nil {
		t.Fatal("clone host accepted as API host")
	}
}

func TestProviderPollFailsClosedOnMalformedTimestamp(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"id":1,"project_id":42,"action_name":"pushed to","created_at":"not-a-time"}]`))
	}))
	defer server.Close()
	w := newWorld(t)
	w.repository("bad-time", map[string]any{"kind": kindGitLab, "url": server.URL + "/acme/app.git", "instance": server.URL, "namespace": "acme", "remote_id": "42", "credential": "read", "token": "token"})
	repo, err := w.s.loadRepository(t.Context(), "bad-time")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = w.s.collectProviderEvents(t.Context(), &repo, time.Time{}); err == nil || !strings.Contains(err.Error(), "invalid timestamp") {
		t.Fatalf("malformed timestamp error = %v", err)
	}
}

func TestProviderPollAdaptersNormalizeStableScopedEvents(t *testing.T) {
	now := providerTestTime
	cases := []struct {
		kind      string
		row       map[string]any
		eventType string
	}{
		{kindGitLab, map[string]any{"id": float64(1), "action_name": "pushed to", "created_at": now, "author": map[string]any{"username": "alice"}}, "push"},
		{kindForgejo, map[string]any{"id": float64(2), "op_type": "create_pull_request", "created": now, "act_user": map[string]any{"user_name": "bob"}}, "change_request.opened"},
		{kindGitea, map[string]any{"id": float64(3), "op_type": "comment_pull", "created": now, "act_user": map[string]any{"user_name": "carol"}}, "comment.created"},
		{kindBitbucket, map[string]any{"id": float64(4), "created_on": now, "updated_on": now, "author": map[string]any{"display_name": "dave"}}, "change_request.opened"},
		{kindAzure, map[string]any{"pullRequestId": float64(5), "creationDate": now, "createdBy": map[string]any{"displayName": "erin"}}, "change_request.updated"},
	}
	for _, tc := range cases {
		repo := repository{Name: "same-name", Kind: tc.kind, Instance: "https://provider.example", Namespace: "acme", RemoteID: "remote-42"}
		first, ok := normalizePolledProviderEvent(&repo, tc.row)
		second, ok2 := normalizePolledProviderEvent(&repo, tc.row)
		if !ok || !ok2 || first.EventType != tc.eventType || first.EventID == "" || first.EventID != second.EventID || first.Target.Project != repo.RemoteID {
			t.Fatalf("%s normalized event = %#v (%v, %v)", tc.kind, first, ok, ok2)
		}
	}
}

func TestBitbucketPollFollowsPaginationAndReportsHistoryGap(t *testing.T) {
	requests := 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if !strings.Contains(r.Header.Get("Authorization"), "poll-token") {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		if requests == 1 {
			_, _ = w.Write([]byte(`{"values":[{"id":1,"created_on":"2026-12-15T10:00:00Z","updated_on":"2026-12-15T10:00:00Z"}],"next":"` + server.URL + `/2.0/repositories/acme/app/pullrequests?page=2"}`))
			return
		}
		_, _ = w.Write([]byte(`{"values":[{"id":2,"created_on":"2026-12-15T10:01:00Z","updated_on":"2026-12-15T10:02:00Z"}]}`))
	}))
	defer server.Close()
	w := newWorld(t)
	w.repository("bitbucket", map[string]any{"kind": kindBitbucket, "url": server.URL + "/acme/app.git", "instance": server.URL, "namespace": "acme", "remote_id": "remote-42", "credential": "read", "token": "poll-token"})
	repo, err := w.s.loadRepository(t.Context(), "bitbucket")
	if err != nil {
		t.Fatal(err)
	}
	events, gap, err := w.s.collectProviderEvents(t.Context(), &repo, time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC))
	if err != nil || len(events) != 2 || requests != 2 || !strings.Contains(gap, "no complete event history") {
		t.Fatalf("events=%d requests=%d gap=%q err=%v", len(events), requests, gap, err)
	}
}

func TestProviderPollEndpointsAreReadOnlyAndExposeRecoveryLimits(t *testing.T) {
	for _, kind := range []string{kindGitLab, kindForgejo, kindGitea, kindBitbucket, kindAzure} {
		repo := repository{Kind: kind, URL: "https://provider.example/acme/app.git", Instance: "https://provider.example", Namespace: "acme", RemoteID: "remote-42"}
		if kind == kindAzure {
			repo.URL, repo.Instance = "https://dev.azure.com/org/acme/_git/app", "https://dev.azure.com/org"
		}
		endpoint, gap, err := providerPollEndpoint(&repo, time.Time{})
		if err != nil || !strings.HasPrefix(endpoint, repo.Instance) || gap == "" || strings.Contains(endpoint, "hook") {
			t.Fatalf("%s endpoint=%q gap=%q err=%v", kind, endpoint, gap, err)
		}
	}
}

func TestPolledProviderEventPublishesToIntegrationSubject(t *testing.T) {
	w := newWorld(t)
	js := newGitHubPublishJS()
	w.s.js = js
	repo := repository{Name: "gitlab-one", Kind: kindGitLab, Instance: "https://gitlab.example", RemoteID: "42"}
	event, ok := normalizePolledProviderEvent(&repo, map[string]any{
		"id": float64(7), "action_name": "pushed to", "created_at": providerTestTime,
		"project_id": float64(42), "push_data": map[string]any{"ref": "main", "commit_to": "0123456789abcdef"},
	})
	if !ok {
		t.Fatal("fixture did not normalize")
	}
	if _, err := w.s.publishPolledProviderEvent(t.Context(), &event); err != nil {
		t.Fatal(err)
	}
	if len(js.published) != 1 || js.published[0].subject != "integrations.gitlab.gitlab-one.push" {
		t.Fatalf("published = %#v", js.published)
	}
	var stored polledProviderEvent
	if err := json.Unmarshal(js.published[0].data, &stored); err != nil || stored.EventID != event.EventID || stored.Target.Project != repo.RemoteID || stored.Repository != repo.Name || stored.RemoteID != repo.RemoteID || stored.SourceBranch != "main" || stored.HeadSHA != "0123456789abcdef" || stored.Revision != stored.HeadSHA {
		t.Fatalf("stored event = %#v, err %v", stored, err)
	}
}

func TestProviderSyncPersistsCursorAndDoesNotRepublishOnRestart(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":9,"action_name":"pushed to","created_at":"2026-12-15T10:00:00Z","author":{"username":"alice"}}]`))
	}))
	defer server.Close()
	w := newWorld(t)
	w.s.js = newGitHubPublishJS()
	w.repository("gitlab-sync", map[string]any{
		"kind": kindGitLab, "url": server.URL + "/acme/app.git", "instance": server.URL,
		"namespace": "acme", "remote_id": "42", "credential": "read", "token": "poll-token",
	})
	status, first := w.call(http.MethodPost, "/api/git/repositories/gitlab-sync/sync", map[string]any{"lookback_seconds": 31536000})
	if status != http.StatusOK || first["events_published"] != float64(1) || !strings.Contains(fmt.Sprint(first["unrecoverable_interval"]), "retention-bounded") {
		t.Fatalf("first sync: status %d, %v", status, first)
	}
	var persisted providerSyncState
	if err := w.s.blobs.getJSON(t.Context(), providerSyncObject("gitlab-sync"), &persisted); err != nil || persisted.Cursor.IsZero() {
		t.Fatalf("persisted state = %#v, err %v", persisted, err)
	}
	status, second := w.call(http.MethodPost, "/api/git/repositories/gitlab-sync/sync", map[string]any{})
	if status != http.StatusOK || second["events_published"] != float64(1) || requests != 2 {
		t.Fatalf("restart sync: status %d, requests %d, %v", status, requests, second)
	}
	status, read := w.call(http.MethodGet, "/api/git/repositories/gitlab-sync/sync", nil)
	if status != http.StatusOK || read["cursor"] != providerTestTime {
		t.Fatalf("read sync: status %d, %v", status, read)
	}
}

func TestProviderCursorAcceptsLateEventAtSameTimestampOnce(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		body := `[{"id":1,"project_id":42,"action_name":"pushed to","created_at":"2026-12-15T10:00:00Z"}]`
		if requests > 1 {
			body = `[{"id":1,"project_id":42,"action_name":"pushed to","created_at":"2026-12-15T10:00:00Z"},{"id":2,"project_id":42,"action_name":"pushed to","created_at":"2026-12-15T10:00:00Z"}]`
		}
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	w := newWorld(t)
	w.s.js = newGitHubPublishJS()
	w.repository("same-time", map[string]any{"kind": kindGitLab, "url": server.URL + "/acme/app.git", "instance": server.URL, "namespace": "acme", "remote_id": "42", "credential": "read", "token": "token"})
	repo, err := w.s.loadRepository(t.Context(), "same-time")
	if err != nil {
		t.Fatal(err)
	}
	first, err := w.s.pollProviderRepo(t.Context(), &repo, time.Hour)
	if err != nil || first.EventsPublished != 1 {
		t.Fatalf("first = %#v, %v", first, err)
	}
	second, err := w.s.pollProviderRepo(t.Context(), &repo, 0)
	if err != nil || second.EventsPublished != 2 || len(second.CursorEventIDs) != 2 {
		t.Fatalf("second = %#v, %v", second, err)
	}
	third, err := w.s.pollProviderRepo(t.Context(), &repo, 0)
	if err != nil || third.EventsPublished != 2 {
		t.Fatalf("third = %#v, %v", third, err)
	}
}

func TestProviderSyncHandlersAndEndpointBoundaryFailures(t *testing.T) {
	w := newWorld(t)
	w.repository("plain-sync", map[string]any{})
	if status, _ := w.call(http.MethodGet, "/api/git/repositories/plain-sync/sync", nil); status != http.StatusConflict {
		t.Fatalf("plain GET sync status %d", status)
	}
	if status, _ := w.call(http.MethodPost, "/api/git/repositories/plain-sync/sync", map[string]any{}); status != http.StatusConflict {
		t.Fatalf("plain POST sync status %d", status)
	}
	w.repository("gitlab-empty", map[string]any{
		"kind": kindGitLab, "url": "https://gitlab.example/acme/app.git", "instance": "https://gitlab.example",
		"namespace": "acme", "remote_id": "42",
	})
	status, empty := w.call(http.MethodGet, "/api/git/repositories/gitlab-empty/sync", nil)
	if status != http.StatusOK || empty["repository"] != "gitlab-empty" || empty["provider"] != kindGitLab {
		t.Fatalf("empty state: %d %v", status, empty)
	}

	repo, err := w.s.loadRepository(t.Context(), "gitlab-empty")
	if err != nil {
		t.Fatal(err)
	}
	provider := apiPullRequestProvider{s: w.s, kind: kindGitLab}
	for _, endpoint := range []string{
		"https://other.example/api/v4/projects/42/events",
		"https://gitlab.example/api/v4/projects/../other/events",
		"https://gitlab.example/api/v4/users/42/events",
	} {
		if _, err = provider.safeEndpoint(&repo, endpoint); err == nil {
			t.Fatalf("unsafe endpoint accepted: %s", endpoint)
		}
	}
	if _, err = provider.safeEndpoint(&repo, "https://gitlab.example/api/v4/projects/42/events?page=2"); err != nil {
		t.Fatalf("safe endpoint rejected: %v", err)
	}
}

func TestProviderEventPayloadCannotChangeUnderTheSameIdentity(t *testing.T) {
	w := newWorld(t)
	repo := repository{Name: "test-api", Kind: kindGitLab, Instance: "https://git.example", RemoteID: "42"}
	row := map[string]any{"id": float64(7), "action_name": "pushed to", "created_at": providerTestTime, "push_data": map[string]any{"ref": "main", "commit_to": strings.Repeat("a", 40)}}
	event, ok := normalizePolledProviderEvent(&repo, row)
	if !ok {
		t.Fatal("valid event refused")
	}
	if err := w.s.claimProviderEvent(t.Context(), &event); err != nil {
		t.Fatal(err)
	}
	resumed := w.start(w.s.registry)
	if err := resumed.claimProviderEvent(t.Context(), &event); err != nil {
		t.Fatalf("unchanged replay: %v", err)
	}
	event.HeadSHA = strings.Repeat("b", 40)
	if err := resumed.claimProviderEvent(t.Context(), &event); err == nil || !strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("changed body: %v", err)
	}
	repo.Instance = "https://other.example"
	other, ok := normalizePolledProviderEvent(&repo, row)
	if !ok || other.EventID == event.EventID {
		t.Fatal("cross-instance collision")
	}
	if err := resumed.claimProviderEvent(t.Context(), &other); err != nil {
		t.Fatal(err)
	}
}

func TestAzureRevisionAfterNewerPullSurvivesRestart(t *testing.T) {
	var page atomic.Pointer[[]byte]
	setPage := func(body []byte) { page.Store(&body) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(*page.Load()) }))
	defer server.Close()
	world := newWorld(t)
	world.repository("azure-sync", map[string]any{"kind": kindAzure, "url": server.URL + "/org/team/_git/app", "remote_id": "42", "credential": "read", "token": "token"})
	repo, err := world.s.loadRepository(t.Context(), "azure-sync")
	if err != nil {
		t.Fatal(err)
	}
	poll := func(sha string, want int) {
		t.Helper()
		setPage(fmt.Appendf(nil, `{"value":[{"pullRequestId":2,"creationDate":"2026-12-15T10:00:00Z","repository":{"id":"42"}},{"pullRequestId":1,"creationDate":"2026-12-14T10:00:00Z","repository":{"id":"42"},"lastMergeSourceCommit":{"commitId":"%s"}}]}`, sha))
		world.s = world.start(world.s.registry)
		bus := newGitHubPublishJS()
		world.s.js = bus
		state, pollErr := world.s.pollProviderRepo(t.Context(), &repo, 0)
		if pollErr != nil || len(bus.published) != want || state.Cursor.Format(time.RFC3339) != providerTestTime {
			t.Fatalf("published=%d want=%d state=%+v err=%v", len(bus.published), want, state, pollErr)
		}
		if want == 1 {
			var event polledProviderEvent
			if err := json.Unmarshal(bus.published[0].data, &event); err != nil || event.PRNumber != 1 || event.HeadSHA != sha {
				t.Fatalf("revision=%+v error=%v", event, err)
			}
		}
	}
	poll("first", 2)
	poll("second", 1)
	poll("second", 0)
	setPage([]byte(`{"value":[{"pullRequestId":1,"creationDate":"2026-12-14T10:00:00Z","repository":{"id":"99"}}]}`))
	if _, err := world.s.pollProviderRepo(t.Context(), &repo, 0); err == nil || !strings.Contains(err.Error(), "different repository") {
		t.Fatalf("wrong remote: %v", err)
	}
}
