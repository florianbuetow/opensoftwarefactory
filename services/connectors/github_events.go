package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
)

const githubSyncPrefix = "github-sync"

var (
	githubEventNamespace      = uuid.MustParse("8b9c232d-4a59-4e11-8e23-1d8a7e5c9012")
	supportedGitHubEventTypes = map[string]bool{
		"mention.factory":     true,
		"issue.opened":        true,
		"issue.labeled":       true,
		"comment.created":     true,
		"pr.opened":           true,
		"pr.synchronized":     true,
		"pr.review_requested": true,
		"pr.merged":           true,
		"push":                true,
		"check_run.completed": true,
	}
)

type githubEvent struct {
	OccurredAt     time.Time `json:"occurred_at"`
	ID             string    `json:"id"`
	Source         string    `json:"source"`
	Type           string    `json:"type"`
	Repository     string    `json:"repository"`
	FullName       string    `json:"full_name"`
	DeliveryMethod string    `json:"delivery_method"`
	DeliveryID     string    `json:"delivery_id,omitempty"`
	Actor          string    `json:"actor,omitempty"`
	ActorType      string    `json:"actor_type,omitempty"`
	SubjectKind    string    `json:"subject_kind,omitempty"`
	Title          string    `json:"title,omitempty"`
	Body           string    `json:"body,omitempty"`
	HTMLURL        string    `json:"html_url,omitempty"`
	BaseBranch     string    `json:"base_branch,omitempty"`
	HeadBranch     string    `json:"head_branch,omitempty"`
	HeadSHA        string    `json:"head_sha,omitempty"`
	SourceBranch   string    `json:"source_branch,omitempty"`
	DefaultBranch  string    `json:"default_branch,omitempty"`
	Conclusion     string    `json:"conclusion,omitempty"`
	RawAction      string    `json:"raw_action,omitempty"`
	Labels         []string  `json:"labels,omitempty"`
	CommentID      int64     `json:"comment_id,omitempty"`
	SchemaVersion  int       `json:"schema_version"`
	Number         int       `json:"number,omitempty"`
	PRNumber       int       `json:"pr_number,omitempty"`
	Draft          bool      `json:"draft,omitempty"`
}

type githubRepoSyncState struct {
	ETags            map[string]string `json:"etags,omitempty"`
	SeenPRHeads      map[string]string `json:"seen_pr_heads,omitempty"`
	LastPollAt       *time.Time        `json:"last_poll_at,omitempty"`
	LastSuccessAt    *time.Time        `json:"last_success_at,omitempty"`
	RateLimitResetAt *time.Time        `json:"rate_limit_reset_at,omitempty"`
	Cursor           time.Time         `json:"cursor"`
	Repository       string            `json:"repository"`
	FullName         string            `json:"full_name"`
	LastError        string            `json:"last_error,omitempty"`
	LastHTTPStatus   int               `json:"last_http_status,omitempty"`
	EventsPublished  int               `json:"events_published"`
}

func githubSyncObject(repoName string) string { return githubSyncPrefix + "/" + repoName + ".json" }

func githubEventID(canonicalKey string) string {
	return uuid.NewSHA1(githubEventNamespace, []byte(canonicalKey)).String()
}

func githubEventSubject(repoName, eventType string) string {
	safeRepo := strings.ReplaceAll(repoName, ".", "_")
	return "factory.github." + safeRepo + "." + eventType
}

func githubEventStreamConfig(name string) jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name:         name,
		Subjects:     []string{"factory.github.>"},
		Retention:    jetstream.LimitsPolicy,
		Discard:      jetstream.DiscardNew,
		Storage:      jetstream.FileStorage,
		Replicas:     1,
		MaxConsumers: -1,
		MaxMsgs:      -1,
		MaxBytes:     -1,
		MaxMsgSize:   -1,
		Duplicates:   24 * time.Hour,
	}
}

