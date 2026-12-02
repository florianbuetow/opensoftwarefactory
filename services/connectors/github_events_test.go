package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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

func signWebhookBody(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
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
	app, err := newGitHubApp("12345", "factory-bot", pemStr, "whsec-test", hub.srv.URL, hub.srv.Client(), w.s.now, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	js := newGitHubPublishJS()
	w.s.githubApp = app
	w.s.githubAPI = hub.srv.URL
	w.s.githubGitBase = hub.srv.URL
	w.s.js = js
	if err := ensureGitHubEventStream(context.Background(), js, "GITHUB_EVENTS", nil); err != nil {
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
	pushEv.Payload.Ref = "refs/heads/" + defaultBranch
	pushEv.Payload.Head = "cafe2222"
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

	// 5. Same comment arriving via webhook gets exact same deterministic MsgID and deduplicates.
	whPayload, _ := json.Marshal(map[string]any{
		"action":     "created",
		"repository": map[string]any{"id": 9001, "full_name": "acme/claims"},
		"issue":      map[string]any{"number": 12, "title": "Fix retry bug"},
		"comment": map[string]any{
			"id": 5001, "body": "@factory also add tests",
			"html_url":   "https://github.com/acme/claims/issues/12#issuecomment-5001",
			"user":       map[string]any{"login": "bob", "type": "User"},
			"created_at": now.Add(-5 * time.Second).Format(time.RFC3339),
			"updated_at": now.Add(-5 * time.Second).Format(time.RFC3339),
		},
	})
	badReq := httptest.NewRequest(http.MethodPost, "/api/github/webhook", bytes.NewReader(whPayload))
	badReq.Header.Set("X-GitHub-Event", "issue_comment")
	badReq.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	badRec := httptest.NewRecorder()
	w.handler.ServeHTTP(badRec, badReq)
	if badRec.Code != 401 {
		t.Fatalf("invalid webhook signature status=%d", badRec.Code)
	}

	okReq := httptest.NewRequest(http.MethodPost, "/api/github/webhook", bytes.NewReader(whPayload))
	okReq.Header.Set("X-GitHub-Event", "issue_comment")
	okReq.Header.Set("X-GitHub-Delivery", "deliv-5001")
	okReq.Header.Set("X-Hub-Signature-256", signWebhookBody("whsec-test", whPayload))
	okRec := httptest.NewRecorder()
	w.handler.ServeHTTP(okRec, okReq)
	if okRec.Code != 202 {
		t.Fatalf("valid webhook status=%d body=%s", okRec.Code, okRec.Body.String())
	}
	if len(js.events()) != beforeCount {
		t.Fatalf("webhook duplicate created extra message: got %d want %d", len(js.events()), beforeCount)
	}

	// 6. Webhook PR synchronize and manual sync endpoint.
	prPayload, _ := json.Marshal(map[string]any{
		"action":     "opened",
		"repository": map[string]any{"id": 9001, "full_name": "acme/claims"},
		"pull_request": map[string]any{
			"number": 22, "title": "Implement fix", "body": "@factory review",
			"html_url": "https://github.com/acme/claims/pull/22",
			"user":     map[string]any{"login": "carol", "type": "User"},
			"head":     map[string]any{"ref": "feat/fix", "sha": "abc123def"},
			"base":     map[string]any{"ref": defaultBranch},
			"labels":   []map[string]string{{"name": "bug"}},
		},
	})
	prReq := httptest.NewRequest(http.MethodPost, "/api/github/webhook", bytes.NewReader(prPayload))
	prReq.Header.Set("X-GitHub-Event", "pull_request")
	prReq.Header.Set("X-Hub-Signature-256", signWebhookBody("whsec-test", prPayload))
	prRec := httptest.NewRecorder()
	w.handler.ServeHTTP(prRec, prReq)
	if prRec.Code != 202 {
		t.Fatalf("pr webhook status=%d body=%s", prRec.Code, prRec.Body.String())
	}
	foundPR := false
	for _, ev := range js.events() {
		if ev.Type == "pr.opened" && ev.PRNumber == 22 && ev.HeadBranch == "feat/fix" && ev.BaseBranch == defaultBranch {
			foundPR = true
		}
	}
	if !foundPR {
		t.Fatalf("pr.opened event missing fields: %+v", js.events())
	}

	syncNowCode, _ := w.call("POST", "/api/git/repositories/claims/sync", map[string]any{"lookback_seconds": 600})
	if syncNowCode != 200 {
		t.Fatalf("manual sync status=%d", syncNowCode)
	}
}

func TestGitHubIntakeBindingRoutingAndFiltering(t *testing.T) {
	js := newFakeJetStream()
	js.streams["GITHUB_EVENTS"] = &fakeStream{js: js, info: &jetstream.StreamInfo{State: jetstream.StreamState{LastSeq: 9}}}

	blobs := newConditionalBlobs(t)
	var submissions []map[string]any
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		submissions = append(submissions, payload)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"trace_id":"t-1","reused":false}`))
	}))
	defer orch.Close()

	s, _ := newIntakeService(t, blobs, js, orch.URL)
	s.githubEventStream = "GITHUB_EVENTS"

	// Create enabled source: "github" binding.
	body, _ := json.Marshal(IntakeBinding{
		Name:            "Claims mentions",
		Source:          "github",
		Workflow:        "dev/issue-to-pr",
		WorkflowVersion: 1,
		Enabled:         true,
		GitHub: &GitHubIntakeFilter{
			Repositories: []string{"claims"},
			EventTypes:   []string{"mention.factory"},
			Labels:       []string{"Bug"},
		},
	})
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/intake/bindings", bytes.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create github binding status=%d body=%s", rec.Code, rec.Body.String())
	}
	var saved IntakeBinding
	_ = json.Unmarshal(rec.Body.Bytes(), &saved)
	consumerName := durableBindingName(saved.ID)
	consumer, ok := js.consumers[consumerName]
	if !ok || js.streams["GITHUB_EVENTS"].lastCreated.FilterSubjects[0] != "factory.github.>" {
		t.Fatalf("consumer not created on GITHUB_EVENTS: %+v", js.streams["GITHUB_EVENTS"].lastCreated)
	}

	nonMatching, _ := json.Marshal(githubEvent{
		ID: "ev-ignore", SchemaVersion: 1, Source: "github", Type: "mention.factory",
		Repository: "claims", Actor: "ci-bot[bot]", ActorType: "Bot", Labels: []string{"bug"},
	})
	matching, _ := json.Marshal(githubEvent{
		ID: "ev-match", SchemaVersion: 1, Source: "github", Type: "mention.factory",
		Repository: "claims", Actor: "alice", ActorType: "User", Labels: []string{"bug"},
		SourceBranch: defaultBranch, Number: 42,
	})
	msgIgnore := &fakeMsg{data: nonMatching, seq: 1}
	msgMatch := &fakeMsg{data: matching, seq: 2}
	consumer.batch = newFakeMessageBatch([]*fakeMsg{msgIgnore, msgMatch}, nil)

	s.consumeBindings(context.Background())
	if !msgIgnore.acked || !msgMatch.doubleAcked || len(submissions) != 1 || submissions[0]["event_id"] != "ev-match" {
		t.Fatalf("ignore.acked=%v match.doubleAcked=%v submissions=%+v", msgIgnore.acked, msgMatch.doubleAcked, submissions)
	}

	// Ensure nats subject sanitization replaces dots cleanly.
	if got := githubEventSubject("acme.claims", "issue.opened"); got != "factory.github.acme_claims.issue.opened" {
		t.Fatalf("subject=%q", got)
	}
	if got := issueNumberFromURL("https://api.github.com/repos/acme/claims/issues/not-a-number"); got != 0 {
		t.Fatalf("issueNumberFromURL(invalid)=%d", got)
	}
	_ = nats.DefaultURL
}

func TestGitHubWebhookEventVariantsAndBranchMatching(t *testing.T) {
	w := newWorld(t)
	pemStr, pub := generateTestRSAPEM(t)
	if _, err := parseRSAPrivateKey([]byte(pemStr + "\nextra trailing bytes")); err == nil {
		t.Fatal("parseRSAPrivateKey accepted trailing non-whitespace bytes")
	}
	hub := newFakeGitHubAppServer(t, pub)
	hub.now = w.s.now
	app, err := newGitHubApp("12345", "factory-bot", pemStr, "whsec-test", hub.srv.URL, hub.srv.Client(), w.s.now, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	js := newGitHubPublishJS()
	w.s.githubApp = app
	w.s.githubAPI = hub.srv.URL
	w.s.githubGitBase = hub.srv.URL
	w.s.js = js

	if st, _ := w.call("POST", "/api/git/github/app/select", map[string]any{
		"name": "claims", "installation_id": 42, "full_name": "acme/claims",
	}); st != 200 {
		t.Fatalf("select=%d", st)
	}

	sendWH := func(evType string, body any) int {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/github/webhook", bytes.NewReader(raw))
		req.Header.Set("X-GitHub-Event", evType)
		req.Header.Set("X-Hub-Signature-256", signWebhookBody("whsec-test", raw))
		rec := httptest.NewRecorder()
		w.handler.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := sendWH("ping", map[string]any{"zen": "ok"}); code != 200 {
		t.Fatalf("ping=%d", code)
	}
	if code := sendWH("issues", map[string]any{
		"action":     "opened",
		"repository": map[string]any{"id": 9001, "full_name": "acme/claims"},
		"issue":      map[string]any{"number": 7, "title": "Bug", "body": "@factory look", "user": map[string]any{"login": "alice", "type": "User"}},
	}); code != 202 {
		t.Fatalf("issues.opened=%d", code)
	}
	if code := sendWH("issues", map[string]any{
		"action":     "labeled",
		"repository": map[string]any{"id": 9001, "full_name": "acme/claims"},
		"label":      map[string]any{"name": "bug"},
		"issue":      map[string]any{"number": 7, "title": "Bug", "user": map[string]any{"login": "alice", "type": "User"}},
	}); code != 202 {
		t.Fatalf("issues.labeled=%d", code)
	}
	if code := sendWH("pull_request", map[string]any{
		"action": "synchronize", "repository": map[string]any{"id": 9001, "full_name": "acme/claims"},
		"pull_request": map[string]any{"number": 9, "title": "PR", "head": map[string]any{"ref": "f1", "sha": "sha1"}, "base": map[string]any{"ref": defaultBranch}},
	}); code != 202 {
		t.Fatalf("pr.synchronize=%d", code)
	}
	if code := sendWH("pull_request", map[string]any{
		"action": "closed", "repository": map[string]any{"id": 9001, "full_name": "acme/claims"},
		"pull_request": map[string]any{"number": 9, "merged": true, "title": "PR", "head": map[string]any{"ref": "f1", "sha": "sha1"}, "base": map[string]any{"ref": defaultBranch}},
	}); code != 202 {
		t.Fatalf("pr.merged=%d", code)
	}
	if code := sendWH("pull_request_review_comment", map[string]any{
		"action": "created", "repository": map[string]any{"id": 9001, "full_name": "acme/claims"},
		"pull_request": map[string]any{"number": 9, "title": "PR", "head": map[string]any{"ref": "f1", "sha": "sha1"}, "base": map[string]any{"ref": defaultBranch}},
		"comment":      map[string]any{"id": 88, "body": "@factory fix nit", "user": map[string]any{"login": "carol", "type": "User"}},
	}); code != 202 {
		t.Fatalf("pr_review_comment=%d", code)
	}
	if code := sendWH("push", map[string]any{
		"ref": "refs/heads/" + defaultBranch, "after": "deadbeef1234",
		"repository":  map[string]any{"id": 9001, "full_name": "acme/claims"},
		"sender":      map[string]any{"login": "alice", "type": "User"},
		"head_commit": map[string]any{"id": "deadbeef1234", "message": "ship"},
	}); code != 202 {
		t.Fatalf("push=%d", code)
	}
	if code := sendWH("check_run", map[string]any{
		"action": "completed", "repository": map[string]any{"id": 9001, "full_name": "acme/claims"},
		"sender": map[string]any{"login": "ci", "type": "User"},
		"check_run": map[string]any{
			"id": 999, "name": "unit-tests", "head_sha": "sha1", "conclusion": "failure",
			"pull_requests": []map[string]any{{"number": 9, "head": map[string]any{"ref": "f1"}, "base": map[string]any{"ref": defaultBranch}}},
		},
	}); code != 202 {
		t.Fatalf("check_run=%d", code)
	}
	// Unregistered repo is ignored without failing.
	if code := sendWH("push", map[string]any{"ref": "refs/heads/" + defaultBranch, "after": "abc", "repository": map[string]any{"id": 1, "full_name": "other/repo"}}); code != 202 {
		t.Fatalf("unregistered repo=%d", code)
	}

	// Branch & draft & mention handle filters on githubBindingMatches.
	draftFalse := false
	b := IntakeBinding{
		Source: kindGitHub,
		GitHub: &GitHubIntakeFilter{
			Repositories:  []string{"claims"},
			EventTypes:    []string{"check_run.completed", "pr.opened", "mention.factory"},
			Branches:      []string{defaultBranch},
			IgnoreDrafts:  &draftFalse,
			MentionHandle: "@factory",
		},
	}
	if !githubBindingMatches(&b, &githubEvent{SchemaVersion: 1, Type: "pr.opened", Repository: "claims", BaseBranch: defaultBranch, Draft: true}) {
		t.Fatal("expected draft PR on matching base branch to pass with IgnoreDrafts=false")
	}
	if githubBindingMatches(&b, &githubEvent{SchemaVersion: 1, Type: "pr.opened", Repository: "claims", BaseBranch: "other"}) {
		t.Fatal("unexpected branch match")
	}
	if !githubBindingMatches(&b, &githubEvent{SchemaVersion: 1, Type: "mention.factory", Repository: "claims", DefaultBranch: defaultBranch, Body: "@factory ping"}) {
		t.Fatal("expected default branch & mention handle match")
	}

	// Canceled poller loop exits immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w.s.runGitHubPoller(ctx)
}
