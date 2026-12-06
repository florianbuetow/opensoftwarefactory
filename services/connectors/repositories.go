package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

const (
	repositoryPrefix = "connectors/git"

	// The kinds of a repository.
	kindPlain  = "plain"
	kindGitHub = "github"

	// What the credential of a repository may do.
	credentialNone      = "none"
	credentialRead      = "read"
	credentialReadWrite = "read-write"

	defaultBranch = "main"
)

// repository is a Git repository agents may work on, as stored in the blob store. Its token
// is never part of it: legacy tokens live in a Kubernetes Secret, and GitHub App repositories
// mint short-lived installation tokens on demand from github_installation_id.
type repository struct {
	GitHubInstallationID *int64 `json:"github_installation_id,omitempty"`
	GitHubRepositoryID   *int64 `json:"github_repository_id,omitempty"`
	Name                 string `json:"name"`
	Kind                 string `json:"kind"`
	URL                  string `json:"url"`
	DefaultBranch        string `json:"default_branch"`
	SetupCommand         string `json:"setup_command"`
	Credential           string `json:"credential"`
	TimeoutMode          string `json:"timeout_mode"`
	TimeoutSeconds       int    `json:"timeout_seconds"`
	ApprovePublish       bool   `json:"approve_publish"`
}

// repositoryInput is the body of a PUT. Missing fields take their defaults.
type repositoryInput struct {
	TimeoutSeconds       *int    `json:"timeout_seconds"`
	ApprovePublish       *bool   `json:"approve_publish"`
	Token                *string `json:"token"`
	GitHubInstallationID *int64  `json:"github_installation_id"`
	GitHubRepositoryID   *int64  `json:"github_repository_id"`
	Kind                 string  `json:"kind"`
	URL                  string  `json:"url"`
	DefaultBranch        string  `json:"default_branch"`
	SetupCommand         string  `json:"setup_command"`
	TimeoutMode          string  `json:"timeout_mode"`
	Credential           string  `json:"credential"`
}