func ensureGitHubEventStream(ctx context.Context, js jetstream.JetStream, name string, log *slog.Logger) error {
	for {
		_, err := js.CreateOrUpdateStream(ctx, githubEventStreamConfig(name))
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if log != nil {
			log.Warn("waiting to provision GitHub event stream", "stream", name, "error", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (s *service) publishGitHubEvent(ctx context.Context, ev *githubEvent) error {
	if s.js == nil {
		return errors.New("JetStream is not connected")
	}
	if s.githubApp != nil && ev.Actor != "" && strings.EqualFold(ev.Actor, s.githubApp.botLogin()) {
		return nil
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = s.js.Publish(ctx, githubEventSubject(ev.Repository, ev.Type), payload, jetstream.WithMsgID(ev.ID))
	return err
}

func githubBindingMatches(binding *IntakeBinding, ev *githubEvent) bool {
	if binding == nil || binding.Source != kindGitHub || binding.GitHub == nil || ev.SchemaVersion != 1 {
		return false
	}
	filter := binding.GitHub
	if !slices.Contains(filter.Repositories, ev.Repository) {
		return false
	}
	if !slices.Contains(filter.EventTypes, ev.Type) {
		return false
	}
	ignoreBots := filter.IgnoreBots == nil || *filter.IgnoreBots
	if ignoreBots && (ev.ActorType == "Bot" || strings.HasSuffix(strings.ToLower(ev.Actor), "[bot]")) {
		return false
	}
	ignoreDrafts := filter.IgnoreDrafts == nil || *filter.IgnoreDrafts
	if ignoreDrafts && ev.Draft {
		return false
	}
	if len(filter.Labels) > 0 && !anyFoldMatch(filter.Labels, ev.Labels) {
		return false
	}
	if len(filter.Branches) > 0 && !githubBranchMatches(filter.Branches, ev) {
		return false
	}
	if ev.Type == "mention.factory" && strings.TrimSpace(filter.MentionHandle) != "" {
		if !containsMentionHandle(ev.Title+"\n"+ev.Body, filter.MentionHandle) {
			return false
		}
	}
	return true
}

func anyFoldMatch(want, have []string) bool {
	for _, w := range want {
		for _, h := range have {
			if strings.EqualFold(strings.TrimSpace(w), strings.TrimSpace(h)) {
				return true
			}
		}
	}
	return false
}

func githubBranchMatches(branches []string, ev *githubEvent) bool {
	candidates := []string{ev.BaseBranch, ev.SourceBranch, ev.HeadBranch}
	hasBranch := false
	for _, c := range candidates {
		if c != "" {
			hasBranch = true
			if slices.Contains(branches, c) {
				return true
			}
		}
	}
	if !hasBranch && ev.DefaultBranch != "" {
		return slices.Contains(branches, ev.DefaultBranch)
	}
	return false
}

func containsMentionHandle(text, handle string) bool {
	handle = strings.ToLower(strings.TrimSpace(handle))
	if handle == "" || text == "" {
		return false
	}
	stripped := stripCodeFences(text)
	lower := strings.ToLower(stripped)
	offset := 0
	for {
		idx := strings.Index(lower[offset:], handle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(handle)
		prevOK := start == 0 || !isMentionWordChar(lower[start-1])
		nextOK := end == len(lower) || !isMentionWordChar(lower[end])
		if prevOK && nextOK {
			return true
		}
		offset = start + len(handle)
	}
}

func stripCodeFences(text string) string {
	lines := strings.Split(text, "\n")
	var out strings.Builder
	inFence := false
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			continue
		}
		if !inFence {
			out.WriteString(line)
			out.WriteByte('\n')
		}
	}
	return out.String()
}

func isMentionWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '-' || b == '/'
}

func (s *service) runGitHubPoller(ctx context.Context) {
	interval := s.cfg.githubPollInterval
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		s.pollAllGitHubRepos(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *service) pollAllGitHubRepos(ctx context.Context) {
	if s.githubApp == nil || s.blobs.base == "" {
		return
	}
	ids, err := s.blobs.list(ctx, repositoryPrefix)
	if err != nil {
		return
	}
	for _, id := range ids {
		var repo repository
		if err := s.blobs.getJSON(ctx, id, &repo); err != nil {
			continue
		}
		if repo.Kind != kindGitHub || repo.GitHubInstallationID == nil || *repo.GitHubInstallationID <= 0 {
			continue
		}
		if _, err := s.pollGitHubRepo(ctx, &repo, 0, false); err != nil {
			s.log.Warn("github repo poll failed", "repository", repo.Name, "error", err)
		}
	}
}

func (s *service) getGitHubRepoSync(w http.ResponseWriter, r *http.Request) {
	repo, err := s.loadRepository(r.Context(), r.PathValue("name"))
	if errors.Is(err, errNotFound) {
		s.fail(w, 404, errors.New("this repository does not exist"))
		return
	}
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	var st githubRepoSyncState
	err = s.blobs.getJSON(r.Context(), githubSyncObject(repo.Name), &st)
	if errors.Is(err, errNotFound) {
		writeJSON(w, 200, githubRepoSyncState{Repository: repo.Name})
		return
	}
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	writeJSON(w, 200, st)
}

func (s *service) syncGitHubRepoNow(w http.ResponseWriter, r *http.Request) {
	repo, err := s.loadRepository(r.Context(), r.PathValue("name"))
	if errors.Is(err, errNotFound) {
		s.fail(w, 404, errors.New("this repository does not exist"))
		return
	}
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	if repo.Kind != kindGitHub || repo.GitHubInstallationID == nil || *repo.GitHubInstallationID <= 0 {
		s.fail(w, 409, fmt.Errorf("repository %q is not connected through the GitHub App", repo.Name))
		return
	}
	if s.githubApp == nil {
		s.fail(w, 422, errors.New("GitHub App is not configured on this Factory"))
		return
	}
	var in struct {
		LookbackSeconds int `json:"lookback_seconds"`
	}
	if readErr := readJSON(w, r, &in); readErr != nil {
		s.fail(w, 400, readErr)
		return
	}
	var lookback time.Duration
	if in.LookbackSeconds > 0 {
		lookback = time.Duration(in.LookbackSeconds) * time.Second
	}
	st, err := s.pollGitHubRepo(r.Context(), &repo, lookback, true)
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	writeJSON(w, 200, st)
}

func (s *service) loadGitHubSyncState(ctx context.Context, repo *repository, fullName string) (githubRepoSyncState, error) {
	var st githubRepoSyncState
	err := s.blobs.getJSON(ctx, githubSyncObject(repo.Name), &st)
	if errors.Is(err, errNotFound) {
		st = githubRepoSyncState{
			Repository:  repo.Name,
			FullName:    fullName,
			ETags:       map[string]string{},
			SeenPRHeads: map[string]string{},
		}
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if st.ETags == nil {
		st.ETags = map[string]string{}
	}
	if st.SeenPRHeads == nil {
		st.SeenPRHeads = map[string]string{}
	}
	st.Repository = repo.Name
	st.FullName = fullName
	return st, nil
}

func (s *service) saveGitHubSyncState(ctx context.Context, st *githubRepoSyncState) error {
	return s.blobs.putJSON(ctx, githubSyncObject(st.Repository), st, "connectors", "")
}

func (s *service) pollGitHubRepo(ctx context.Context, repo *repository, lookbackOverride time.Duration, manual bool) (githubRepoSyncState, error) {
	_, owner, repoSlug, err := canonicalGitHubURL(repo.URL)
	if err != nil {
		return githubRepoSyncState{}, err
	}
	fullName := owner + "/" + repoSlug
	st, err := s.loadGitHubSyncState(ctx, repo, fullName)
	if err != nil {
		return st, err
	}
	now := s.now().UTC()
	if !manual && st.RateLimitResetAt != nil && now.Before(*st.RateLimitResetAt) {
		return st, nil
	}
	st.LastPollAt = &now

	// Cold start without explicit backfill sets cursor = now so old issues do not flood Intake.
	if st.Cursor.IsZero() && lookbackOverride <= 0 {
		st.Cursor = now
		st.LastSuccessAt = &now
		st.LastError = ""
		st.LastHTTPStatus = http.StatusOK
		if saveErr := s.saveGitHubSyncState(ctx, &st); saveErr != nil {
			return st, saveErr
		}
		return st, nil
	}

	since := st.Cursor.Add(-s.cfg.githubSyncLookback)
	if lookbackOverride > 0 {
		since = now.Add(-lookbackOverride)
	}
	if since.IsZero() {
		since = now.Add(-5 * time.Minute)
	}
	cutoff := st.Cursor
	if lookbackOverride > 0 {
		cutoff = since
	}

	token, err := s.githubApp.installationToken(ctx, *repo.GitHubInstallationID)
	if err != nil {
		st.LastError = err.Error()
		if saveErr := s.saveGitHubSyncState(ctx, &st); saveErr != nil {
			return st, errors.Join(err, saveErr)
		}
		return st, err
	}

	mentionHandle := s.cfg.githubMentionHandle
	if mentionHandle == "" {
		mentionHandle = "@factory"
	}

	var (
		events       []githubEvent
		maxTimestamp = st.Cursor
		lastStatus   = http.StatusOK
	)

	collectTime := func(ts time.Time) {
		if ts.After(maxTimestamp) {
			maxTimestamp = ts
		}
	}

	// 1. Poll Issues
	issuesPath := "/repos/" + fullName + "/issues?state=open&sort=updated&direction=desc&per_page=100&since=" + url.QueryEscape(since.UTC().Format(time.RFC3339))
	var issues []ghIssue
	code, retryAt, err := s.githubPollEndpoint(ctx, token, issuesPath, &st, "issues", manual, &issues)
	if code > 0 {
		lastStatus = code
	}
	if err != nil {
		return s.failGitHubPoll(ctx, &st, lastStatus, retryAt, err)
	}
	for i := range issues {
		iss := &issues[i]
		if iss.PullRequest != nil {
			continue
		}
		collectTime(iss.UpdatedAt)
		if !iss.CreatedAt.IsZero() && !iss.CreatedAt.Before(cutoff) {
			events = append(events, s.normalizeIssueEvent(repo, fullName, "issue.opened", "opened", "poll", "", iss, mentionHandle)...)
		} else if !iss.UpdatedAt.Before(cutoff) && containsMentionHandle(iss.Title+"\n"+iss.Body, mentionHandle) {
			events = append(events, s.normalizeIssueMention(repo, fullName, "poll", "", iss))
		}
	}

	// 2. Poll Issue Comments
	commentsPath := "/repos/" + fullName + "/issues/comments?sort=updated&direction=desc&per_page=100&since=" + url.QueryEscape(since.UTC().Format(time.RFC3339))
	var comments []ghComment
	code, retryAt, err = s.githubPollEndpoint(ctx, token, commentsPath, &st, "issue_comments", manual, &comments)
	if code > 0 {
		lastStatus = code
	}
	if err != nil {
		return s.failGitHubPoll(ctx, &st, lastStatus, retryAt, err)
	}
	for i := range comments {
		c := &comments[i]
		collectTime(c.UpdatedAt)
		if c.UpdatedAt.Before(cutoff) && c.CreatedAt.Before(cutoff) {
			continue
		}
		num := issueNumberFromURL(c.IssueURL)
		subjectKind := "issue"
		if strings.Contains(c.HTMLURL, "/pull/") {
			subjectKind = publishPullRequest
		}
		events = append(events, s.normalizeCommentEvents(repo, fullName, subjectKind, num, "", "", "", "", "poll", "", c, mentionHandle)...)
	}

	// 3. Poll Pull Requests
	pullsPath := "/repos/" + fullName + "/pulls?state=all&sort=updated&direction=desc&per_page=50"
	var pulls []ghPullRequest
	code, retryAt, err = s.githubPollEndpoint(ctx, token, pullsPath, &st, "pulls", manual, &pulls)
	if code > 0 {
		lastStatus = code
	}
	if err != nil {
		return s.failGitHubPoll(ctx, &st, lastStatus, retryAt, err)
	}
	for i := range pulls {
		pr := &pulls[i]
		collectTime(pr.UpdatedAt)
		if pr.UpdatedAt.Before(cutoff) {
			continue
		}
		numKey := strconv.Itoa(pr.Number)
		prevHead := st.SeenPRHeads[numKey]
		switch {
		case pr.MergedAt != nil && !pr.MergedAt.Before(cutoff):
			events = append(events, s.normalizePREvent(repo, fullName, "pr.merged", "closed", "poll", "", pr))
		case !pr.CreatedAt.IsZero() && !pr.CreatedAt.Before(cutoff):
			events = append(events, s.normalizePREvent(repo, fullName, "pr.opened", "opened", "poll", "", pr))
			if containsMentionHandle(pr.Title+"\n"+pr.Body, mentionHandle) {
				events = append(events, s.normalizePRMention(repo, fullName, "poll", "", pr))
			}
		case prevHead != "" && pr.Head.SHA != "" && prevHead != pr.Head.SHA:
			events = append(events, s.normalizePREvent(repo, fullName, "pr.synchronized", "synchronize", "poll", "", pr))
		}
		if pr.Head.SHA != "" {
			st.SeenPRHeads[numKey] = pr.Head.SHA
		}
	}

	// 4. Poll Repository Events (Push / Review / CheckRun if surfaced)
	eventsPath := "/repos/" + fullName + "/events?per_page=50"
	var ghEvs []ghRepoEvent
	code, _, err = s.githubPollEndpoint(ctx, token, eventsPath, &st, "events", manual, &ghEvs)
	if err == nil {
		for i := range ghEvs {
			ge := &ghEvs[i]
			collectTime(ge.CreatedAt)
			if ge.CreatedAt.Before(cutoff) {
				continue
			}
			if ge.Type == "PushEvent" {
				branch := strings.TrimPrefix(ge.Payload.Ref, "refs/heads/")
				head := ge.Payload.Head
				if head == "" {
					head = ge.ID
				}
				events = append(events, githubEvent{
					ID:             githubEventID(fmt.Sprintf("push:%s:%s:%s", fullName, branch, head)),
					SchemaVersion:  1,
					Source:         "github",
					Type:           "push",
					Repository:     repo.Name,
					FullName:       fullName,
					OccurredAt:     ge.CreatedAt.UTC(),
					DeliveryMethod: "poll",
					Actor:          ge.Actor.Login,
					ActorType:      ge.Actor.Type,
					SubjectKind:    "commit",
					HeadBranch:     branch,
					SourceBranch:   branch,
					HeadSHA:        head,
					DefaultBranch:  repo.DefaultBranch,
				})
			}
		}
	} else if code != http.StatusNotFound {
		return s.failGitHubPoll(ctx, &st, code, nil, err)
	}

	published := 0
	for i := range events {
		if err := s.publishGitHubEvent(ctx, &events[i]); err != nil {
			st.LastError = err.Error()
			if saveErr := s.saveGitHubSyncState(ctx, &st); saveErr != nil {
				return st, errors.Join(err, saveErr)
			}
			return st, err
		}
		published++
	}
	if maxTimestamp.Before(now) && len(events) == 0 {
		maxTimestamp = now
	}
	st.Cursor = maxTimestamp
	st.RateLimitResetAt = nil
	st.LastError = ""
	st.LastSuccessAt = &now
	st.LastHTTPStatus = lastStatus
	st.EventsPublished += published
	if err := s.saveGitHubSyncState(ctx, &st); err != nil {
		return st, err
	}
	return st, nil
}

func (s *service) failGitHubPoll(ctx context.Context, st *githubRepoSyncState, status int, retryAt *time.Time, err error) (githubRepoSyncState, error) {
	st.LastHTTPStatus = status
	st.LastError = err.Error()
	st.RateLimitResetAt = retryAt
	if saveErr := s.saveGitHubSyncState(ctx, st); saveErr != nil {
		return *st, errors.Join(err, saveErr)
	}
	return *st, err
}

func (s *service) githubPollEndpoint(ctx context.Context, token, path string, st *githubRepoSyncState, key string, bypassETag bool, out any) (status int, retryAt *time.Time, err error) {
	// Target URL is built from operator-configured GITHUB_API_URL.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.githubAPI+path, http.NoBody)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", githubMediaType)
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	if !bypassETag {
		if etag := st.ETags[key]; etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
	}
	client := noRedirectClient(s.http)
	if s.cfg.githubAPITimeout > 0 {
		clone := *client
		clone.Timeout = s.cfg.githubAPITimeout
		client = &clone
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, errors.New("GitHub is not reachable")
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if etag := resp.Header.Get("ETag"); etag != "" {
		st.ETags[key] = etag
	}
	if resp.StatusCode == http.StatusNotModified {
		return resp.StatusCode, nil, nil
	}
	if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0") {
		reset := s.parseRateLimitReset(resp.Header)
		return resp.StatusCode, &reset, fmt.Errorf("GitHub rate limit hit (%s)", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, nil, fmt.Errorf("GitHub answered %s: %s", resp.Status, scrubSecret(strings.TrimSpace(string(data)), token))
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, nil, err
		}
	}
	return resp.StatusCode, nil, nil
}

func (s *service) parseRateLimitReset(h http.Header) time.Time {
	now := s.now().UTC()
	if retry := h.Get("Retry-After"); retry != "" {
		if secs, err := strconv.Atoi(retry); err == nil && secs > 0 {
			return now.Add(time.Duration(secs) * time.Second)
		}
	}
	if resetUnix := h.Get("X-RateLimit-Reset"); resetUnix != "" {
		if ts, err := strconv.ParseInt(resetUnix, 10, 64); err == nil && ts > 0 {
			return time.Unix(ts, 0).UTC()
		}
	}
	return now.Add(time.Minute)
}

func (s *service) handleGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	if s.githubApp == nil || strings.TrimSpace(s.githubApp.webhookSecret) == "" {
		s.fail(w, 403, errors.New("GitHub webhook secret is not configured"))
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		s.fail(w, 400, fmt.Errorf("reading webhook body: %w", err))
		return
	}
	if !s.githubApp.verifyWebhookSignature(raw, r.Header.Get("X-Hub-Signature-256")) {
		s.fail(w, 401, errors.New("invalid GitHub webhook signature"))
		return
	}
	ghEventType := strings.TrimSpace(r.Header.Get("X-GitHub-Event"))
	deliveryID := strings.TrimSpace(r.Header.Get("X-GitHub-Delivery"))
	if ghEventType == "ping" {
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}

	var envelope struct {
		Repository struct {
			FullName string `json:"full_name"`
			ID       int64  `json:"id"`
		} `json:"repository"`
	}
	if parseErr := json.Unmarshal(raw, &envelope); parseErr != nil {
		s.fail(w, 400, errors.New("invalid webhook JSON payload"))
		return
	}
	repo, fullName, found, err := s.findRegisteredGitHubRepo(r.Context(), envelope.Repository.ID, envelope.Repository.FullName)
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	if !found {
		writeJSON(w, 202, map[string]any{"ignored": true, "reason": "repository is not registered"})
		return
	}
	mentionHandle := s.cfg.githubMentionHandle
	if mentionHandle == "" {
		mentionHandle = "@factory"
	}
	events, err := s.normalizeWebhookPayload(repo, fullName, ghEventType, deliveryID, raw, mentionHandle)
	if err != nil {
		s.fail(w, 400, err)
		return
	}
	published := 0
	for i := range events {
		if err := s.publishGitHubEvent(r.Context(), &events[i]); err != nil {
			s.fail(w, 502, err)
			return
		}
		published++
	}
	writeJSON(w, 202, map[string]any{"accepted": published})
}

func (s *service) findRegisteredGitHubRepo(ctx context.Context, ghRepoID int64, fullName string) (foundRepo *repository, canonicalFullName string, found bool, err error) {
	ids, err := s.blobs.list(ctx, repositoryPrefix)
	if err != nil {
		return nil, "", false, err
	}
	for _, id := range ids {
		var repo repository
		if getErr := s.blobs.getJSON(ctx, id, &repo); getErr != nil {
			continue
		}
		if repo.Kind != kindGitHub {
			continue
		}
		_, owner, slug, urlErr := canonicalGitHubURL(repo.URL)
		if urlErr != nil {
			continue
		}
		canonicalName := owner + "/" + slug
		if (ghRepoID > 0 && repo.GitHubRepositoryID != nil && *repo.GitHubRepositoryID == ghRepoID) ||
			(fullName != "" && strings.EqualFold(canonicalName, fullName)) {
			return &repo, canonicalName, true, nil
		}
	}
	return nil, "", false, nil
}

func (s *service) normalizeWebhookPayload(repo *repository, fullName, ghEvent, deliveryID string, raw []byte, mentionHandle string) ([]githubEvent, error) {
	var p struct {
		Issue *ghIssue `json:"issue"`
		Label *struct {
			Name string `json:"name"`
		} `json:"label"`
		Comment     *ghComment     `json:"comment"`
		PullRequest *ghPullRequest `json:"pull_request"`
		HeadCommit  *struct {
			Timestamp time.Time `json:"timestamp"`
			ID        string    `json:"id"`
			Message   string    `json:"message"`
			URL       string    `json:"url"`
		} `json:"head_commit"`
		CheckRun *struct {
			CompletedAt time.Time `json:"completed_at"`
			Name        string    `json:"name"`
			HeadSHA     string    `json:"head_sha"`
			Conclusion  string    `json:"conclusion"`
			HTMLURL     string    `json:"html_url"`
			PullReqs    []struct {
				Head struct {
					Ref string `json:"ref"`
					SHA string `json:"sha"`
				} `json:"head"`
				Base struct {
					Ref string `json:"ref"`
				} `json:"base"`
				Number int `json:"number"`
			} `json:"pull_requests"`
			ID int64 `json:"id"`
		} `json:"check_run"`
		Sender ghUser `json:"sender"`
		Action string `json:"action"`
		Ref    string `json:"ref"`
		After  string `json:"after"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	switch ghEvent {
	case "issues":
		if p.Issue == nil {
			return nil, nil
		}
		switch p.Action {
		case "opened":
			return s.normalizeIssueEvent(repo, fullName, "issue.opened", p.Action, "webhook", deliveryID, p.Issue, mentionHandle), nil
		case "labeled":
			label := ""
			if p.Label != nil {
				label = p.Label.Name
			}
			ev := s.normalizeIssueBase(repo, fullName, "issue.labeled", p.Action, "webhook", deliveryID, p.Issue)
			ev.ID = githubEventID(fmt.Sprintf("issue:%s:%d:issue.labeled:%s:%s", fullName, p.Issue.Number, label, p.Issue.UpdatedAt.UTC().Format(time.RFC3339)))
			return []githubEvent{ev}, nil
		}
	case "issue_comment":
		if p.Action == "created" && p.Issue != nil && p.Comment != nil {
			subjectKind := "issue"
			if p.Issue.PullRequest != nil {
				subjectKind = publishPullRequest
			}
			return s.normalizeCommentEvents(repo, fullName, subjectKind, p.Issue.Number, p.Issue.Title, "", "", "", "webhook", deliveryID, p.Comment, mentionHandle), nil
		}
	case publishPullRequest:
		if p.PullRequest == nil {
			return nil, nil
		}
		switch p.Action {
		case "opened":
			out := []githubEvent{s.normalizePREvent(repo, fullName, "pr.opened", p.Action, "webhook", deliveryID, p.PullRequest)}
			if containsMentionHandle(p.PullRequest.Title+"\n"+p.PullRequest.Body, mentionHandle) {
				out = append(out, s.normalizePRMention(repo, fullName, "webhook", deliveryID, p.PullRequest))
			}
			return out, nil
		case "synchronize":
			return []githubEvent{s.normalizePREvent(repo, fullName, "pr.synchronized", p.Action, "webhook", deliveryID, p.PullRequest)}, nil
		case "review_requested":
			return []githubEvent{s.normalizePREvent(repo, fullName, "pr.review_requested", p.Action, "webhook", deliveryID, p.PullRequest)}, nil
		case "closed":
			if p.PullRequest.Merged || p.PullRequest.MergedAt != nil {
				return []githubEvent{s.normalizePREvent(repo, fullName, "pr.merged", p.Action, "webhook", deliveryID, p.PullRequest)}, nil
			}
		}
	case "pull_request_review_comment":
		if p.Action == "created" && p.PullRequest != nil && p.Comment != nil {
			return s.normalizeCommentEvents(repo, fullName, publishPullRequest, p.PullRequest.Number, p.PullRequest.Title, p.PullRequest.Base.Ref, p.PullRequest.Head.Ref, p.PullRequest.Head.SHA, "webhook", deliveryID, p.Comment, mentionHandle), nil
		}
	case "push":
		branch := strings.TrimPrefix(p.Ref, "refs/heads/")
		if branch == "" || p.After == "" || p.After == "0000000000000000000000000000000000000000" {
			return nil, nil
		}
		ts := s.now().UTC()
		htmlURL := ""
		title := ""
		if p.HeadCommit != nil {
			if !p.HeadCommit.Timestamp.IsZero() {
				ts = p.HeadCommit.Timestamp.UTC()
			}
			htmlURL = p.HeadCommit.URL
			title = p.HeadCommit.Message
		}
		return []githubEvent{{
			ID:             githubEventID(fmt.Sprintf("push:%s:%s:%s", fullName, branch, p.After)),
			SchemaVersion:  1,
			Source:         "github",
			Type:           "push",
			Repository:     repo.Name,
			FullName:       fullName,
			OccurredAt:     ts,
			DeliveryMethod: "webhook",
			DeliveryID:     deliveryID,
			Actor:          p.Sender.Login,
			ActorType:      p.Sender.Type,
			SubjectKind:    "commit",
			Title:          title,
			HTMLURL:        htmlURL,
			HeadBranch:     branch,
			SourceBranch:   branch,
			HeadSHA:        p.After,
			DefaultBranch:  repo.DefaultBranch,
		}}, nil
	case "check_run":
		if p.Action == "completed" && p.CheckRun != nil {
			ts := p.CheckRun.CompletedAt.UTC()
			if ts.IsZero() {
				ts = s.now().UTC()
			}
			ev := githubEvent{
				ID:             githubEventID(fmt.Sprintf("check_run:%s:%d:%s", fullName, p.CheckRun.ID, ts.Format(time.RFC3339))),
				SchemaVersion:  1,
				Source:         "github",
				Type:           "check_run.completed",
				Repository:     repo.Name,
				FullName:       fullName,
				OccurredAt:     ts,
				DeliveryMethod: "webhook",
				DeliveryID:     deliveryID,
				Actor:          p.Sender.Login,
				ActorType:      p.Sender.Type,
				SubjectKind:    "check_run",
				Title:          p.CheckRun.Name,
				HTMLURL:        p.CheckRun.HTMLURL,
				HeadSHA:        p.CheckRun.HeadSHA,
				Conclusion:     p.CheckRun.Conclusion,
				SourceBranch:   repo.DefaultBranch,
				DefaultBranch:  repo.DefaultBranch,
				RawAction:      p.Action,
			}
			if len(p.CheckRun.PullReqs) > 0 {
				pr := p.CheckRun.PullReqs[0]
				ev.Number = pr.Number
				ev.PRNumber = pr.Number
				ev.HeadBranch = pr.Head.Ref
				ev.BaseBranch = pr.Base.Ref
				if pr.Head.Ref != "" {
					ev.SourceBranch = pr.Head.Ref
				}
			}
			return []githubEvent{ev}, nil
		}
	}
	return nil, nil
}

type ghUser struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

type ghLabel struct {
	Name string `json:"name"`
}

type ghIssue struct {
	PullRequest *struct {
		URL string `json:"url"`
	} `json:"pull_request,omitempty"`
	User      ghUser    `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url"`
	Labels    []ghLabel `json:"labels"`
	Number    int       `json:"number"`
}

type ghComment struct {
	User      ghUser    `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url"`
	IssueURL  string    `json:"issue_url"`
	ID        int64     `json:"id"`
}

type ghPullRequest struct {
	MergedAt  *time.Time `json:"merged_at,omitempty"`
	User      ghUser     `json:"user"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	HTMLURL   string     `json:"html_url"`
	Head      struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
	Labels []ghLabel `json:"labels"`
	Number int       `json:"number"`
	Draft  bool      `json:"draft"`
	Merged bool      `json:"merged"`
}

type ghRepoEvent struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	Actor     ghUser    `json:"actor"`
	CreatedAt time.Time `json:"created_at"`
	Payload   struct {
		Ref  string `json:"ref"`
		Head string `json:"head"`
	} `json:"payload"`
}

func labelNames(labels []ghLabel) []string {
	if len(labels) == 0 {
		return nil
	}
	out := make([]string, 0, len(labels))
	for _, l := range labels {
		if l.Name != "" {
			out = append(out, l.Name)
		}
	}
	return out
}

func issueNumberFromURL(raw string) int {
	if raw == "" {
		return 0
	}
	parts := strings.Split(strings.TrimRight(raw, "/"), "/")
	n, err := strconv.Atoi(parts[len(parts)-1])
	if err != nil {
		return 0
	}
	return n
}

func (s *service) normalizeIssueBase(repo *repository, fullName, eventType, action, method, deliveryID string, iss *ghIssue) githubEvent {
	ts := iss.CreatedAt.UTC()
	if !iss.UpdatedAt.IsZero() {
		ts = iss.UpdatedAt.UTC()
	}
	return githubEvent{
		ID:             githubEventID(fmt.Sprintf("issue:%s:%d:%s:%s", fullName, iss.Number, eventType, iss.CreatedAt.UTC().Format(time.RFC3339))),
		SchemaVersion:  1,
		Source:         "github",
		Type:           eventType,
		Repository:     repo.Name,
		FullName:       fullName,
		OccurredAt:     ts,
		DeliveryMethod: method,
		DeliveryID:     deliveryID,
		Actor:          iss.User.Login,
		ActorType:      iss.User.Type,
		SubjectKind:    "issue",
		Number:         iss.Number,
		Title:          iss.Title,
		Body:           iss.Body,
		HTMLURL:        iss.HTMLURL,
		Labels:         labelNames(iss.Labels),
		SourceBranch:   repo.DefaultBranch,
		DefaultBranch:  repo.DefaultBranch,
		RawAction:      action,
	}
}

func (s *service) normalizeIssueEvent(repo *repository, fullName, eventType, action, method, deliveryID string, iss *ghIssue, mentionHandle string) []githubEvent {
	ev := s.normalizeIssueBase(repo, fullName, eventType, action, method, deliveryID, iss)
	out := []githubEvent{ev}
	if containsMentionHandle(iss.Title+"\n"+iss.Body, mentionHandle) {
		out = append(out, s.normalizeIssueMention(repo, fullName, method, deliveryID, iss))
	}
	return out
}

func (s *service) normalizeIssueMention(repo *repository, fullName, method, deliveryID string, iss *ghIssue) githubEvent {
	ev := s.normalizeIssueBase(repo, fullName, "mention.factory", "mention", method, deliveryID, iss)
	ev.ID = githubEventID(fmt.Sprintf("subject:%s:issue:%d:mention.factory", fullName, iss.Number))
	return ev
}

func (s *service) normalizeCommentEvents(repo *repository, fullName, subjectKind string, number int, title, baseBranch, headBranch, headSHA, method, deliveryID string, c *ghComment, mentionHandle string) []githubEvent {
	ts := c.CreatedAt.UTC()
	if ts.IsZero() {
		ts = c.UpdatedAt.UTC()
	}
	sourceBranch := repo.DefaultBranch
	if headBranch != "" {
		sourceBranch = headBranch
	}
	base := githubEvent{
		ID:             githubEventID(fmt.Sprintf("comment:%s:%d:comment.created", fullName, c.ID)),
		SchemaVersion:  1,
		Source:         "github",
		Type:           "comment.created",
		Repository:     repo.Name,
		FullName:       fullName,
		OccurredAt:     ts,
		DeliveryMethod: method,
		DeliveryID:     deliveryID,
		Actor:          c.User.Login,
		ActorType:      c.User.Type,
		SubjectKind:    subjectKind,
		Number:         number,
		Title:          title,
		Body:           c.Body,
		HTMLURL:        c.HTMLURL,
		BaseBranch:     baseBranch,
		HeadBranch:     headBranch,
		HeadSHA:        headSHA,
		SourceBranch:   sourceBranch,
		DefaultBranch:  repo.DefaultBranch,
		CommentID:      c.ID,
		RawAction:      "created",
	}
	if subjectKind == "pull_request" && number > 0 {
		base.PRNumber = number
	}
	out := []githubEvent{base}
	if containsMentionHandle(c.Body, mentionHandle) {
		mention := base
		mention.Type = "mention.factory"
		mention.ID = githubEventID(fmt.Sprintf("comment:%s:%d:mention.factory", fullName, c.ID))
		out = append(out, mention)
	}
	return out
}

func (s *service) normalizePREvent(repo *repository, fullName, eventType, action, method, deliveryID string, pr *ghPullRequest) githubEvent {
	ts := pr.UpdatedAt.UTC()
	if ts.IsZero() {
		ts = pr.CreatedAt.UTC()
	}
	sourceBranch := pr.Head.Ref
	if sourceBranch == "" {
		sourceBranch = repo.DefaultBranch
	}
	key := fmt.Sprintf("pr:%s:%d:%s:%s", fullName, pr.Number, eventType, pr.Head.SHA)
	if eventType == "pr.review_requested" {
		key = fmt.Sprintf("pr:%s:%d:pr.review_requested:%s", fullName, pr.Number, ts.Format(time.RFC3339))
	}
	return githubEvent{
		ID:             githubEventID(key),
		SchemaVersion:  1,
		Source:         "github",
		Type:           eventType,
		Repository:     repo.Name,
		FullName:       fullName,
		OccurredAt:     ts,
		DeliveryMethod: method,
		DeliveryID:     deliveryID,
		Actor:          pr.User.Login,
		ActorType:      pr.User.Type,
		SubjectKind:    "pull_request",
		Number:         pr.Number,
		PRNumber:       pr.Number,
		Title:          pr.Title,
		Body:           pr.Body,
		HTMLURL:        pr.HTMLURL,
		Labels:         labelNames(pr.Labels),
		BaseBranch:     pr.Base.Ref,
		HeadBranch:     pr.Head.Ref,
		HeadSHA:        pr.Head.SHA,
		SourceBranch:   sourceBranch,
		DefaultBranch:  repo.DefaultBranch,
		Draft:          pr.Draft,
		RawAction:      action,
	}
}

func (s *service) normalizePRMention(repo *repository, fullName, method, deliveryID string, pr *ghPullRequest) githubEvent {
	ev := s.normalizePREvent(repo, fullName, "mention.factory", "mention", method, deliveryID, pr)
	ev.ID = githubEventID(fmt.Sprintf("subject:%s:pull_request:%d:mention.factory", fullName, pr.Number))
	return ev
}
