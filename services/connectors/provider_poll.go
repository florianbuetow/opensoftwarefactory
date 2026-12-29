package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

const providerSyncPrefix = "provider-sync"

const (
	providerEventPush    = "push"
	providerEventOpened  = "change_request.opened"
	providerEventUpdated = "change_request.updated"
)

type providerSyncState struct {
	AzureRevisions        map[string]string `json:"azure_revisions,omitempty"`
	Cursor                time.Time         `json:"cursor"`
	Repository            string            `json:"repository"`
	Provider              string            `json:"provider"`
	LastError             string            `json:"last_error,omitempty"`
	UnrecoverableInterval string            `json:"unrecoverable_interval,omitempty"`
	LastSuccessAt         *time.Time        `json:"last_success_at,omitempty"`
	CursorEventIDs        []string          `json:"cursor_event_ids,omitempty"`
	EventsPublished       int               `json:"events_published"`
}

type polledProviderEvent struct {
	OccurredAt       time.Time `json:"occurred_at"`
	EventID          string    `json:"event_id"`
	Kind             string    `json:"kind"`
	InstanceID       string    `json:"instance_id"`
	Repository       string    `json:"repository"`
	ProviderInstance string    `json:"provider_instance"`
	RemoteID         string    `json:"remote_id"`
	EventType        string    `json:"event_type"`
	SourceBranch     string    `json:"source_branch,omitempty"`
	HeadSHA          string    `json:"head_sha,omitempty"`
	Revision         string    `json:"revision"`
	Title            string    `json:"title,omitempty"`
	Body             string    `json:"body,omitempty"`
	State            string    `json:"state,omitempty"`
	Target           struct {
		Project string `json:"project_or_space,omitempty"`
		ItemID  string `json:"issue_key_or_page_id,omitempty"`
		URL     string `json:"url,omitempty"`
	} `json:"target"`
	Actor struct {
		Name string `json:"name,omitempty"`
	} `json:"actor"`
	PRNumber      int `json:"pr_number,omitempty"`
	SchemaVersion int `json:"schema_version"`
}

func providerSyncObject(name string) string { return providerSyncPrefix + "/" + name + ".json" }

func isExternalProviderKind(kind string) bool {
	switch kind {
	case kindGitLab, kindForgejo, kindGitea, kindBitbucket, kindAzure:
		return true
	}
	return false
}

func providerPollEndpoint(repo *repository, since time.Time) (endpoint, gap string, err error) {
	path, pathErr := (apiPullRequestProvider{kind: repo.Kind}).repoPath(repo)
	switch repo.Kind {
	case kindGitLab:
		return repo.Instance + "/api/v4/projects/" + url.PathEscape(repo.RemoteID) + "/events?sort=asc&per_page=100&after=" + url.QueryEscape(since.Format("2006-01-02")), "GitLab event history is retention-bounded; reconcile the earlier interval", nil
	case kindForgejo, kindGitea:
		if pathErr != nil {
			return "", "", pathErr
		}
		return repo.Instance + "/api/v1/repos/" + path + "/activities/feeds?limit=100&date=" + url.QueryEscape(since.Format("2006-01-02")), "repository activity history is retention-bounded; reconcile the earlier interval", nil
	case kindBitbucket:
		if pathErr != nil {
			return "", "", pathErr
		}
		return providerAPIBase(repo.Kind, repo.Instance) + "/2.0/repositories/" + path + "/pullrequests?state=OPEN&state=MERGED&state=DECLINED&sort=updated_on&pagelen=100", "Bitbucket has no complete event history API; reconcile push and comment gaps", nil
	case kindAzure:
		return repo.Instance + "/" + url.PathEscape(repo.Namespace) + "/_apis/git/repositories/" + url.PathEscape(repo.RemoteID) + "/pullrequests?searchCriteria.status=all&$top=100&api-version=7.1", "Azure Repos has no complete service-hook history API; reconcile push and thread gaps", nil
	}
	return "", "", fmt.Errorf("provider %q has no poll adapter", repo.Kind)
}