// A repository name is also part of the name of its Secret, so it follows those rules.
var repositoryName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?$`)

func repositoryObject(name string) string { return repositoryPrefix + "/" + name + ".json" }

func credentialSecret(name string) string { return "git-" + name }

func (s *service) loadRepository(ctx context.Context, name string) (repository, error) {
	var repo repository
	if !repositoryName.MatchString(name) {
		return repo, errNotFound
	}
	err := s.blobs.getJSON(ctx, repositoryObject(name), &repo)
	return repo, err
}

func (s *service) listRepositories(w http.ResponseWriter, r *http.Request) {
	ids, err := s.blobs.list(r.Context(), repositoryPrefix)
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	repos := []repository{}
	for _, id := range ids {
		var repo repository
		if err = s.blobs.getJSON(r.Context(), id, &repo); err != nil {
			if errors.Is(err, errNotFound) {
				continue
			}
			s.fail(w, 502, err)
			return
		}
		repos = append(repos, repo)
	}
	sort.Slice(repos, func(i, j int) bool { return repos[i].Name < repos[j].Name })
	writeJSON(w, 200, repos)
}

func (s *service) getRepository(w http.ResponseWriter, r *http.Request) {
	repo, err := s.loadRepository(r.Context(), r.PathValue("name"))
	if errors.Is(err, errNotFound) {
		s.fail(w, 404, errors.New("this repository does not exist"))
		return
	}
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	writeJSON(w, 200, repo)
}

func (s *service) putRepository(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !repositoryName.MatchString(name) {
		s.fail(w, 400, errors.New("a repository name has 1 to 63 characters: lower-case letters, digits, '-' and '.', starting and ending with a letter or digit"))
		return
	}
	var in repositoryInput
	if err := s.readJSON(w, r, &in); err != nil {
		s.fail(w, 400, err)
		return
	}
	old, err := s.loadRepository(r.Context(), name)
	exists := err == nil
	if err != nil && !errors.Is(err, errNotFound) {
		s.fail(w, 502, err)
		return
	}
	token := ""
	if in.Token != nil {
		token = strings.TrimSpace(*in.Token)
	}
	repo, err := in.repository(name, token != "", s.cfg.defaultTimeoutSeconds, s.cfg.defaultTimeoutMode)
	if err != nil {
		s.fail(w, 400, err)
		return
	}
	switch {
	case repo.GitHubInstallationID != nil:
		if s.githubApp == nil {
			s.fail(w, 422, errors.New("GitHub App is not configured on this Factory"))
			return
		}
		if err = s.kube.DeleteSecret(r.Context(), credentialSecret(name)); err != nil {
			s.fail(w, 502, err)
			return
		}
	case repo.Credential == credentialNone:
		// Without a credential no token may stay behind.
		if err = s.kube.DeleteSecret(r.Context(), credentialSecret(name)); err != nil {
			s.fail(w, 502, err)
			return
		}
	case token != "":
		labels := map[string]string{"app": "devpod-credential", "repository": name}
		if err = s.kube.ApplySecret(r.Context(), credentialSecret(name), labels, map[string]string{"token": token}); err != nil {
			s.fail(w, 502, err)
			return
		}
	case !exists || old.Credential == credentialNone || old.GitHubInstallationID != nil:
		s.fail(w, 400, errors.New(`credential "`+repo.Credential+`" needs a token: send it as "token"`))
		return
	}
	if err = s.blobs.putJSON(r.Context(), repositoryObject(name), repo, "connectors", ""); err != nil {
		s.fail(w, 502, err)
		return
	}
	writeJSON(w, 200, repo)
}

// resolveRepoTimeout validates optional timeout overrides against configured defaults.
func resolveRepoTimeout(defaultSeconds int, defaultMode string, timeoutSeconds *int, timeoutMode string) (secs int, mode string, err error) {
	secs = defaultSeconds
	if timeoutSeconds != nil {
		secs = *timeoutSeconds
	}
	if secs < 1 {
		return 0, "", errors.New("timeout_seconds must be 1 or more")
	}
	mode = defaultMode
	if trimmed := strings.TrimSpace(timeoutMode); trimmed != "" {
		mode = trimmed
	}
	if !validTimeoutMode(mode) {
		return 0, "", errors.New(`timeout_mode must be "after_start" or "since_last_usage"`)
	}
	return secs, mode, nil
}

// repository checks the input and fills in the defaults.
func (in *repositoryInput) repository(name string, hasToken bool, defaultTimeoutSeconds int, defaultTimeoutMode string) (repository, error) {
	repo := repository{
		Name: name, Kind: in.Kind, URL: strings.TrimSpace(in.URL), DefaultBranch: strings.TrimSpace(in.DefaultBranch),
		SetupCommand: in.SetupCommand, Credential: in.Credential,
		GitHubInstallationID: in.GitHubInstallationID, GitHubRepositoryID: in.GitHubRepositoryID,
	}
	if repo.URL == "" {
		return repo, errors.New("url is required")
	}
	if _, _, err := repositoryHost(repo.URL); err != nil {
		return repo, err
	}
	if repo.Kind == "" {
		repo.Kind = kindPlain
		if host, _, _ := repositoryHost(repo.URL); host == "github.com" {
			repo.Kind = kindGitHub
		}
	}
	if repo.Kind != kindGitHub && repo.Kind != kindPlain {
		return repo, errors.New(`kind must be "github" or "plain"`)
	}
	if repo.GitHubInstallationID != nil {
		if *repo.GitHubInstallationID <= 0 {
			return repo, errors.New("github_installation_id must be positive")
		}
		if repo.Kind != kindGitHub {
			return repo, errors.New(`github_installation_id requires kind "github"`)
		}
		if hasToken {
			return repo, errors.New("github_installation_id cannot be combined with a static token")
		}
		canonical, _, _, err := canonicalGitHubURL(repo.URL)
		if err != nil {
			return repo, err
		}
		repo.URL = canonical
	}
	if repo.GitHubRepositoryID != nil && *repo.GitHubRepositoryID <= 0 {
		return repo, errors.New("github_repository_id must be positive")
	}
	if repo.Kind == kindGitHub {
		if _, _, err := githubRepository(repo.URL); err != nil {
			return repo, err
		}
	}
	if repo.DefaultBranch == "" {
		repo.DefaultBranch = defaultBranch
	}
	timeoutSeconds, timeoutMode, err := resolveRepoTimeout(defaultTimeoutSeconds, defaultTimeoutMode, in.TimeoutSeconds, in.TimeoutMode)
	if err != nil {
		return repo, err
	}
	repo.TimeoutSeconds, repo.TimeoutMode = timeoutSeconds, timeoutMode
	repo.ApprovePublish = repo.Kind == kindGitHub && repo.GitHubInstallationID == nil
	if in.ApprovePublish != nil {
		repo.ApprovePublish = *in.ApprovePublish
	}
	if repo.Credential == "" {
		repo.Credential = credentialNone
		if hasToken || repo.GitHubInstallationID != nil {
			repo.Credential = credentialRead
		}
	}
	if repo.Credential != credentialNone && repo.Credential != credentialRead && repo.Credential != credentialReadWrite {
		return repo, errors.New(`credential must be "none", "read" or "read-write"`)
	}
	if repo.GitHubInstallationID != nil && repo.Credential == credentialNone {
		return repo, errors.New(`github_installation_id requires credential "read" or "read-write"`)
	}
	return repo, nil
}

func (s *service) deleteRepository(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, err := s.loadRepository(r.Context(), name); err != nil {
		if errors.Is(err, errNotFound) {
			s.fail(w, 404, errors.New("this repository does not exist"))
			return
		}
		s.fail(w, 502, err)
		return
	}
	s.mu.Lock()
	inUse := false
	for _, p := range s.pods {
		inUse = inUse || p.Repository == name
	}
	s.mu.Unlock()
	if inUse {
		s.fail(w, 409, errors.New("this repository still has dev pods; destroy them first"))
		return
	}
	if err := s.kube.DeleteSecret(r.Context(), credentialSecret(name)); err != nil {
		s.fail(w, 502, err)
		return
	}
	if err := s.blobs.delete(r.Context(), repositoryObject(name)); err != nil {
		s.fail(w, 502, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// repositoryHost returns the host and port a repository URL points at. It reads http, https
// and ssh URLs and the short form git@host:path.
func repositoryHost(raw string) (host, port string, err error) {
	if !strings.Contains(raw, "://") {
		if at := strings.Index(raw, "@"); at >= 0 {
			if h, _, ok := strings.Cut(raw[at+1:], ":"); ok && h != "" {
				return h, "22", nil
			}
		}
		return "", "", errors.New("url must be an http, https or ssh URL of a Git repository")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", "", errors.New("url must be an http, https or ssh URL of a Git repository")
	}
	port = u.Port()
	if port == "" {
		switch u.Scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		case "ssh":
			port = "22"
		default:
			return "", "", errors.New("url must be an http, https or ssh URL of a Git repository")
		}
	}
	return u.Hostname(), port, nil
}

// githubRepository returns the owner and the name of a GitHub repository URL.
func githubRepository(raw string) (owner, name string, err error) {
	path := raw
	if strings.Contains(raw, "://") {
		u, perr := url.Parse(raw)
		if perr != nil {
			return "", "", errors.New("url is not a GitHub repository URL like https://github.com/owner/name")
		}
		path = u.Path
	} else if _, rest, ok := strings.Cut(raw, ":"); ok {
		path = rest
	}
	parts := strings.Split(strings.Trim(strings.TrimSuffix(strings.TrimSpace(path), ".git"), "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", errors.New("url is not a GitHub repository URL like https://github.com/owner/name")
	}
	return parts[0], parts[1], nil
}
