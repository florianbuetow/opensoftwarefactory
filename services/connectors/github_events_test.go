package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

type recordedGitHubMsg struct {
	subject string
	msgID   string
	data    []byte
	seq     uint64
}

type githubPublishJS struct {
	*fakeJetStream
	seenIDs   map[string]bool
	published []recordedGitHubMsg
	seq       uint64
	mu        sync.Mutex
}

func newGitHubPublishJS() *githubPublishJS {
	return &githubPublishJS{
		fakeJetStream: newFakeJetStream(),
		seenIDs:       map[string]bool{},
	}
}

func (g *githubPublishJS) CreateOrUpdateStream(_ context.Context, cfg jetstream.StreamConfig) (jetstream.Stream, error) {
	g.fakeJetStream.mu.Lock()
	defer g.fakeJetStream.mu.Unlock()
	st := &fakeStream{js: g.fakeJetStream, info: &jetstream.StreamInfo{Config: cfg}}
	g.fakeJetStream.streams[cfg.Name] = st
	return st, nil
}

func (g *githubPublishJS) Publish(_ context.Context, subject string, data []byte, _ ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var ev githubEvent
	_ = json.Unmarshal(data, &ev)
	msgID := ev.ID
	if msgID != "" && g.seenIDs[msgID] {
		return &jetstream.PubAck{Stream: "GITHUB_EVENTS", Sequence: g.seq, Duplicate: true}, nil
	}
	if msgID != "" {
		g.seenIDs[msgID] = true
	}
	g.seq++
	g.published = append(g.published, recordedGitHubMsg{
		subject: subject,
		msgID:   msgID,
		data:    append([]byte(nil), data...),
		seq:     g.seq,
	})
	return &jetstream.PubAck{Stream: "GITHUB_EVENTS", Sequence: g.seq}, nil
}

func (g *githubPublishJS) events() []githubEvent {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]githubEvent, 0, len(g.published))
	for _, m := range g.published {
		var ev githubEvent
		if json.Unmarshal(m.data, &ev) == nil {
			out = append(out, ev)
		}
	}
	return out
}

func TestMentionHandleDetectionIgnoresCodeFencesAndSubstrings(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"Hey @factory please fix this bug", true},
		{"@Factory can you review?", true},
		{"```md\n@factory inside code block\n```", false},
		{"Email me at team@factory.example or ping @factorybot", false},
		{"\nPlease run tests.\n@factory\nThanks!", true},
	}
	for _, tc := range cases {
		if got := containsMentionHandle(tc.text, "@factory"); got != tc.want {
			t.Fatalf("text=%q got=%v want=%v", tc.text, got, tc.want)
		}
	}
}