func (s *service) collectProviderEvents(ctx context.Context, repo *repository, since time.Time) ([]polledProviderEvent, string, error) {
	provider := apiPullRequestProvider{s: s, kind: repo.Kind}
	endpoint, gap, err := providerPollEndpoint(repo, since)
	if err != nil {
		return nil, "", err
	}
	var rows []map[string]any
	seen := map[string]bool{}
	appendPage := func(page []map[string]any) error {
		for _, row := range page {
			if !polledRowMatchesRemote(repo, row) {
				return errors.New("provider poll returned a different repository identity")
			}
			rows = append(rows, row)
		}
		return nil
	}
	switch repo.Kind {
	case kindGitLab, kindForgejo, kindGitea:
		for endpoint != "" {
			target, safeErr := provider.safeEndpoint(repo, endpoint)
			if safeErr != nil {
				return nil, gap, safeErr
			}
			pageKey := canonicalPageKey(target)
			if seen[pageKey] {
				return nil, gap, errors.New("provider returned a repeated pagination URL")
			}
			seen[pageKey] = true
			var page []map[string]any
			next, callErr := provider.getPage(ctx, repo, endpoint, &page)
			if callErr != nil {
				return nil, gap, callErr
			}
			if appendErr := appendPage(page); appendErr != nil {
				return nil, gap, appendErr
			}
			endpoint = next
		}
	case kindBitbucket:
		for endpoint != "" {
			target, safeErr := provider.safeEndpoint(repo, endpoint)
			if safeErr != nil {
				return nil, gap, safeErr
			}
			pageKey := canonicalPageKey(target)
			if seen[pageKey] {
				return nil, gap, errors.New("provider returned a repeated pagination URL")
			}
			seen[pageKey] = true
			var page struct {
				Next   string           `json:"next"`
				Values []map[string]any `json:"values"`
			}
			headerNext, callErr := provider.getPage(ctx, repo, endpoint, &page)
			if callErr != nil {
				return nil, gap, callErr
			}
			if appendErr := appendPage(page.Values); appendErr != nil {
				return nil, gap, appendErr
			}
			endpoint = page.Next
			if endpoint == "" {
				endpoint = headerNext
			}
		}
	case kindAzure:
		for endpoint != "" {
			target, safeErr := provider.safeEndpoint(repo, endpoint)
			if safeErr != nil {
				return nil, gap, safeErr
			}
			pageKey := canonicalPageKey(target)
			if seen[pageKey] {
				return nil, gap, errors.New("provider returned a repeated pagination URL")
			}
			seen[pageKey] = true
			var page struct {
				Value []map[string]any `json:"value"`
			}
			next, callErr := provider.getPage(ctx, repo, endpoint, &page)
			if callErr != nil {
				return nil, gap, callErr
			}
			if appendErr := appendPage(page.Value); appendErr != nil {
				return nil, gap, appendErr
			}
			endpoint = next
		}
	}
	events := make([]polledProviderEvent, 0, len(rows))
	for _, row := range rows {
		timestamp := valueString(row[providerTimestampField(repo.Kind)])
		if timestamp == "" || valueTime(timestamp).IsZero() {
			return nil, gap, errors.New("provider event has a missing or invalid timestamp")
		}
		event, ok := normalizePolledProviderEvent(repo, row)
		if ok && (repo.Kind == kindAzure || !event.OccurredAt.Before(since)) {
			events = append(events, event)
		}
	}
	// Commit the cursor in chronological order even when the API returns
	// newest first. An interrupted page must never skip an older pending event.
	sort.SliceStable(events, func(i, j int) bool {
		if events[i].OccurredAt.Equal(events[j].OccurredAt) {
			return events[i].EventID < events[j].EventID
		}
		return events[i].OccurredAt.Before(events[j].OccurredAt)
	})
	return events, gap, nil
}

func providerTimestampField(kind string) string {
	switch kind {
	case kindGitLab:
		return "created_at"
	case kindForgejo, kindGitea:
		return "created"
	case kindBitbucket:
		return "updated_on"
	case kindAzure:
		return "creationDate"
	}
	return ""
}

