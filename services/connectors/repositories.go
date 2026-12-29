package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	repositoryPrefix = "connectors/git"
	repositoryIndex  = "connectors/repositories.json"

	// The kinds of a repository.
	kindPlain     = "plain"
	kindGitHub    = "github"
	kindGitLab    = "gitlab"
	kindForgejo   = "forgejo"
	kindGitea     = "gitea"
	kindBitbucket = "bitbucket"
	kindAzure     = "azure"

	// What the credential of a repository may do.
	credentialNone      = "none"
	credentialRead      = "read"
	credentialReadWrite = "read-write"

	defaultBranch     = "main"
	githubWebInstance = "https://github.com"
	schemeSSH         = "ssh"
)

// repository is a Git repository agents may work on, as stored in the blob store. Its token
// is never part of it: legacy tokens live in a Kubernetes Secret, and GitHub App repositories
// mint short-lived installation tokens on demand from github_installation_id.
type repository struct {
	GitHubInstallationID *int64 `json:"github_installation_id,omitempty"`
	GitHubRepositoryID   *int64 `json:"github_repository_id,omitempty"`
	Name                 string `json:"name"`
	Kind                 string `json:"kind"`
	Instance             string `json:"instance,omitempty"`
	Namespace            string `json:"namespace,omitempty"`
	RemoteID             string `json:"remote_id,omitempty"`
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
	Instance             string  `json:"instance"`
	Namespace            string  `json:"namespace"`
	RemoteID             string  `json:"remote_id"`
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
	if err == nil {
		err = normalizeStoredRepositoryIdentity(&repo)
	}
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
		if err = normalizeStoredRepositoryIdentity(&repo); err != nil {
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
	if exists && (repo.Kind != old.Kind || repo.Instance != old.Instance || repo.Namespace != old.Namespace || repo.RemoteID != old.RemoteID || strings.TrimSuffix(repo.URL, ".git") != strings.TrimSuffix(old.URL, ".git")) {
		s.fail(w, http.StatusConflict, errors.New("the registered remote identity cannot be changed; use a different local name"))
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
	if err = s.saveRepository(r.Context(), &repo); err != nil {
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
		Instance: strings.TrimSpace(in.Instance), Namespace: strings.Trim(strings.TrimSpace(in.Namespace), "/"), RemoteID: strings.TrimSpace(in.RemoteID),
		GitHubInstallationID: in.GitHubInstallationID, GitHubRepositoryID: in.GitHubRepositoryID,
	}
	if repo.URL == "" {
		return repo, errors.New("url is required")
	}
	host, _, hostErr := repositoryHost(repo.URL)
	if hostErr != nil {
		return repo, hostErr
	}
	if err := validateCloneAddress(repo.URL); err != nil {
		return repo, err
	}
	if repo.Kind == "" {
		repo.Kind = kindPlain
		if strings.EqualFold(host, "github.com") {
			repo.Kind = kindGitHub
		}
	}
	if !supportedRepositoryKind(repo.Kind) {
		return repo, errors.New(`kind must be "plain", "github", "gitlab", "forgejo", "gitea", "bitbucket", or "azure"`)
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
	switch repo.Kind {
	case kindGitHub:
		if repo.RemoteID != "" {
			return repo, errors.New("remote_id for GitHub is set only from provider-verified repository metadata")
		}
		owner, name, err := githubRepository(repo.URL)
		if err != nil {
			return repo, err
		}
		if !strings.EqualFold(host, "github.com") || repo.Instance != "" && repo.Instance != githubWebInstance || repo.Namespace != "" && repo.Namespace != owner {
			return repo, errors.New("GitHub repository host, instance and owner must match the clone URL")
		}
		repo.Instance, repo.Namespace = githubWebInstance, owner
		if repo.GitHubRepositoryID != nil {
			repo.RemoteID = strconv.FormatInt(*repo.GitHubRepositoryID, 10)
		} else {
			repo.RemoteID = hashedRemoteID("github", owner+"/"+name)
		}
	case kindPlain:
		instance, remoteID, err := plainRepositoryIdentity(repo.URL)
		if err != nil {
			return repo, err
		}
		repo.Instance, repo.RemoteID = instance, remoteID
	default:
		instance, namespace, remoteID, err := providerRepositoryIdentity(repo.Kind, repo.URL, repo.Instance, repo.Namespace, repo.RemoteID)
		if err != nil {
			return repo, err
		}
		repo.Instance, repo.Namespace, repo.RemoteID = instance, namespace, remoteID
	}
	if repo.DefaultBranch == "" {
		repo.DefaultBranch = defaultBranch
	}
	timeoutSeconds, timeoutMode, err := resolveRepoTimeout(defaultTimeoutSeconds, defaultTimeoutMode, in.TimeoutSeconds, in.TimeoutMode)
	if err != nil {
		return repo, err
	}
	repo.TimeoutSeconds, repo.TimeoutMode = timeoutSeconds, timeoutMode
	repo.ApprovePublish = repo.Kind != kindPlain && repo.GitHubInstallationID == nil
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

func normalizeStoredRepositoryIdentity(repo *repository) error {
	if repo.Kind == kindPlain {
		instance, remoteID, err := plainRepositoryIdentity(repo.URL)
		if err != nil {
			return err
		}
		repo.Instance, repo.RemoteID = instance, remoteID
		return nil
	}
	if repo.Kind == kindGitHub {
		owner, name, err := githubRepository(repo.URL)
		if err != nil {
			return err
		}
		repo.Instance, repo.Namespace = githubWebInstance, owner
		if repo.GitHubRepositoryID != nil {
			repo.RemoteID = strconv.FormatInt(*repo.GitHubRepositoryID, 10)
		} else {
			repo.RemoteID = hashedRemoteID("github", owner+"/"+name)
		}
	}
	return nil
}

func plainRepositoryIdentity(raw string) (instance, remoteID string, err error) {
	trimmed := strings.TrimSpace(raw)
	if strings.Contains(trimmed, "://") {
		u, parseErr := url.Parse(trimmed)
		if parseErr != nil || u.Hostname() == "" {
			return "", "", errors.New("plain repository has an invalid URL")
		}
		instance = u.Scheme + "://" + u.Host
		remoteID = strings.Trim(strings.TrimSuffix(u.Path, ".git"), "/")
	} else if at := strings.Index(trimmed, "@"); at >= 0 {
		hostPath := trimmed[at+1:]
		host, path, ok := strings.Cut(hostPath, ":")
		if !ok || host == "" {
			return "", "", errors.New("plain repository has an invalid SSH URL")
		}
		instance, remoteID = "ssh://"+host, strings.Trim(strings.TrimSuffix(path, ".git"), "/")
	}
	if instance == "" || remoteID == "" {
		return "", "", errors.New("plain repository URL has no canonical remote path")
	}
	return instance, remoteID, nil
}

func hashedRemoteID(provider, identity string) string {
	digest := sha256.Sum256([]byte(provider + "\x00" + strings.TrimSpace(identity)))
	return "url-sha256:" + hex.EncodeToString(digest[:])
}

func supportedRepositoryKind(kind string) bool {
	switch kind {
	case kindPlain, kindGitHub, kindGitLab, kindForgejo, kindGitea, kindBitbucket, kindAzure:
		return true
	default:
		return false
	}
}

// providerRepositoryIdentity derives the human-readable namespace from the clone URL and
// validates the immutable provider identity. The remote ID may be a provider numeric/UUID ID;
// when manually registering a repository it defaults to the provider's canonical path.
func providerRepositoryIdentity(kind, raw, configuredInstance, configuredNamespace, configuredRemoteID string) (instance, namespace, remoteID string, err error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != schemeHTTP && u.Scheme != schemeHTTPS) || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", "", errors.New("provider repository url must be an http or https clone URL without credentials, query parameters, or fragments")
	}
	parts := strings.Split(strings.Trim(strings.TrimSuffix(u.EscapedPath(), ".git"), "/"), "/")
	for i := range parts {
		parts[i], err = url.PathUnescape(parts[i])
		if err != nil || parts[i] == "" || parts[i] == "." || parts[i] == ".." || strings.ContainsAny(parts[i], "/\\\r\n") {
			return "", "", "", errors.New("provider repository url has an invalid project path")
		}
	}
	wantInstance := u.Scheme + "://" + u.Host
	var pathNamespace, pathID string
	switch kind {
	case kindAzure:
		if len(parts) != 4 || !strings.EqualFold(parts[2], "_git") {
			return "", "", "", errors.New("azure url must be like https://dev.azure.com/organization/project/_git/repository")
		}
		wantInstance = u.Scheme + "://" + u.Host + "/" + parts[0]
		pathNamespace, pathID = parts[1], parts[3]
	case kindGitLab:
		if len(parts) < 2 {
			return "", "", "", errors.New("gitlab url must include a namespace and project")
		}
		pathNamespace, pathID = strings.Join(parts[:len(parts)-1], "/"), strings.Join(parts, "/")
	default:
		if len(parts) != 2 {
			return "", "", "", fmt.Errorf("%s url must include exactly an owner and repository", kind)
		}
		pathNamespace, pathID = parts[0], strings.Join(parts, "/")
	}
	instance = strings.TrimRight(configuredInstance, "/")
	if instance == "" {
		instance = wantInstance
	}
	instanceURL, parseErr := url.Parse(instance)
	if parseErr != nil || !strings.EqualFold(instanceURL.Host, u.Host) || instance != wantInstance {
		return "", "", "", fmt.Errorf("instance %q does not match repository url %q", instance, raw)
	}
	namespace = configuredNamespace
	if namespace == "" {
		namespace = pathNamespace
	} else if namespace != pathNamespace {
		return "", "", "", fmt.Errorf("namespace %q does not match repository url namespace %q", namespace, pathNamespace)
	}
	remoteID = configuredRemoteID
	if remoteID == "" {
		remoteID = pathID
	}
	if len(remoteID) > 128 || strings.ContainsAny(remoteID, "\r\n\t") {
		return "", "", "", errors.New("remote_id must be a non-empty provider identifier of at most 128 characters")
	}
	return instance, namespace, remoteID, nil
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
		for i := range p.Checkouts {
			if p.Checkouts[i].Repository == name {
				inUse = true
				break
			}
		}
		if inUse {
			break
		}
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
	if err := s.removeRepository(r.Context(), name); err != nil {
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
		case schemeSSH:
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

func validateCloneAddress(raw string) error {
	if !strings.Contains(raw, "://") {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != schemeSSH && u.User != nil {
		return errors.New("clone URL cannot include credentials, query parameters or fragments")
	}
	if u.User != nil {
		if _, hasPassword := u.User.Password(); hasPassword {
			return errors.New("SSH URL cannot contain a password")
		}
	}
	if u.Scheme != "http" && u.Scheme != "https" && u.Scheme != schemeSSH {
		return errors.New("unsupported Git transport")
	}
	return nil
}

// The poller only reads a complete index and the records it names. Rebuild on
// startup to recover a crash between a configuration write and index publication.
func (s *service) refreshRepositoryIndex(ctx context.Context) error {
	s.repositoryMu.Lock()
	defer s.repositoryMu.Unlock()
	ids, err := s.blobs.list(ctx, repositoryPrefix)
	if err != nil {
		return err
	}
	sort.Strings(ids)
	return s.blobs.putJSON(ctx, repositoryIndex, ids, "connectors", "")
}

func (s *service) saveRepository(ctx context.Context, repo *repository) error {
	if err := s.blobs.putJSON(ctx, repositoryObject(repo.Name), repo, "connectors", ""); err != nil {
		return err
	}
	return s.refreshRepositoryIndex(ctx)
}

func (s *service) removeRepository(ctx context.Context, name string) error {
	if err := s.blobs.delete(ctx, repositoryObject(name)); err != nil {
		return err
	}
	return s.refreshRepositoryIndex(ctx)
}