func TestGitHubPollerColdStartETagRateLimitAndDeterministicDedupe(t *testing.T) {
	w := newWorld(t)
	pemStr, pub := generateTestRSAPEM(t)
	hub := newFakeGitHubAppServer(t, pub)
	hub.now = w.s.now
	app, err := newGitHubApp("12345", "factory-bot", pemStr, hub.srv.URL, hub.srv.Client(), w.s.now, testGitHubAppConfig)
	if err != nil {
		t.Fatal(err)
	}
	js := newGitHubPublishJS()
	w.s.githubApp = app
	w.s.githubAPI = hub.srv.URL
	w.s.githubGitBase = hub.srv.URL
	w.s.js = js
	if err := ensureGitHubEventStream(context.Background(), js, "GITHUB_EVENTS", 24*time.Hour, time.Second, nil); err != nil {
		t.Fatal(err)
	}

	st, _ := w.call("POST", "/api/git/github/app/select", map[string]any{
		"name": "claims", "installation_id": 42, "full_name": "acme/claims",
	})
	if st != 200 {
		t.Fatalf("select=%d", st)
	}

	var mu sync.Mutex
	issues := []ghIssue{{
		Number: 1, Title: "Ancient issue", Body: "@factory ignore me",
		User: ghUser{Login: "alice", Type: "User"}, CreatedAt: w.s.now().Add(-48 * time.Hour), UpdatedAt: w.s.now().Add(-48 * time.Hour),
	}}
	comments := []ghComment{}
	pulls := []ghPullRequest{}
	repoEvents := []ghRepoEvent{}
	etag := `"etag-v1"`
	rateLimit := false
	pollHits := 0

	pollSrv := httptest.NewServer(http.HandlerFunc(func(wr http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
			hub.srv.Config.Handler.ServeHTTP(wr, r)
		case r.URL.Path == "/repos/acme/claims/issues":
			pollHits++
			if rateLimit {
				wr.Header().Set("Retry-After", "120")
				wr.Header().Set("X-RateLimit-Remaining", "0")
				wr.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if r.Header.Get("If-None-Match") == etag {
				wr.WriteHeader(http.StatusNotModified)
				return
			}
			wr.Header().Set("ETag", etag)
			_ = json.NewEncoder(wr).Encode(issues)
		case r.URL.Path == "/repos/acme/claims/issues/comments":
			if r.Header.Get("If-None-Match") == etag {
				wr.WriteHeader(http.StatusNotModified)
				return
			}
			wr.Header().Set("ETag", etag)
			_ = json.NewEncoder(wr).Encode(comments)
		case r.URL.Path == "/repos/acme/claims/pulls":
			_ = json.NewEncoder(wr).Encode(pulls)
		case r.URL.Path == "/repos/acme/claims/events":
			_ = json.NewEncoder(wr).Encode(repoEvents)
		default:
			hub.srv.Config.Handler.ServeHTTP(wr, r)
		}
	}))
	defer pollSrv.Close()
	w.s.githubAPI = pollSrv.URL
	app.apiBase = pollSrv.URL

	// 1. Cold start initializes cursor = now without flooding triggers with old issues.
	w.s.pollAllGitHubRepos(context.Background())
	if len(js.events()) != 0 {
		t.Fatalf("cold start emitted %d events, want 0", len(js.events()))
	}
	syncCode, syncState := w.call("GET", "/api/git/repositories/claims/sync", nil)
	if syncCode != 200 || syncState["cursor"] == "" {
		t.Fatalf("sync get=%d %v", syncCode, syncState)
	}

	// 2. New activity arrives: new issue + new comment (plus bot self-comment which must be ignored).
	w.advance(2 * time.Minute)
	now := w.s.now().UTC()
	mu.Lock()
	issues = append(issues, ghIssue{
		Number: 12, Title: "Fix retry bug", Body: "Fails on timeout\n@factory please fix",
		HTMLURL: "https://github.com/acme/claims/issues/12",
		User:    ghUser{Login: "bob", Type: "User"}, Labels: []ghLabel{{Name: "bug"}},
		CreatedAt: now.Add(-10 * time.Second), UpdatedAt: now.Add(-10 * time.Second),
	})
	comments = append(comments,
		ghComment{
			ID: 5001, Body: "@factory also add tests", HTMLURL: "https://github.com/acme/claims/issues/12#issuecomment-5001",
			IssueURL: "https://api.github.com/repos/acme/claims/issues/12", User: ghUser{Login: "bob", Type: "User"},
			CreatedAt: now.Add(-5 * time.Second), UpdatedAt: now.Add(-5 * time.Second),
		},
		ghComment{
			ID: 5002, Body: "@factory recursive self-comment", HTMLURL: "https://github.com/acme/claims/issues/12#issuecomment-5002",
			IssueURL: "https://api.github.com/repos/acme/claims/issues/12", User: ghUser{Login: "factory-bot[bot]", Type: "Bot"},
			CreatedAt: now.Add(-4 * time.Second), UpdatedAt: now.Add(-4 * time.Second),
		},
	)
	var prItem ghPullRequest
	prItem.Number = 30
	prItem.Title = "Polled PR"
	prItem.Body = "@factory review polled PR"
	prItem.User = ghUser{Login: "bob", Type: "User"}
	prItem.CreatedAt = now.Add(-6 * time.Second)
	prItem.UpdatedAt = now.Add(-6 * time.Second)
	prItem.Head.Ref = "feat/polled"
	prItem.Head.SHA = "dead1111"
	prItem.Base.Ref = defaultBranch
	pulls = append(pulls, prItem)
	var pushEv ghRepoEvent
	pushEv.ID = "ev-push-1"
	pushEv.Type = "PushEvent"
	pushEv.Actor = ghUser{Login: "bob", Type: "User"}
	pushEv.CreatedAt = now.Add(-3 * time.Second)
	pushEv.Payload = json.RawMessage(`{"ref":"refs/heads/main","head":"cafe2222"}`)
	repoEvents = append(repoEvents, pushEv)
	mu.Unlock()

	w.s.pollAllGitHubRepos(context.Background())
	evs := js.events()
	types := map[string]int{}
	for _, ev := range evs {
		types[ev.Type]++
		if strings.EqualFold(ev.Actor, "factory-bot[bot]") {
			t.Fatalf("bot self-loop comment was published: %+v", ev)
		}
	}
	if types["issue.opened"] != 1 || types["comment.created"] != 1 || types["mention.factory"] != 3 || types["pr.opened"] != 1 || types["push"] != 1 {
		t.Fatalf("unexpected polled events %v: %+v", types, evs)
	}

	// 3. Re-polling returns 304 Not Modified and publishes nothing more.
	beforeCount := len(js.events())
	w.s.pollAllGitHubRepos(context.Background())
	if len(js.events()) != beforeCount {
		t.Fatalf("304 re-poll emitted duplicates")
	}

	// 4. Rate limit backs off cleanly until reset window passes.
	w.advance(2 * time.Minute)
	mu.Lock()
	etag = `"etag-v2"`
	rateLimit = true
	hitsBeforeRateLimit := pollHits
	mu.Unlock()
	w.s.pollAllGitHubRepos(context.Background())
	_, syncState = w.call("GET", "/api/git/repositories/claims/sync", nil)
	if syncState["rate_limit_reset_at"] == nil {
		t.Fatalf("expected rate_limit_reset_at recorded, got %v", syncState)
	}
	w.s.pollAllGitHubRepos(context.Background())
	mu.Lock()
	if pollHits != hitsBeforeRateLimit+1 {
		t.Fatalf("poller did not respect backoff: pollHits=%d want=%d", pollHits, hitsBeforeRateLimit+1)
	}
	rateLimit = false
	mu.Unlock()
	w.advance(3 * time.Minute)
	w.s.pollAllGitHubRepos(context.Background())
	_, syncState = w.call("GET", "/api/git/repositories/claims/sync", nil)
	if syncState["last_error"] != nil && syncState["last_error"] != "" {
		t.Fatalf("expected poll error cleared after backoff, got %v", syncState)
	}

	// A manual refresh overlaps the persisted cursor without a duplicate.
	if len(js.events()) != beforeCount {
		t.Fatalf("overlapping poll produced %d events, wanted %d", len(js.events()), beforeCount)
	}
	syncNowCode, _ := w.call("POST", "/api/git/repositories/claims/sync", map[string]any{"lookback_seconds": 600})
	if syncNowCode != 200 {
		t.Fatalf("manual sync status=%d", syncNowCode)
	}
}