func polledRowMatchesRemote(repo *repository, row map[string]any) bool {
	switch repo.Kind {
	case kindAzure:
		id := nestedString(row, "repository", "id")
		return id == "" || strings.EqualFold(id, repo.RemoteID) || strings.EqualFold(repo.RemoteID, repositorySlug(repo.URL)) && strings.EqualFold(nestedString(row, "repository", "name"), repo.RemoteID)
	case kindGitLab:
		id := valueString(row["project_id"])
		return id == "" || id == repo.RemoteID
	case kindForgejo, kindGitea:
		id := nestedString(row, "repo", "id")
		full := nestedString(row, "repo", "full_name")
		return (id == "" || id == repo.RemoteID) && (full == "" || strings.EqualFold(full, repo.Namespace+"/"+repositorySlug(repo.URL)))
	default:
		return true
	}
}

func repositorySlug(raw string) string {
	parts := strings.Split(strings.TrimSuffix(strings.TrimRight(raw, "/"), ".git"), "/")
	return parts[len(parts)-1]
}

func normalizePolledProviderEvent(repo *repository, row map[string]any) (polledProviderEvent, bool) {
	e := polledProviderEvent{Kind: repo.Kind, InstanceID: repo.Name, Repository: repo.Name, ProviderInstance: repo.Instance, RemoteID: repo.RemoteID, SchemaVersion: 1}
	e.Target.Project = repo.RemoteID
	stable := ""
	switch repo.Kind {
	case kindGitLab:
		stable = valueString(row["id"])
		action, target := strings.ToLower(valueString(row["action_name"])), strings.ToLower(valueString(row["target_type"]))
		e.OccurredAt = valueTime(row["created_at"])
		e.Actor.Name = nestedString(row, "author", "username")
		e.Title, e.Target.ItemID = valueString(row["target_title"]), valueString(row["target_iid"])
		e.SourceBranch, e.HeadSHA, e.PRNumber = nestedString(row, "push_data", "ref"), nestedString(row, "push_data", "commit_to"), valueInt(row["target_iid"])
		switch {
		case strings.Contains(action, "push"):
			e.EventType = providerEventPush
		case strings.Contains(action, "comment"):
			e.EventType = "comment.created"
		case strings.Contains(target, "merge") && strings.Contains(action, "open"):
			e.EventType = providerEventOpened
		case strings.Contains(target, "merge"):
			e.EventType = providerEventUpdated
		}
	case kindForgejo, kindGitea:
		stable = valueString(row["id"])
		action := strings.ToLower(valueString(row["op_type"]))
		e.OccurredAt = valueTime(row["created"])
		e.Actor.Name, e.Title = nestedString(row, "act_user", "user_name"), valueString(row["content"])
		e.SourceBranch, e.HeadSHA, e.PRNumber = valueString(row["ref_name"]), valueString(row["commit_id"]), valueInt(row["issue_number"])
		switch {
		case strings.Contains(action, "push"):
			e.EventType = providerEventPush
		case strings.Contains(action, "comment"):
			e.EventType = "comment.created"
		case strings.Contains(action, "create") && strings.Contains(action, "pull"):
			e.EventType = providerEventOpened
		case strings.Contains(action, "pull"):
			e.EventType = providerEventUpdated
		}
	case kindBitbucket:
		stable = valueString(row["id"])
		e.OccurredAt = valueTime(row["updated_on"])
		e.Actor.Name = nestedString(row, "author", "display_name")
		e.Title, e.Body, e.State = valueString(row["title"]), valueString(row["description"]), valueString(row["state"])
		e.Target.ItemID, e.Target.URL, e.EventType = stable, nestedString(row, "links", "html", "href"), providerEventUpdated
		e.SourceBranch, e.HeadSHA, e.PRNumber = nestedString(row, "source", "branch", "name"), nestedString(row, "source", "commit", "hash"), valueInt(row["id"])
		if valueString(row["created_on"]) == valueString(row["updated_on"]) {
			e.EventType = providerEventOpened
		}
	case kindAzure:
		stable = valueString(row["pullRequestId"])
		e.OccurredAt = valueTime(row["creationDate"])
		if closed := valueTime(row["closedDate"]); closed.After(e.OccurredAt) {
			e.OccurredAt = closed
		}
		e.Actor.Name = nestedString(row, "createdBy", "displayName")
		e.Title, e.Body, e.State = valueString(row["title"]), valueString(row["description"]), valueString(row["status"])
		e.Target.ItemID, e.Target.URL, e.EventType = stable, valueString(row["url"]), providerEventUpdated
		e.SourceBranch, e.HeadSHA, e.PRNumber = strings.TrimPrefix(valueString(row["sourceRefName"]), "refs/heads/"), nestedString(row, "lastMergeSourceCommit", "commitId"), valueInt(row["pullRequestId"])
	}
	if stable == "" || e.EventType == "" || e.OccurredAt.IsZero() {
		return e, false
	}
	// Azure lists mutable snapshots. The creation timestamp stays fixed across
	// source pushes and edits, so it cannot identify the observed revision.
	if repo.Kind == kindAzure {
		snapshot, err := json.Marshal(e)
		if err != nil {
			return e, false
		}
		revision := sha256.Sum256(snapshot)
		stable += "\x00" + hex.EncodeToString(revision[:])
	}
	digest := sha256.Sum256([]byte(repo.Kind + "\x00" + repo.Instance + "\x00" + repo.RemoteID + "\x00" + e.EventType + "\x00" + stable + "\x00" + e.OccurredAt.Format(time.RFC3339Nano)))
	e.EventID = hex.EncodeToString(digest[:])
	e.Revision = e.HeadSHA
	if e.Revision == "" {
		raw, err := json.Marshal(row)
		if err != nil {
			return e, false
		}
		revision := sha256.Sum256(raw)
		e.Revision = hex.EncodeToString(revision[:])
	}
	return e, true
}

