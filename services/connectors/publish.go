package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	awaitingApproval = "Recorded. A person must approve before this is published."

	// The kinds of a publish request.
	publishPush        = "push"
	publishPullRequest = "pull_request"

	// The states of a publish request.
	requestPending  = "pending"
	requestApproved = "approved"
	requestRejected = "rejected"
	requestDone     = "done"
	requestMerged   = "merged"
)

// publishRequest is a push or a pull request that waits for a person's approval.
type publishRequest struct {
	Created    time.Time  `json:"created"`
	Decided    *time.Time `json:"decided,omitempty"`
	Result     string     `json:"result"`
	Comment    string     `json:"comment,omitempty"`
	Kind       string     `json:"kind"`
	Run        string     `json:"run"`
	Agent      string     `json:"agent"`
	Body       string     `json:"body"`
	Title      string     `json:"title"`
	State      string     `json:"state"`
	DecidedBy  string     `json:"decided_by,omitempty"`
	URL        string     `json:"url,omitempty"`
	Repository string     `json:"repository"`
	WorkBranch string     `json:"work_branch"`
	Revision   string     `json:"revision"`
	Checkout   string     `json:"checkout"`
	N          int        `json:"n"`
	Number     int        `json:"number,omitempty"`
}

type pullRequestComment struct {
	Body    string    `json:"body"`
	Created time.Time `json:"created"`
	Agent   string    `json:"agent"`
}

// pullRequest is the pull request of a dev pod as the pod's record keeps it.
type pullRequest struct {
	Kind           string               `json:"kind"`   // plain | github
	Object         string               `json:"object"` // blob of the newest record
	Run            string               `json:"run"`
	Title          string               `json:"title"`
	Body           string               `json:"body"`
	URL            string               `json:"url,omitempty"`
	Created        time.Time            `json:"created"`
	CreatedByAgent string               `json:"created_by_agent"`
	Comments       []pullRequestComment `json:"comments,omitempty"`
	Number         int                  `json:"number,omitempty"`
}

// pullRequestRecord is runs/<run id>/pull-request.json. The fields kind, dev_pod, url, updated,
// comments and number go beyond the contract.
type pullRequestRecord struct {
	Repository     string               `json:"repository"`
	SourceBranch   string               `json:"source_branch"`
	WorkBranch     string               `json:"work_branch"`
	Title          string               `json:"title"`
	Body           string               `json:"body"`
	Commits        []commit             `json:"commits"`
	Patch          string               `json:"patch,omitempty"`
	Created        time.Time            `json:"created"`
	CreatedByAgent string               `json:"created_by_agent"`
	Kind           string               `json:"kind"`
	DevPod         string               `json:"dev_pod"`
	URL            string               `json:"url,omitempty"`
	Updated        time.Time            `json:"updated"`
	Comments       []pullRequestComment `json:"comments,omitempty"`
	Pushed         bool                 `json:"pushed"`
	Number         int                  `json:"number,omitempty"`
}

// pullRequestProvider is what differs between Git hosts. The record in the blob store is
// kept for every kind by the service itself.
type pullRequestProvider interface {
	// open creates the pull request at the host and returns its number and address.
	open(ctx context.Context, p *devPod, repo *repository, title, body string) (number int, address string, err error)
	// edit changes title and body at the host.
	edit(ctx context.Context, repo *repository, pr *pullRequest) error
	// read returns what the host knows about the pull request, or nil.
	read(ctx context.Context, repo *repository, pr *pullRequest) (map[string]any, error)
	// comment adds a comment at the host.
	comment(ctx context.Context, repo *repository, pr *pullRequest, body string) error
}

type unresolvedPublishError struct{ err error }

func (e unresolvedPublishError) Error() string {
	return "publication outcome is unresolved: " + e.err.Error()
}
func (e unresolvedPublishError) Unwrap() error { return e.err }

func (s *service) provider(repo *repository) pullRequestProvider {
	switch repo.Kind {
	case kindGitHub:
		return githubProvider{s}
	case kindGitLab, kindForgejo, kindGitea, kindBitbucket, kindAzure:
		return apiPullRequestProvider{s: s, kind: repo.Kind}
	}
	if s.gitHostURL != "" && strings.HasPrefix(repo.URL, s.gitHostURL+"/") {
		return gitHostProvider{s}
	}
	return plainProvider{}
}

// gitHostProvider manages pull requests on the built-in git-host service over its JSON API.
type gitHostProvider struct{ s *service }