func TestGitHubSubjectAndIssueURLHelpers(t *testing.T) {
	// Ensure nats subject sanitization replaces dots cleanly.
	if got := githubEventSubject("acme.claims", "issue.opened"); got != "factory.github.acme_claims.issue.opened" {
		t.Fatalf("subject=%q", got)
	}
	if got := issueNumberFromURL("https://api.github.com/repos/acme/claims/issues/not-a-number"); got != 0 {
		t.Fatalf("issueNumberFromURL(invalid)=%d", got)
	}
	_ = nats.DefaultURL
}

func TestGitHubPolledEventVariantsAndBranchMatching(t *testing.T) {
	w := newWorld(t)
	pemStr, _ := generateTestRSAPEM(t)
	if _, err := parseRSAPrivateKey([]byte(pemStr + "\nextra trailing bytes")); err == nil {
		t.Fatal("trailing bytes accepted")
	}
	repo := &repository{Name: "claims", DefaultBranch: defaultBranch}
	check := func(kind, want string, body any) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		events, err := w.s.normalizeRepoEvent(repo, "acme/claims", &ghRepoEvent{ID: "event-1", Type: kind, Actor: ghUser{Login: "alice"}, CreatedAt: w.s.now(), Payload: raw}, "@factory")
		if err != nil || len(events) == 0 || events[0].Type != want || events[0].DeliveryMethod != "poll" || events[0].DeliveryID != "event-1" {
			t.Fatalf("%s: %+v %v", kind, events, err)
		}
	}
	check("IssuesEvent", "issue.opened", map[string]any{
		"action":     "opened",
		"repository": map[string]any{"id": 9001, "full_name": "acme/claims"},
		"issue":      map[string]any{"number": 7, "title": "Bug", "body": "@factory look", "user": map[string]any{"login": "alice", "type": "User"}},
	})
	check("IssuesEvent", "issue.labeled", map[string]any{
		"action":     "labeled",
		"repository": map[string]any{"id": 9001, "full_name": "acme/claims"},
		"label":      map[string]any{"name": "bug"},
		"issue":      map[string]any{"number": 7, "title": "Bug", "user": map[string]any{"login": "alice", "type": "User"}},
	})
	check("PullRequestEvent", "pr.synchronized", map[string]any{
		"action": "synchronize", "repository": map[string]any{"id": 9001, "full_name": "acme/claims"},
		"pull_request": map[string]any{"number": 9, "title": "PR", "head": map[string]any{"ref": "f1", "sha": "sha1"}, "base": map[string]any{"ref": defaultBranch}},
	})
	check("PullRequestEvent", "pr.merged", map[string]any{
		"action": "closed", "repository": map[string]any{"id": 9001, "full_name": "acme/claims"},
		"pull_request": map[string]any{"number": 9, "merged": true, "title": "PR", "head": map[string]any{"ref": "f1", "sha": "sha1"}, "base": map[string]any{"ref": defaultBranch}},
	})
	check("PullRequestReviewCommentEvent", "comment.created", map[string]any{
		"action": "created", "repository": map[string]any{"id": 9001, "full_name": "acme/claims"},
		"pull_request": map[string]any{"number": 9, "title": "PR", "head": map[string]any{"ref": "f1", "sha": "sha1"}, "base": map[string]any{"ref": defaultBranch}},
		"comment":      map[string]any{"id": 88, "body": "@factory fix nit", "user": map[string]any{"login": "carol", "type": "User"}},
	})
	check("PushEvent", "push", map[string]any{
		"ref": "refs/heads/" + defaultBranch, "head": "deadbeef1234",
		"repository":  map[string]any{"id": 9001, "full_name": "acme/claims"},
		"sender":      map[string]any{"login": "alice", "type": "User"},
		"head_commit": map[string]any{"id": "deadbeef1234", "message": "ship"},
	})
	check("CheckRunEvent", "check_run.completed", map[string]any{
		"action": "completed", "repository": map[string]any{"id": 9001, "full_name": "acme/claims"},
		"sender": map[string]any{"login": "ci", "type": "User"},
		"check_run": map[string]any{
			"id": 999, "name": "unit-tests", "head_sha": "sha1", "conclusion": "failure",
			"pull_requests": []map[string]any{{"number": 9, "head": map[string]any{"ref": "f1"}, "base": map[string]any{"ref": defaultBranch}}},
		},
	})
	// Canceled poller loop exits immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w.s.runGitHubPoller(ctx)
}