func nestedString(value map[string]any, path ...string) string {
	var at any = value
	for _, key := range path {
		object, ok := at.(map[string]any)
		if !ok {
			return ""
		}
		at = object[key]
	}
	return valueString(at)
}

func valueString(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatInt(int64(v), 10)
	case json.Number:
		return v.String()
	}
	return ""
}

func valueInt(value any) int {
	parsed, err := strconv.Atoi(valueString(value))
	if err != nil {
		return 0
	}
	return parsed
}

func valueTime(value any) time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, valueString(value))
	if err != nil {
		return time.Time{}
	}
	return parsed.UTC()
}

func (s *service) publishPolledProviderEvent(ctx context.Context, event *polledProviderEvent) (bool, error) {
	if s.js == nil {
		return false, errors.New("JetStream is not connected")
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return false, err
	}
	subject := "integrations." + event.Kind + "." + strings.ReplaceAll(event.InstanceID, ".", "_") + "." + event.EventType
	ack, err := s.js.Publish(ctx, subject, payload, jetstream.WithMsgID(event.EventID))
	return ack != nil && ack.Duplicate, err
}

// Claim each event identity before publishing. A replay must agree on every
// normalized field even when JetStream has already deduplicated the message.
func (s *service) claimProviderEvent(ctx context.Context, event *polledProviderEvent) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	hash := sha256.Sum256(data)
	digest := hex.EncodeToString(hash[:])
	key := "provider-event-hashes/" + event.EventID + ".json"
	_, err = s.blobs.putConditionalJSON(ctx, key, digest, "", true)
	if !errors.Is(err, errPrecondition) {
		return err
	}
	var recorded string
	if err := s.blobs.getJSON(ctx, key, &recorded); err != nil {
		return err
	}
	if recorded != digest {
		return fmt.Errorf("provider event %q conflicts with its previously recorded payload", event.EventID)
	}
	return nil
}