func (g gitHostProvider) repoFile(repo *repository) (string, error) {
	rel := strings.TrimPrefix(repo.URL, g.s.gitHostURL+"/")
	if rel == "" || strings.Contains(rel, "/") || strings.Contains(rel, "..") || !strings.HasSuffix(rel, ".git") {
		return "", fmt.Errorf("unsupported git-host repository URL %q", repo.URL)
	}
	return rel, nil
}

func (g gitHostProvider) call(ctx context.Context, method, path string, in, out any) (err error) {
	baseURL, err := url.Parse(g.s.gitHostURL)
	if err != nil {
		return err
	}
	var body io.Reader = http.NoBody
	if in != nil {
		encoded, marshalErr := json.Marshal(in)
		if marshalErr != nil {
			return marshalErr
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL.String(), body)
	if err != nil {
		return err
	}
	req.URL.Path = strings.TrimRight(baseURL.Path, "/") + path
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.s.http.Do(req)
	if err != nil {
		return errors.New("git-host is not reachable")
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, g.s.cfg.gitHostMaxResponseBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var failure struct {
			Error string `json:"error"`
		}
		if unmarshalErr := json.Unmarshal(data, &failure); unmarshalErr == nil && failure.Error != "" {
			return fmt.Errorf("git-host answered %s: %s", resp.Status, failure.Error)
		} else if unmarshalErr != nil {
			if body := strings.TrimSpace(string(data)); body != "" {
				return fmt.Errorf("git-host answered %s: %s", resp.Status, body)
			}
		}
		return fmt.Errorf("git-host answered %s", resp.Status)
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

type gitHostPull struct {
	Title  string `json:"title"`
	Body   string `json:"body"`
	State  string `json:"state"`
	Number int    `json:"number"`
}

func (g gitHostProvider) open(ctx context.Context, p *devPod, repo *repository, title, body string) (number int, address string, err error) {
	file, err := g.repoFile(repo)
	if err != nil {
		return 0, "", err
	}
	var pull gitHostPull
	err = g.call(ctx, http.MethodPost, "/api/repos/"+url.PathEscape(file)+"/pulls", map[string]any{
		"title": title, "body": body, "head": p.WorkBranch, "base": p.SourceBranch, "created_by": p.Author,
	}, &pull)
	if err != nil {
		return 0, "", err
	}
	return pull.Number, fmt.Sprintf("/git/browse/%s?view=pull&pr=%d", file, pull.Number), nil
}

func (g gitHostProvider) edit(ctx context.Context, repo *repository, pr *pullRequest) error {
	file, err := g.repoFile(repo)
	if err != nil {
		return err
	}
	return g.call(ctx, http.MethodPatch, "/api/repos/"+url.PathEscape(file)+"/pulls/"+strconv.Itoa(pr.Number), map[string]any{
		"title": pr.Title, "body": pr.Body,
	}, nil)
}

func (g gitHostProvider) read(ctx context.Context, repo *repository, pr *pullRequest) (map[string]any, error) {
	file, err := g.repoFile(repo)
	if err != nil {
		return nil, err
	}
	var pull gitHostPull
	if err := g.call(ctx, http.MethodGet, "/api/repos/"+url.PathEscape(file)+"/pulls/"+strconv.Itoa(pr.Number), nil, &pull); err != nil {
		return nil, err
	}
	return map[string]any{
		"number": pull.Number,
		"url":    fmt.Sprintf("/git/browse/%s?view=pull&pr=%d", file, pull.Number),
		"state":  pull.State,
		"merged": pull.State == "merged",
		"title":  pull.Title,
		"body":   pull.Body,
	}, nil
}

func (g gitHostProvider) comment(ctx context.Context, repo *repository, pr *pullRequest, body string) error {
	file, err := g.repoFile(repo)
	if err != nil {
		return err
	}
	return g.call(ctx, http.MethodPost, "/api/repos/"+url.PathEscape(file)+"/pulls/"+strconv.Itoa(pr.Number)+"/comments", map[string]any{
		"body": body,
	}, nil)
}

// plainProvider is a Git host without pull requests: the record and its patch are all there is.
type plainProvider struct{}

func (plainProvider) open(context.Context, *devPod, *repository, string, string) (number int, address string, err error) {
	return 0, "", nil
}
func (plainProvider) edit(context.Context, *repository, *pullRequest) error { return nil }
func (plainProvider) read(context.Context, *repository, *pullRequest) (map[string]any, error) {
	return nil, nil
}

func (plainProvider) comment(context.Context, *repository, *pullRequest, string) error { return nil }

func (s *service) repoToken(ctx context.Context, repo *repository) (string, error) {
	if repo == nil {
		return "", nil
	}
	if repo.GitHubInstallationID != nil {
		if s.githubApp == nil {
			return "", fmt.Errorf("the repository %s uses a GitHub App installation, but GitHub App is not configured", repo.Name)
		}
		return s.githubApp.installationToken(ctx, *repo.GitHubInstallationID)
	}
	if repo.Credential == credentialNone {
		return "", nil
	}
	secret, err := s.kube.Secret(ctx, credentialSecret(repo.Name))
	if err != nil || secret["token"] == "" {
		return "", fmt.Errorf("the repository %s has no token for GitHub", repo.Name)
	}
	return secret["token"], nil
}

// githubProvider calls the GitHub REST API with the repository's token or App installation token.
type githubProvider struct{ s *service }

func (g githubProvider) call(ctx context.Context, repo *repository, method, path string, in, out any) (err error) {
	owner, name, err := githubRepository(repo.URL)
	if err != nil {
		return err
	}
	token, err := g.s.repoToken(ctx, repo)
	if err != nil {
		return err
	}
	if token == "" {
		return fmt.Errorf("the repository %s has no token for GitHub", repo.Name)
	}
	var body io.Reader
	if in != nil {
		encoded, marshalErr := json.Marshal(in)
		if marshalErr != nil {
			return marshalErr
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.s.githubAPI+"/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(name)+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", githubMediaType)
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := noRedirectClient(g.s.http).Do(req)
	if err != nil {
		return errors.New("GitHub is not reachable")
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, g.s.cfg.githubMaxAPIResponseBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var failure struct {
			Message string `json:"message"`
		}
		var msg string
		if unmarshalErr := json.Unmarshal(data, &failure); unmarshalErr == nil {
			msg = scrubSecret(failure.Message, token)
		} else {
			msg = scrubSecret(strings.TrimSpace(string(data)), token)
		}
		return fmt.Errorf("GitHub answered %s: %s", resp.Status, msg)
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

type githubPull struct {
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	Number  int    `json:"number"`
	Merged  bool   `json:"merged"`
}

func (g githubProvider) open(ctx context.Context, p *devPod, repo *repository, title, body string) (number int, address string, err error) {
	var pull githubPull
	err = g.call(ctx, repo, http.MethodPost, "/pulls", map[string]any{"title": title, "body": body, "head": p.WorkBranch, "base": p.SourceBranch}, &pull)
	return pull.Number, pull.HTMLURL, err
}

func (g githubProvider) edit(ctx context.Context, repo *repository, pr *pullRequest) error {
	return g.call(ctx, repo, http.MethodPatch, "/pulls/"+strconv.Itoa(pr.Number), map[string]any{"title": pr.Title, "body": pr.Body}, nil)
}

func (g githubProvider) read(ctx context.Context, repo *repository, pr *pullRequest) (map[string]any, error) {
	var pull githubPull
	if err := g.call(ctx, repo, http.MethodGet, "/pulls/"+strconv.Itoa(pr.Number), nil, &pull); err != nil {
		return nil, err
	}
	return map[string]any{"number": pull.Number, "url": pull.HTMLURL, "state": pull.State, "merged": pull.Merged, "title": pull.Title, "body": pull.Body}, nil
}

func (g githubProvider) comment(ctx context.Context, repo *repository, pr *pullRequest, body string) error {
	return g.call(ctx, repo, http.MethodPost, "/issues/"+strconv.Itoa(pr.Number)+"/comments", map[string]any{"body": body}, nil)
}

// gitTool handles the tools that publish the work.
func (s *service) gitTool(ctx context.Context, p *devPod, in *toolInput) (any, error) {
	if p.Repository == "" {
		return nil, fmt.Errorf("refused: %s requires a Git repository, and this dev pod has none", in.Tool)
	}
	stored, err := s.loadRepository(ctx, p.Repository)
	if err != nil {
		return nil, fmt.Errorf("%s failed: the repository %q of this dev pod could not be read (%v). Try again; if it keeps failing, call report_blocked with the reason", in.Tool, p.Repository, err)
	}
	repo := &stored
	const noPullRequest = "refused: this dev pod has no pull request yet. Call create_pull_request with a title and a body first. If you did that already and were told a person must approve, the pull request is created after the approval; call create_pull_request again to change its title or body"
	switch in.Tool {
	case "push_branch":
		if p.ReadOnly {
			return nil, errors.New("refused: this dev pod is read-only, so branches cannot be pushed")
		}
		err = pushAllowed(repo)
		if err != nil {
			return nil, err
		}
		if repo.ApprovePublish {
			return s.requestPublish(ctx, p, in, publishPush, "", "")
		}
		return s.push(ctx, p, repo)
	case "create_pull_request":
		if p.ReadOnly {
			return nil, errors.New("refused: this dev pod is read-only, so pull requests cannot be opened. Use get_pull_request or comment_on_pull_request instead")
		}
		rawTitle, titleErr := in.text("title")
		if titleErr != nil {
			return nil, titleErr
		}
		title := strings.TrimSpace(rawTitle)
		body, bodyErr := in.text("body")
		if bodyErr != nil {
			return nil, bodyErr
		}
		if title == "" {
			return nil, errors.New("refused: create_pull_request needs a title. Pass a short title that says what the change does, and the description as body")
		}
		if p.PullRequest != nil {
			return nil, errors.New("refused: this dev pod already has a pull request. Call update_pull_request to change its title or body, or get_pull_request to read it")
		}
		if repo.Kind != kindPlain {
			err = pushAllowed(repo)
			if err != nil {
				return nil, err
			}
		}
		if repo.ApprovePublish {
			return s.requestPublish(ctx, p, in, publishPullRequest, title, body)
		}
		return s.createPullRequest(ctx, p, repo, in.Run, in.Agent, title, body)
	case "update_pull_request":
		if p.ReadOnly {
			return nil, errors.New("refused: this dev pod is read-only, so pull requests cannot be edited")
		}
		if p.PullRequest == nil {
			return nil, errors.New(noPullRequest)
		}
		if !in.has("title") && !in.has("body") {
			return nil, errors.New("refused: update_pull_request needs a new title, a new body, or both")
		}
		pr := *p.PullRequest
		if in.has("title") {
			title, titleErr := in.text("title")
			if titleErr != nil {
				return nil, titleErr
			}
			if trimmed := strings.TrimSpace(title); trimmed != "" {
				pr.Title = trimmed
			}
		}
		if in.has("body") {
			body, bodyErr := in.text("body")
			if bodyErr != nil {
				return nil, bodyErr
			}
			pr.Body = body
		}
		if err = s.provider(repo).edit(ctx, repo, &pr); err != nil {
			return nil, fmt.Errorf("update_pull_request failed: %v", err)
		}
		return s.storePullRequest(ctx, p, repo, in.Run, &pr)
	case "comment_on_pull_request":
		if p.PullRequest == nil {
			return nil, errors.New(noPullRequest)
		}
		rawBody, err := in.text("body")
		if err != nil {
			return nil, err
		}
		body := strings.TrimSpace(rawBody)
		if body == "" {
			return nil, errors.New("refused: comment_on_pull_request needs a body: the text of the comment")
		}
		pr := *p.PullRequest
		if err = s.provider(repo).comment(ctx, repo, &pr, body); err != nil {
			failure := fmt.Errorf("comment_on_pull_request failed: %w", err)
			if strings.Contains(err.Error(), " answered 4") {
				return nil, failure
			}
			return nil, unresolvedPublishError{fmt.Errorf("comment may have been stored by %s before its result was lost: %w", repo.Kind, err)}
		}
		pr.Comments = append(pr.Comments, pullRequestComment{Body: body, Agent: in.Agent, Created: s.now()})
		return s.storePullRequest(ctx, p, repo, in.Run, &pr)
	default: // get_pull_request
		if p.PullRequest == nil {
			return nil, errors.New(noPullRequest)
		}
		pr := *p.PullRequest
		answer := map[string]any{
			"pull_request": pr.Object, "title": pr.Title, "body": pr.Body, "source_branch": p.SourceBranch,
			"work_branch": p.WorkBranch, "pushed": p.Pushed, "created": pr.Created, "comments": orEmpty(pr.Comments),
		}
		remote, err := s.provider(repo).read(ctx, repo, &pr)
		if err != nil {
			return nil, fmt.Errorf("get_pull_request failed: %v", err)
		}
		for key, value := range remote {
			answer[key] = value
		}
		return answer, nil
	}
}

// pushAllowed refuses a push the repository's credential cannot make. A plain repository
// without a credential is tried, because a host may accept pushes from anyone.
func pushAllowed(repo *repository) error {
	if repo.Credential == credentialReadWrite || (repo.Credential == credentialNone && repo.Kind == kindPlain) {
		return nil
	}
	why := "has no credential"
	if repo.Credential == credentialRead {
		why = "has a credential that may only read"
	}
	instead := "Your commits stay in the dev pod. Call create_pull_request to hand them over as a patch instead."
	if repo.Kind == kindGitHub {
		instead = "Your commits stay in the dev pod. Call report_blocked and say that the repository needs a credential that may write."
	}
	return fmt.Errorf("refused: the branch cannot be published, because the repository %q %s. %s", repo.Name, why, instead)
}

// push makes git-helper push the work branch.
func (s *service) push(ctx context.Context, p *devPod, repo *repository) (any, error) {
	changes, changesErr := s.helper(ctx, p.ID, "/patch", map[string]any{"base": p.base(), "checkout": p.Checkout})
	if changesErr != nil {
		return nil, fmt.Errorf("push_branch failed: reading the exact local revision: %w", changesErr)
	}
	if len(changes.Commits) == 0 {
		return nil, errors.New("refused: the work branch has no local commit to push")
	}
	expectedCommit := changes.Commits[len(changes.Commits)-1].Hash
	req := map[string]any{"branch": p.WorkBranch, "url": repo.URL, "checkout": p.Checkout}
	var opToken string
	if repo.GitHubInstallationID != nil {
		var tokErr error
		opToken, tokErr = s.repoToken(ctx, repo)
		if tokErr != nil {
			return nil, fmt.Errorf("push_branch failed: %w", tokErr)
		}
		req["token"] = opToken
	}
	out, err := s.helper(ctx, p.ID, "/push", req)
	if err != nil {
		hint := ""
		if repo.Credential == credentialNone {
			hint = " The repository has no credential that may write; your commits stay in the dev pod, and create_pull_request can still hand them over as a patch."
		}
		failure := fmt.Errorf("push_branch failed: the branch %q was not pushed to %s.%s Git said: %s", p.WorkBranch, repo.URL, hint, scrubSecret(err.Error(), opToken))
		if strings.Contains(err.Error(), "does not answer") || strings.Contains(err.Error(), "context deadline") || strings.Contains(err.Error(), "context canceled") {
			return nil, unresolvedPublishError{failure}
		}
		return nil, failure
	}
	if out.Commit == "" || !strings.EqualFold(out.Commit, expectedCommit) {
		return nil, unresolvedPublishError{fmt.Errorf("push_branch reported remote commit %q, expected exact local commit %q", out.Commit, expectedCommit)}
	}
	pushed, err := s.change(ctx, p.ID, func(stored *devPod) error {
		return updateCheckoutState(stored, p.Checkout, func(checkout *podCheckout) { checkout.Pushed = true })
	})
	if err != nil {
		return nil, err
	}
	selected, selectErr := selectPodCheckout(&pushed, p.Checkout)
	if selectErr != nil {
		return nil, selectErr
	}
	if selected.PullRequest != nil {
		// The record says whether the branch was pushed.
		if _, err = s.storePullRequest(ctx, &selected, repo, selected.PullRequest.Run, selected.PullRequest); err != nil {
			s.log.Warn("updating the pull request record after a push", "pod", pushed.ID, "error", err)
		}
	}
	return map[string]any{"pushed": true, "branch": selected.WorkBranch, "repository": repo.Name, "commit": out.Commit, "output": out.Output}, nil
}

func (s *service) createPullRequest(ctx context.Context, p *devPod, repo *repository, run, agent, title, body string) (any, error) {
	changes, err := s.helper(ctx, p.ID, "/patch", map[string]any{"base": p.base(), "checkout": p.Checkout})
	if err != nil {
		return nil, fmt.Errorf("create_pull_request failed: the commits of the work branch could not be read: %v", err)
	}
	if len(changes.Commits) == 0 {
		return nil, errors.New("refused: the work branch has no commits yet, so there is nothing to put into a pull request. Commit your changes first (git add, then git commit), then call create_pull_request again")
	}
	if repo.Kind != kindPlain && !p.Pushed {
		return nil, fmt.Errorf("refused: the work branch is not on %s yet. Call push_branch first, then create_pull_request again", repo.Kind)
	}
	number, address, err := s.provider(repo).open(ctx, p, repo, title, body)
	if err != nil {
		failure := fmt.Errorf("create_pull_request failed: %w", err)
		if strings.Contains(err.Error(), " answered 4") {
			return nil, failure
		}
		return nil, unresolvedPublishError{fmt.Errorf("create_pull_request may have reached %s before its result was lost: %w", repo.Kind, err)}
	}
	pr := pullRequest{Kind: repo.Kind, Run: run, Title: title, Body: body, Number: number, URL: address, Created: s.now(), CreatedByAgent: agent}
	return s.storePullRequest(ctx, p, repo, run, &pr)
}

// storePullRequest writes the record, and for a plain repository the patch, to the run's
// folder in the blob store and keeps the pull request in the pod's record. The pull request
// it is given stays as it is; the pod's record gets a copy.
func (s *service) storePullRequest(ctx context.Context, p *devPod, repo *repository, run string, given *pullRequest) (any, error) {
	if !segment.MatchString(run) {
		return nil, fmt.Errorf("the run ID %q cannot name a folder in the blob store", run)
	}
	changes, err := s.helper(ctx, p.ID, "/patch", map[string]any{"base": p.base(), "checkout": p.Checkout})
	if err != nil {
		return nil, fmt.Errorf("the commits of the work branch could not be read: %v", err)
	}
	pr := *given
	target := p.ID + "-" + p.Checkout
	pr.Run, pr.Object = run, "runs/"+run+"/pull-request.json"
	if p.Checkout != "" && p.Checkout != checkoutDefault {
		pr.Object = "runs/" + run + "/pull-requests/" + target + ".json"
	}
	record := pullRequestRecord{
		Repository: p.Repository, SourceBranch: p.SourceBranch, WorkBranch: p.WorkBranch, Title: pr.Title, Body: pr.Body,
		Commits: orEmpty(changes.Commits), Pushed: p.Pushed, Created: pr.Created, CreatedByAgent: pr.CreatedByAgent, Kind: pr.Kind, DevPod: p.ID,
		Number: pr.Number, URL: pr.URL, Updated: s.now(), Comments: pr.Comments,
	}
	if repo.Kind == kindPlain {
		// The patch is the one piece of repository content that may be stored: it is how the
		// work leaves a repository without pull requests.
		record.Patch = "runs/" + run + "/pull-request.patch"
		if p.Checkout != "" && p.Checkout != checkoutDefault {
			record.Patch = "runs/" + run + "/pull-requests/" + target + ".patch"
		}
		err = s.blobs.put(ctx, record.Patch, []byte(changes.Patch), "text/x-patch", pr.CreatedByAgent, run)
		if err != nil {
			return nil, err
		}
	}
	err = s.blobs.putJSON(ctx, pr.Object, record, pr.CreatedByAgent, run)
	if err != nil {
		return nil, err
	}
	if _, err = s.change(ctx, p.ID, func(stored *devPod) error {
		return updateCheckoutState(stored, p.Checkout, func(checkout *podCheckout) { checkout.PullRequest = &pr })
	}); err != nil {
		return nil, err
	}
	answer := map[string]any{"pull_request": pr.Object, "title": pr.Title, "commits": len(record.Commits), "pushed": record.Pushed}
	if record.Patch != "" {
		answer["patch"] = record.Patch
	}
	if pr.URL != "" {
		answer["url"], answer["number"] = pr.URL, pr.Number
	}
	return answer, nil
}

// requestPublish records what the agent wants published. Asking again for the same thing
// changes the waiting request instead of adding one.
func (s *service) requestPublish(ctx context.Context, p *devPod, in *toolInput, kind, title, body string) (any, error) {
	revision, err := s.publishRevision(ctx, p)
	if err != nil {
		return nil, err
	}
	repository, workBranch, checkout := p.Repository, p.WorkBranch, p.Checkout
	_, err = s.change(ctx, p.ID, func(p *devPod) error {
		if kind == publishPullRequest {
			for i := range p.PublishRequests {
				rejected := &p.PublishRequests[i]
				if rejected.Kind == publishPush && rejected.State == requestRejected &&
					rejected.Repository == repository && rejected.WorkBranch == workBranch && rejected.Checkout == checkout && rejected.Revision == revision {
					return statusError(409, "the push of this reviewed revision was rejected; a pull request cannot publish the same change")
				}
			}
		}
		for i := range p.PublishRequests {
			if req := &p.PublishRequests[i]; req.Kind == kind && req.Run == in.Run && req.State == requestPending &&
				req.Repository == repository && req.WorkBranch == workBranch && req.Checkout == checkout && req.Revision == revision {
				if req.Title != title || req.Body != body {
					return statusError(409, "publish request %d is frozen for review; changed content needs a new revision", req.N)
				}
				return nil
			}
		}
		p.PublishRequests = append(p.PublishRequests, publishRequest{
			N: len(p.PublishRequests) + 1, Kind: kind, Title: title, Body: body,
			State: requestPending, Run: in.Run, Agent: in.Agent, Created: s.now(),
			Repository: repository, WorkBranch: workBranch, Revision: revision, Checkout: checkout,
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("the request could not be recorded: %v. Call %s again", err, in.Tool)
	}
	return awaitingApproval, nil
}

func (s *service) publishRevision(ctx context.Context, p *devPod) (string, error) {
	changes, err := s.helper(ctx, p.ID, "/patch", map[string]any{"base": p.base(), "checkout": p.Checkout})
	if err != nil {
		return "", fmt.Errorf("publication refused: the reviewed revision could not be read: %w", err)
	}
	if len(changes.Commits) == 0 {
		return "", errors.New("refused: the work branch has no commits yet, so there is no revision to review. Commit the changes before requesting publication")
	}
	stored, err := s.loadRepository(ctx, p.Repository)
	if err != nil {
		return "", fmt.Errorf("publication refused: repository %q could not be read: %w", p.Repository, err)
	}
	hash := sha256.New()
	identity := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00", p.Repository, stored.Kind, stored.Instance, stored.RemoteID, stored.URL, p.WorkBranch, p.Checkout, changes.Patch)
	if _, writeErr := hash.Write([]byte(identity)); writeErr != nil {
		return "", fmt.Errorf("hashing publication identity: %w", writeErr)
	}
	for _, commit := range changes.Commits {
		if _, writeErr := fmt.Fprintf(hash, "%s\x00%s\x00%s\x00", commit.Hash, commit.Subject, commit.Author); writeErr != nil {
			return "", fmt.Errorf("hashing publication commit: %w", writeErr)
		}
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func (s *service) listPublishRequests(w http.ResponseWriter, r *http.Request) {
	p, ok := s.pod(r.PathValue("id"))
	if !ok {
		s.fail(w, 404, errors.New("this dev pod does not exist"))
		return
	}
	run := r.URL.Query().Get("run")
	requests := []publishRequest{}
	for i := range p.PublishRequests {
		if req := &p.PublishRequests[i]; run == "" || req.Run == run {
			requests = append(requests, *req)
		}
	}
	writeJSON(w, 200, requests)
}

// decidePublishRequest records a person's decision and, on approval, publishes. A request
// whose publishing failed stays approved with the failure as its result and can be decided
// again.
func (s *service) decidePublishRequest(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Decision  string `json:"decision"`
		Comment   string `json:"comment"`
		DecidedBy string `json:"decided_by"`
		Revision  string `json:"revision"`
		Checkout  string `json:"checkout"`
	}
	if err := s.readJSON(w, r, &in); err != nil {
		s.fail(w, 400, err)
		return
	}
	var approve bool
	switch strings.ToLower(strings.TrimSpace(in.Decision)) {
	case "approve", "approved":
		approve = true
	case "reject", "rejected":
	default:
		s.fail(w, 400, errors.New(`decision must be "approve" or "reject"`))
		return
	}
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil {
		s.fail(w, 400, errors.New("publish request number must be an integer"))
		return
	}
	id := r.PathValue("id")
	operation := fmt.Sprintf("publish-decision:%d", n)
	if mutationErr := s.beginMutation(r.Context(), id, operation); mutationErr != nil {
		s.fail(w, 409, mutationErr)
		return
	}
	keepMutation := false
	defer func() {
		if !keepMutation {
			s.endMutation(r.Context(), id, operation)
		}
	}()
	var req publishRequest
	set := func(update func(*publishRequest)) (devPod, error) {
		return s.change(r.Context(), id, func(p *devPod) error {
			for i := range p.PublishRequests {
				if p.PublishRequests[i].N == n {
					update(&p.PublishRequests[i])
					req = p.PublishRequests[i]
					return nil
				}
			}
			return statusError(404, "dev pod %s has no publish request %d", id, n)
		})
	}
	if _, setErr := set(func(*publishRequest) {}); setErr != nil {
		s.fail(w, 502, setErr)
		return
	}
	if in.Revision != "" && in.Revision != req.Revision {
		s.fail(w, 409, errors.New("the decision revision does not match the frozen publish request"))
		return
	}
	if in.Checkout != "" && in.Checkout != req.Checkout {
		s.fail(w, 409, errors.New("the decision checkout does not match the frozen publish request"))
		return
	}
	if req.Checkout != "" && req.Checkout != checkoutDefault && in.Checkout == "" {
		s.fail(w, 400, errors.New("checkout is required for a multi-checkout publish decision"))
		return
	}
	if (req.State == requestDone && approve) || (req.State == requestRejected && !approve) {
		writeJSON(w, 200, req)
		return
	}
	if req.State != requestPending && req.State != requestApproved {
		s.fail(w, 409, fmt.Errorf("publish request %d is already %s", n, req.State))
		return
	}
	now := s.now()
	if !approve {
		if _, setErr := set(func(q *publishRequest) {
			q.State, q.Comment, q.DecidedBy, q.Decided, q.Result = requestRejected, in.Comment, in.DecidedBy, &now, "Rejected."
		}); setErr != nil {
			s.fail(w, 502, setErr)
			return
		}
		writeJSON(w, 200, req)
		return
	}
	p, ok := s.pod(id)
	if !ok {
		s.fail(w, 404, errors.New("this dev pod does not exist"))
		return
	}
	selected, selectErr := selectPodCheckout(&p, req.Checkout)
	if selectErr != nil {
		s.fail(w, 409, selectErr)
		return
	}
	p = selected
	if req.Repository != p.Repository || req.WorkBranch != p.WorkBranch || req.Checkout != p.Checkout {
		s.fail(w, 409, fmt.Errorf("the publication target changed after review (repository %q/%q, branch %q/%q, checkout %q/%q); request a fresh decision", req.Repository, p.Repository, req.WorkBranch, p.WorkBranch, req.Checkout, p.Checkout))
		return
	}
	revision, revisionErr := s.publishRevision(r.Context(), &p)
	if revisionErr != nil || revision != req.Revision {
		if revisionErr == nil {
			revisionErr = errors.New("the prepared revision changed after review; request publication again for a fresh decision")
		}
		s.fail(w, 409, revisionErr)
		return
	}
	p, err = set(func(q *publishRequest) {
		q.State, q.Comment, q.DecidedBy, q.Decided = requestApproved, in.Comment, in.DecidedBy, &now
	})
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	p = selected
	outcome, err := s.publish(r.Context(), &p, &req)
	if err != nil {
		prefix := "Failed: "
		var unresolved unresolvedPublishError
		if errors.As(err, &unresolved) {
			prefix, keepMutation = "Unresolved: ", true
		}
		if _, setErr := set(func(q *publishRequest) { q.Result = prefix + err.Error() }); setErr != nil {
			err = errors.Join(err, setErr)
		}
		writeJSON(w, 502, map[string]any{"error": err.Error(), "request": req})
		return
	}
	finished, finishOK := s.pod(id)
	var published *pullRequest
	if finishOK {
		if target, targetErr := selectPodCheckout(&finished, req.Checkout); targetErr == nil {
			published = target.PullRequest
		}
	}
	if _, err = set(func(q *publishRequest) {
		q.State, q.Result = requestDone, outcome
		if published != nil {
			q.URL, q.Number = published.URL, published.Number
		}
	}); err != nil {
		s.fail(w, 502, err)
		return
	}
	writeJSON(w, 200, req)
}

// publish carries out an approved request. An approved pull request on GitHub includes the
// push it needs.
func (s *service) publish(ctx context.Context, p *devPod, req *publishRequest) (string, error) {
	stored, err := s.loadRepository(ctx, p.Repository)
	if err != nil {
		return "", fmt.Errorf("the repository %q could not be read: %w", p.Repository, err)
	}
	repo := &stored
	current := p
	if req.Kind == publishPush || (repo.Kind == kindGitHub && !p.Pushed) {
		if _, err = s.push(ctx, p, repo); err != nil {
			return "", err
		}
		if req.Kind == publishPush {
			return fmt.Sprintf("Pushed the branch %s to %s.", p.WorkBranch, repo.URL), nil
		}
		pushed, ok := s.pod(p.ID)
		if !ok {
			return "", statusError(404, "dev pod %s does not exist", p.ID)
		}
		selected, selectErr := selectPodCheckout(&pushed, p.Checkout)
		if selectErr != nil {
			return "", selectErr
		}
		current = &selected
	}
	if current.PullRequest != nil {
		return "", errors.New("this dev pod already has a pull request")
	}
	if _, err = s.createPullRequest(ctx, current, repo, req.Run, req.Agent, req.Title, req.Body); err != nil {
		return "", err
	}
	created, ok := s.pod(p.ID)
	if !ok {
		return "", statusError(404, "dev pod %s does not exist", p.ID)
	}
	selected, selectErr := selectPodCheckout(&created, p.Checkout)
	if selectErr != nil {
		return "", selectErr
	}
	if selected.PullRequest.URL != "" {
		return "Pull request created: " + selected.PullRequest.URL, nil
	}
	return "Pull request recorded: " + selected.PullRequest.Object, nil
}