func (s *service) pollProviderRepo(ctx context.Context, repo *repository, lookback time.Duration) (providerSyncState, error) {
	state := providerSyncState{Repository: repo.Name, Provider: repo.Kind}
	if err := s.blobs.getJSON(ctx, providerSyncObject(repo.Name), &state); err != nil && !errors.Is(err, errNotFound) {
		return state, err
	}
	since := state.Cursor
	if since.IsZero() {
		since = s.now().Add(-s.cfg.githubSyncLookback)
	}
	if lookback > 0 {
		since = s.now().Add(-lookback)
	}
	events, gap, err := s.collectProviderEvents(ctx, repo, since)
	if err != nil {
		state.LastError = err.Error()
		if saveErr := s.blobs.putJSON(ctx, providerSyncObject(repo.Name), state, "connectors", ""); saveErr != nil {
			return state, errors.Join(err, saveErr)
		}
		return state, err
	}
	cursorIDs := map[string]bool{}
	for _, id := range state.CursorEventIDs {
		cursorIDs[id] = true
	}
	if repo.Kind == kindAzure && state.AzureRevisions == nil {
		state.AzureRevisions = make(map[string]string)
	}
	for i := range events {
		if repo.Kind == kindAzure {
			item := events[i].Target.ItemID
			previous, known := state.AzureRevisions[item]
			if previous == events[i].EventID {
				continue
			}
			// Baseline older snapshots without replaying historical work. A later
			// change must be delivered even if the PR predates the global cursor.
			if !known && events[i].OccurredAt.Before(since) {
				state.AzureRevisions[item] = events[i].EventID
				continue
			}
		}
		if claimErr := s.claimProviderEvent(ctx, &events[i]); claimErr != nil {
			state.LastError = claimErr.Error()
			return state, errors.Join(claimErr, s.blobs.putJSON(ctx, providerSyncObject(repo.Name), state, "connectors", ""))
		}
		if events[i].OccurredAt.Equal(state.Cursor) && cursorIDs[events[i].EventID] {
			continue
		}
		duplicate, deliveryErr := s.publishPolledProviderEvent(ctx, &events[i])
		if deliveryErr != nil {
			state.LastError = deliveryErr.Error()
			if saveErr := s.blobs.putJSON(ctx, providerSyncObject(repo.Name), state, "connectors", ""); saveErr != nil {
				return state, errors.Join(deliveryErr, saveErr)
			}
			return state, deliveryErr
		}
		if repo.Kind == kindAzure {
			state.AzureRevisions[events[i].Target.ItemID] = events[i].EventID
		}
		if !duplicate {
			state.EventsPublished++
		}
		if events[i].OccurredAt.After(state.Cursor) {
			state.Cursor = events[i].OccurredAt
			state.CursorEventIDs = []string{events[i].EventID}
			cursorIDs = map[string]bool{events[i].EventID: true}
		} else if events[i].OccurredAt.Equal(state.Cursor) && !cursorIDs[events[i].EventID] {
			state.CursorEventIDs = append(state.CursorEventIDs, events[i].EventID)
			cursorIDs[events[i].EventID] = true
		}
	}
	now := s.now().UTC()
	state.LastSuccessAt, state.LastError, state.UnrecoverableInterval = &now, "", gap
	if saveErr := s.blobs.putJSON(ctx, providerSyncObject(repo.Name), state, "connectors", ""); saveErr != nil {
		return state, saveErr
	}
	return state, nil
}

func (s *service) getRepositorySync(w http.ResponseWriter, r *http.Request) {
	repo, err := s.loadRepository(r.Context(), r.PathValue("name"))
	if err != nil || repo.Kind == kindGitHub {
		s.getGitHubRepoSync(w, r)
		return
	}
	if !isExternalProviderKind(repo.Kind) {
		s.fail(w, 409, errors.New("this repository has no provider event source"))
		return
	}
	var state providerSyncState
	if err = s.blobs.getJSON(r.Context(), providerSyncObject(repo.Name), &state); errors.Is(err, errNotFound) {
		writeJSON(w, 200, providerSyncState{Repository: repo.Name, Provider: repo.Kind})
		return
	}
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	writeJSON(w, 200, state)
}

func (s *service) syncRepositoryNow(w http.ResponseWriter, r *http.Request) {
	repo, err := s.loadRepository(r.Context(), r.PathValue("name"))
	if err != nil || repo.Kind == kindGitHub {
		s.syncGitHubRepoNow(w, r)
		return
	}
	if !isExternalProviderKind(repo.Kind) {
		s.fail(w, 409, errors.New("this repository has no provider event source"))
		return
	}
	var in struct {
		LookbackSeconds int `json:"lookback_seconds"`
	}
	if err = s.readJSON(w, r, &in); err != nil {
		s.fail(w, 400, err)
		return
	}
	state, err := s.pollProviderRepo(r.Context(), &repo, time.Duration(in.LookbackSeconds)*time.Second)
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	writeJSON(w, 200, state)
}
