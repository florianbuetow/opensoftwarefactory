package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	podPrefix       = "connectors/devpods"
	podSelector     = "app=devpod"
	stateNew        = "creating"
	stateReady      = "ready"
	authorEmail     = "agent@opensoftwarefactory.local"
	phaseCreating   = "Creating"
	phaseUnknown    = "Unknown"       // the phase of a pod the cluster did not tell
	opPath          = "/op"           // the tool server's operations
	skillScriptPath = "/skill-script" // the tool server's skill scripts
	checkoutDefault = "default"
)

// rule blocks a tool call of an agent with a message.
type rule struct {
	Tool    string `json:"tool"`
	Path    string `json:"path,omitempty"`
	Matches string `json:"matches,omitempty"`
	Message string `json:"message"`
}

// blockedReport is what an agent said when it ended its work with report_blocked.
type blockedReport struct {
	Run    string    `json:"run"`
	Agent  string    `json:"agent"`
	Time   time.Time `json:"time"`
	Reason string    `json:"reason"`
}

// devPod is everything the connector service knows about a dev pod. It is stored in the blob
// store after every change, so a restart of the service loses nothing. The tokens of the
// pod's two servers are not part of it; they live in a Kubernetes Secret.
type devPod struct {
	Created           time.Time                  `json:"created"`
	LastActivity      time.Time                  `json:"last_activity"`
	PullRequest       *pullRequest               `json:"pull_request,omitempty"`
	MutationReceipts  map[string]json.RawMessage `json:"mutation_receipts,omitempty"`
	Holds             map[string]time.Time       `json:"holds"`
	Name              string                     `json:"name"`
	SourceCommit      string                     `json:"source_commit,omitempty"`
	WorkBranch        string                     `json:"work_branch"`
	StartCommit       string                     `json:"start_commit"`
	State             string                     `json:"state"`
	Author            string                     `json:"author"`
	TimeoutMode       string                     `json:"timeout_mode"`
	SourceBranch      string                     `json:"source_branch"`
	ResourceKey       string                     `json:"resource_key,omitempty"`
	Repository        string                     `json:"repository"`
	ID                string                     `json:"id"`
	MutationOperation string                     `json:"mutation_operation,omitempty"`
	Checkout          string                     `json:"-"`
	Protected         []string                   `json:"protected"`
	PublishRequests   []publishRequest           `json:"publish_requests"`
	Checkouts         []podCheckout              `json:"checkouts,omitempty"`
	Blocked           []blockedReport            `json:"blocked"`
	Users             []string                   `json:"users"`
	Rules             []rule                     `json:"rules"`
	TimeoutSeconds    int                        `json:"timeout_seconds"`
	PRNumber          int                        `json:"pr_number,omitempty"`
	ReadOnly          bool                       `json:"read_only,omitempty"`
	Pushed            bool                       `json:"pushed"`
}

type podCheckout struct {
	PullRequest  *pullRequest `json:"pull_request,omitempty"`
	SourceBranch string       `json:"source_branch"`
	WorkBranch   string       `json:"work_branch"`
	Provider     string       `json:"provider"`
	Instance     string       `json:"instance,omitempty"`
	RemoteID     string       `json:"remote_id,omitempty"`
	Alias        string       `json:"alias"`
	SourceCommit string       `json:"source_commit,omitempty"`
	Repository   string       `json:"repository"`
	StartCommit  string       `json:"start_commit,omitempty"`
	Path         string       `json:"path"`
	Protected    []string     `json:"protected,omitempty"`
	Rules        []rule       `json:"rules,omitempty"`
	ReadOnly     bool         `json:"read_only,omitempty"`
	Pushed       bool         `json:"pushed,omitempty"`
}

// podConn is how the pod's two servers are reached.
type podConn struct {
	ip, workToken, helperToken string
	workPort, helperPort       int
}

// podView is a pod as the API lists it.
type podView struct {
	Checkouts      []podCheckout `json:"checkouts"`
	ID             string        `json:"id"`
	Repository     string        `json:"repository"`
	Name           string        `json:"name"`
	SourceBranch   string        `json:"source_branch"`
	SourceCommit   string        `json:"source_commit,omitempty"`
	WorkBranch     string        `json:"work_branch"`
	TimeoutMode    string        `json:"timeout_mode"`
	Phase          string        `json:"phase"`
	Created        time.Time     `json:"created"`
	LastActivity   time.Time     `json:"last_activity"`
	Expires        time.Time     `json:"expires"`
	Runs           []string      `json:"runs"`
	TimeoutSeconds int           `json:"timeout_seconds"`
}

// podDetail is one pod with everything stored about it.
type podDetail struct {
	PullRequest     *pullRequest     `json:"pull_request,omitempty"`
	StartCommit     string           `json:"start_commit"`
	State           string           `json:"state"`
	Protected       []string         `json:"protected"`
	Rules           []rule           `json:"rules"`
	Users           []string         `json:"users"`
	Blocked         []blockedReport  `json:"blocked"`
	PublishRequests []publishRequest `json:"publish_requests"`
	podView
	Pushed bool `json:"pushed"`
}

var (
	segment     = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,199}$`)
	branchName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)
	commitHash  = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
	podID       = regexp.MustCompile(`^[a-f0-9]{10}$`)
	resourceKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`)
)

func podObject(id string) string { return podPrefix + "/" + id + ".json" }
func podName(id string) string   { return "devpod-" + id }

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// load reads every pod record from the blob store.
func (s *service) load(ctx context.Context) error {
	ids, err := s.blobs.list(ctx, podPrefix)
	if err != nil {
		return err
	}
	pods := map[string]*devPod{}
	for _, id := range ids {
		var p devPod
		if err = s.blobs.getJSON(ctx, id, &p); err != nil {
			if errors.Is(err, errNotFound) {
				continue
			}
			return err
		}
		if podID.MatchString(p.ID) {
			pods[p.ID] = &p
		}
	}
	s.mu.Lock()
	s.pods, s.loaded = pods, true
	s.mu.Unlock()
	return nil
}

func (p *devPod) copy() devPod {
	c := *p
	if p.Holds != nil {
		c.Holds = make(map[string]time.Time, len(p.Holds))
		for k, v := range p.Holds {
			c.Holds[k] = v
		}
	}
	if p.PullRequest != nil {
		pr := *p.PullRequest
		if p.PullRequest.Comments != nil {
			pr.Comments = append([]pullRequestComment(nil), p.PullRequest.Comments...)
		}
		c.PullRequest = &pr
	}
	if p.Protected != nil {
		c.Protected = append([]string(nil), p.Protected...)
	}
	if p.Rules != nil {
		c.Rules = append([]rule(nil), p.Rules...)
	}
	if p.Users != nil {
		c.Users = append([]string(nil), p.Users...)
	}
	if p.Blocked != nil {
		c.Blocked = append([]blockedReport(nil), p.Blocked...)
	}
	if p.PublishRequests != nil {
		c.PublishRequests = append([]publishRequest(nil), p.PublishRequests...)
		for i := range c.PublishRequests {
			if p.PublishRequests[i].Decided != nil {
				t := *p.PublishRequests[i].Decided
				c.PublishRequests[i].Decided = &t
			}
		}
	}
	if p.Checkouts != nil {
		c.Checkouts = append([]podCheckout(nil), p.Checkouts...)
		for i := range c.Checkouts {
			c.Checkouts[i].Protected = append([]string(nil), p.Checkouts[i].Protected...)
			c.Checkouts[i].Rules = append([]rule(nil), p.Checkouts[i].Rules...)
			if p.Checkouts[i].PullRequest != nil {
				pr := *p.Checkouts[i].PullRequest
				pr.Comments = append([]pullRequestComment(nil), p.Checkouts[i].PullRequest.Comments...)
				c.Checkouts[i].PullRequest = &pr
			}
		}
	}
	if p.MutationReceipts != nil {
		c.MutationReceipts = make(map[string]json.RawMessage, len(p.MutationReceipts))
		for operation, receipt := range p.MutationReceipts {
			c.MutationReceipts[operation] = append(json.RawMessage(nil), receipt...)
		}
	}
	return c
}

// pod returns a copy of a pod record.
func (s *service) pod(id string) (devPod, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pods[id]
	if !ok {
		return devPod{}, false
	}
	return p.copy(), true
}

// change applies fn to a pod record and stores the result in the blob store.
func (s *service) change(ctx context.Context, id string, fn func(*devPod) error) (devPod, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pods[id]
	if !ok {
		return devPod{}, statusError(404, "dev pod %s does not exist", id)
	}
	if err := fn(p); err != nil {
		return devPod{}, err
	}
	// A change must survive even when the request that caused it was given up.
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.devPodSaveTimeout)
	defer cancel()
	if err := s.blobs.putJSON(save, podObject(id), p, "connectors", ""); err != nil {
		return devPod{}, err
	}
	return p.copy(), nil
}

// heldBy returns the runs whose hold on the pod is still valid.
func (s *service) heldBy(p *devPod) []string {
	runs := []string{}
	for run, renewed := range p.Holds {
		if s.cfg.holdTTL <= 0 || s.now().Sub(renewed) <= s.cfg.holdTTL {
			runs = append(runs, run)
		}
	}
	sort.Strings(runs)
	return runs
}

func (s *service) effectiveTimeoutSeconds(p *devPod) int {
	if p.TimeoutSeconds > 0 {
		return p.TimeoutSeconds
	}
	return s.cfg.defaultTimeoutSeconds
}

func (s *service) effectiveTimeoutMode(p *devPod) string {
	if validTimeoutMode(p.TimeoutMode) {
		return p.TimeoutMode
	}
	return s.cfg.defaultTimeoutMode
}

func (s *service) timeoutDuration(p *devPod) time.Duration {
	if s.cfg.idleOverride > 0 {
		return s.cfg.idleOverride
	}
	return time.Duration(s.effectiveTimeoutSeconds(p)) * time.Second
}

func (s *service) expiresAt(p *devPod) time.Time {
	ttl := s.timeoutDuration(p)
	if s.effectiveTimeoutMode(p) == timeoutModeAfterStart {
		return p.Created.Add(ttl)
	}
	return p.LastActivity.Add(ttl)
}

func (s *service) view(p *devPod, phase string) podView {
	return podView{
		ID: p.ID, Repository: p.Repository, Name: p.Name, SourceBranch: p.SourceBranch, SourceCommit: p.SourceCommit, WorkBranch: p.WorkBranch,
		Runs: s.heldBy(p), Created: p.Created, LastActivity: p.LastActivity, Expires: s.expiresAt(p),
		TimeoutSeconds: s.effectiveTimeoutSeconds(p), TimeoutMode: s.effectiveTimeoutMode(p), Phase: phase,
		Checkouts: orEmpty(p.copy().Checkouts),
	}
}

func (s *service) getDevPodConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{
		"default_timeout_seconds": s.cfg.defaultTimeoutSeconds,
		"default_timeout_mode":    s.cfg.defaultTimeoutMode,
	})
}

func phaseOf(p *devPod, info podInfo, found bool) string {
	switch {
	case !found && p.State == stateNew:
		return phaseCreating
	case !found:
		return "Missing"
	case info.Deleting:
		return "Terminating"
	case p.State == stateNew:
		return phaseCreating
	case info.Phase == "":
		return phaseUnknown
	}
	return info.Phase
}

func (s *service) listPods(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	pods := make([]devPod, 0, len(s.pods))
	for _, p := range s.pods {
		pods = append(pods, p.copy())
	}
	s.mu.Unlock()
	sort.Slice(pods, func(i, j int) bool { return pods[i].Created.Before(pods[j].Created) })
	infos, err := s.kube.Pods(r.Context(), podSelector)
	byName := map[string]podInfo{}
	for _, info := range infos {
		byName[info.Name] = info
	}
	views := []podView{}
	for i := range pods {
		p := &pods[i]
		info, found := byName[podName(p.ID)]
		phase := phaseUnknown
		if err == nil {
			phase = phaseOf(p, info, found)
		}
		views = append(views, s.view(p, phase))
	}
	writeJSON(w, 200, views)
}

func (s *service) detail(ctx context.Context, p *devPod) podDetail {
	phase := phaseUnknown
	info, err := s.kube.Pod(ctx, podName(p.ID))
	if err == nil || errors.Is(err, errNotFound) {
		phase = phaseOf(p, info, err == nil)
	}
	return podDetail{
		podView: s.view(p, phase), StartCommit: p.StartCommit, State: p.State, Protected: orEmpty(p.Protected),
		Rules: orEmpty(p.Rules), Users: orEmpty(p.Users), Pushed: p.Pushed, Blocked: orEmpty(p.Blocked),
		PublishRequests: orEmpty(p.PublishRequests), PullRequest: p.PullRequest,
	}
}

func orEmpty[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

func (s *service) getPod(w http.ResponseWriter, r *http.Request) {
	p, ok := s.pod(r.PathValue("id"))
	if !ok {
		s.fail(w, 404, errors.New("this dev pod does not exist"))
		return
	}
	writeJSON(w, 200, s.detail(r.Context(), &p))
}

type createInput struct {
	TimeoutSeconds *int            `json:"timeout_seconds"`
	Run            string          `json:"run"`
	SourceBranch   string          `json:"source_branch"`
	SourceCommit   string          `json:"source_commit"`
	WorkBranch     string          `json:"work_branch"`
	Name           string          `json:"name"`
	Repository     string          `json:"repository"`
	TimeoutMode    string          `json:"timeout_mode"`
	ResourceKey    string          `json:"resource_key,omitempty"`
	Protected      []string        `json:"protected"`
	Rules          []rule          `json:"rules"`
	Checkouts      []checkoutInput `json:"checkouts,omitempty"`
	PRNumber       int             `json:"pr_number"`
	ReadOnly       bool            `json:"read_only"`
}

type checkoutInput struct {
	Alias        string   `json:"alias"`
	Repository   string   `json:"repository"`
	SourceBranch string   `json:"source_branch"`
	SourceCommit string   `json:"source_commit,omitempty"`
	WorkBranch   string   `json:"work_branch"`
	Protected    []string `json:"protected,omitempty"`
	Rules        []rule   `json:"rules,omitempty"`
	ReadOnly     bool     `json:"read_only,omitempty"`
}

type resolvedCheckout struct {
	input checkoutInput
	repo  repository
}

// createResult is the answer to a creation. Beyond the contract's id and reused it carries
// what a devpod step writes into its output document.
type createResult struct {
	ID           string        `json:"id"`
	Repository   string        `json:"repository"`
	SourceBranch string        `json:"source_branch"`
	SourceCommit string        `json:"source_commit,omitempty"`
	WorkBranch   string        `json:"work_branch"`
	StartCommit  string        `json:"start_commit"`
	ResourceKey  string        `json:"resource_key,omitempty"`
	Checkouts    []podCheckout `json:"checkouts,omitempty"`
	Reused       bool          `json:"reused"`
}

func result(p *devPod, reused bool) createResult {
	return createResult{
		ID: p.ID, Repository: p.Repository, SourceBranch: p.SourceBranch, SourceCommit: p.SourceCommit,
		WorkBranch: p.WorkBranch, StartCommit: p.StartCommit, Reused: reused, ResourceKey: p.ResourceKey, Checkouts: p.Checkouts,
	}
}

func (in *createInput) check() error {
	in.Repository, in.SourceBranch, in.WorkBranch = strings.TrimSpace(in.Repository), strings.TrimSpace(in.SourceBranch), strings.TrimSpace(in.WorkBranch)
	in.SourceCommit = strings.ToLower(strings.TrimSpace(in.SourceCommit))
	in.Name, in.Run, in.ResourceKey = strings.TrimSpace(in.Name), strings.TrimSpace(in.Run), strings.TrimSpace(in.ResourceKey)
	if !segment.MatchString(in.Run) {
		return statusError(400, "run is required: the ID of the run that uses the dev pod")
	}
	if len(in.Checkouts) > 0 {
		if in.Repository != "" || in.SourceBranch != "" || in.SourceCommit != "" || in.WorkBranch != "" || in.ReadOnly || in.PRNumber > 0 || len(in.Protected) > 0 {
			return statusError(400, "checkouts cannot be combined with legacy repository source fields")
		}
		seen := map[string]bool{}
		for i := range in.Checkouts {
			checkout := &in.Checkouts[i]
			checkout.Alias = strings.TrimSpace(checkout.Alias)
			checkout.Repository = strings.TrimSpace(checkout.Repository)
			checkout.SourceBranch = strings.TrimSpace(checkout.SourceBranch)
			checkout.SourceCommit = strings.ToLower(strings.TrimSpace(checkout.SourceCommit))
			checkout.WorkBranch = strings.TrimSpace(checkout.WorkBranch)
			if !segment.MatchString(checkout.Alias) || checkout.Alias == checkoutDefault || seen[checkout.Alias] {
				return statusError(400, "checkout %d has a missing, reserved, or duplicate alias", i+1)
			}
			seen[checkout.Alias] = true
			if checkout.Repository == "" {
				return statusError(400, "checkout %q requires repository", checkout.Alias)
			}
			if checkout.SourceBranch != "" && !branchName.MatchString(checkout.SourceBranch) {
				return statusError(400, "checkout %q source_branch is invalid", checkout.Alias)
			}
			if checkout.SourceCommit != "" && (checkout.SourceBranch == "" || !commitHash.MatchString(checkout.SourceCommit)) {
				return statusError(400, "checkout %q source_commit requires source_branch and a hexadecimal commit", checkout.Alias)
			}
			if !checkout.ReadOnly && !branchName.MatchString(checkout.WorkBranch) {
				return statusError(400, "checkout %q requires a valid work_branch", checkout.Alias)
			}
			for _, pattern := range checkout.Protected {
				if strings.TrimSpace(pattern) == "" {
					return statusError(400, "checkout %q protected contains an empty pattern", checkout.Alias)
				}
			}
			for j, rl := range checkout.Rules {
				if err := rl.check(); err != nil {
					return statusError(400, "checkout %q rule %d: %v", checkout.Alias, j+1, err)
				}
			}
		}
	}
	if in.ResourceKey != "" && (!resourceKey.MatchString(in.ResourceKey) || len(in.ResourceKey) > 256) {
		return statusError(400, "resource_key may contain letters, digits, '.', '_', ':', '/', and '-' and must be at most 256 characters")
	}
	if in.PRNumber < 0 {
		return statusError(400, "pr_number must be zero or positive")
	}
	if in.Repository == "" {
		if in.SourceBranch != "" || in.SourceCommit != "" || in.WorkBranch != "" || in.ReadOnly || in.PRNumber > 0 {
			return statusError(400, "source_branch, source_commit, work_branch, read_only, and pr_number require repository")
		}
	} else {
		if !in.ReadOnly && !branchName.MatchString(in.WorkBranch) {
			return statusError(400, "work_branch is required and may hold letters, digits, '.', '_', '-' and '/'")
		}
		if in.ReadOnly && in.WorkBranch != "" && !branchName.MatchString(in.WorkBranch) {
			return statusError(400, "work_branch may hold letters, digits, '.', '_', '-' and '/'")
		}
		if in.SourceBranch != "" && !branchName.MatchString(in.SourceBranch) {
			return statusError(400, "source_branch may hold letters, digits, '.', '_', '-' and '/'")
		}
		if in.SourceCommit != "" {
			if in.SourceBranch == "" {
				return statusError(400, "source_commit requires source_branch")
			}
			if !commitHash.MatchString(in.SourceCommit) {
				return statusError(400, "source_commit must be a 7-64 character hexadecimal commit hash")
			}
		}
	}
	for _, pattern := range in.Protected {
		if strings.TrimSpace(pattern) == "" {
			return statusError(400, "protected must not hold an empty pattern")
		}
	}
	for i, rl := range in.Rules {
		if err := rl.check(); err != nil {
			return statusError(400, "rule %d: %v", i+1, err)
		}
	}
	if in.TimeoutSeconds != nil && *in.TimeoutSeconds < 1 {
		return statusError(400, "timeout_seconds must be 1 or more")
	}
	in.TimeoutMode = strings.TrimSpace(in.TimeoutMode)
	if in.TimeoutMode != "" && !validTimeoutMode(in.TimeoutMode) {
		return statusError(400, `timeout_mode must be "after_start" or "since_last_usage"`)
	}
	return nil
}

func (s *service) createPod(w http.ResponseWriter, r *http.Request) {
	var in createInput
	if err := s.readJSON(w, r, &in); err != nil {
		s.fail(w, 400, err)
		return
	}
	if err := in.check(); err != nil {
		s.fail(w, 400, err)
		return
	}
	var repo *repository
	resolved := []resolvedCheckout{}
	for i := range in.Checkouts {
		loaded, err := s.loadRepository(r.Context(), in.Checkouts[i].Repository)
		if errors.Is(err, errNotFound) {
			s.fail(w, 404, fmt.Errorf("checkout %q repository %q does not exist", in.Checkouts[i].Alias, in.Checkouts[i].Repository))
			return
		}
		if err != nil {
			s.fail(w, 502, err)
			return
		}
		if in.Checkouts[i].SourceBranch == "" {
			in.Checkouts[i].SourceBranch = loaded.DefaultBranch
		}
		if in.Checkouts[i].ReadOnly && in.Checkouts[i].WorkBranch == "" {
			in.Checkouts[i].WorkBranch = in.Checkouts[i].SourceBranch
		}
		if !in.Checkouts[i].ReadOnly && (in.Checkouts[i].WorkBranch == in.Checkouts[i].SourceBranch || in.Checkouts[i].WorkBranch == loaded.DefaultBranch) {
			s.fail(w, 409, fmt.Errorf("checkout %q work branch must differ from its source branch", in.Checkouts[i].Alias))
			return
		}
		resolved = append(resolved, resolvedCheckout{input: in.Checkouts[i], repo: loaded})
	}
	if in.Repository != "" {
		loaded, err := s.loadRepository(r.Context(), in.Repository)
		if errors.Is(err, errNotFound) {
			s.fail(w, 404, fmt.Errorf("repository %q does not exist; add it on the Connectors page", in.Repository))
			return
		}
		if err != nil {
			s.fail(w, 502, err)
			return
		}
		repo = &loaded
		if in.SourceBranch == "" {
			in.SourceBranch = repo.DefaultBranch
		}
		if in.ReadOnly && in.WorkBranch == "" {
			in.WorkBranch = in.SourceBranch
		}
		if !in.ReadOnly && (in.WorkBranch == in.SourceBranch || in.WorkBranch == repo.DefaultBranch) {
			s.fail(w, 409, fmt.Errorf("the work branch %q is the source branch or the repository's default branch; a dev pod always works on a branch of its own, so choose another work branch", in.WorkBranch))
			return
		}
	}
	res, err := s.create(r.Context(), repo, resolved, &in)
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	writeJSON(w, 200, res)
}

func (s *service) resolvePodTimeout(repo *repository, in *createInput) (secs int, mode string) {
	secs, mode = s.cfg.defaultTimeoutSeconds, s.cfg.defaultTimeoutMode
	if repo != nil {
		if repo.TimeoutSeconds > 0 {
			secs = repo.TimeoutSeconds
		}
		if validTimeoutMode(repo.TimeoutMode) {
			mode = repo.TimeoutMode
		}
	}
	if in != nil {
		if in.TimeoutSeconds != nil && *in.TimeoutSeconds > 0 {
			secs = *in.TimeoutSeconds
		}
		if in.TimeoutMode != "" {
			mode = in.TimeoutMode
		}
	}
	return secs, mode
}

// create returns the live pod of the same repository and name, or builds a new one.
func (s *service) create(ctx context.Context, repo *repository, checkouts []resolvedCheckout, in *createInput) (createResult, error) {
	repoName := ""
	if repo != nil {
		repoName = repo.Name
	}
	timeoutSeconds, timeoutMode := s.resolvePodTimeout(repo, in)
	deadline := s.now().Add(s.cfg.startTimeout + s.cfg.devPodCreateWaitGrace)
	for {
		s.createMu.Lock()
		existing, found := s.namedOrResource(repoName, in.Name, in.ResourceKey)
		if found && existing.State == stateNew {
			// Another request is building this pod: wait for it instead of building a second one.
			s.createMu.Unlock()
			if s.now().After(deadline) {
				if repoName == "" {
					return createResult{}, fmt.Errorf("dev pod %q is still being created", in.Name)
				}
				return createResult{}, fmt.Errorf("dev pod %q of %s is still being created", in.Name, repoName)
			}
			select {
			case <-ctx.Done():
				return createResult{}, ctx.Err()
			case <-time.After(s.cfg.poll):
			}
			continue
		}
		if found {
			if info, err := s.kube.Pod(ctx, podName(existing.ID)); err == nil && !info.Deleting && info.Phase == "Running" {
				s.createMu.Unlock()
				reused, reuseErr := s.reuse(ctx, &existing, repo, in)
				if in.ResourceKey != "" && existing.ResourceKey == in.ResourceKey {
					reused.Reused = false
				}
				return reused, reuseErr
			} else if err != nil && !errors.Is(err, errNotFound) {
				s.createMu.Unlock()
				return createResult{}, err
			}
			// The pod behind the record is gone or broken: clear it away and build a new one.
			if err := s.destroy(ctx, existing.ID); err != nil {
				s.createMu.Unlock()
				return createResult{}, err
			}
		}
		now := s.now()
		p := &devPod{
			ID: randomHex(5), Repository: repoName, Name: in.Name, SourceBranch: in.SourceBranch, SourceCommit: in.SourceCommit, WorkBranch: in.WorkBranch,
			State: stateNew, Created: now, Protected: orEmpty(in.Protected), Rules: orEmpty(in.Rules), Users: []string{in.Run},
			Holds: map[string]time.Time{in.Run: now}, LastActivity: now, TimeoutSeconds: timeoutSeconds, TimeoutMode: timeoutMode,
			PRNumber: in.PRNumber, ReadOnly: in.ReadOnly,
			Blocked: []blockedReport{}, PublishRequests: []publishRequest{},
			ResourceKey: in.ResourceKey,
		}
		if repo != nil {
			p.Checkouts = append(p.Checkouts, podCheckout{
				Alias: checkoutDefault, Repository: repo.Name, Provider: repo.Kind, Instance: repo.Instance, RemoteID: repo.RemoteID,
				SourceBranch: in.SourceBranch, SourceCommit: in.SourceCommit, WorkBranch: in.WorkBranch,
				Path: "/workspace", ReadOnly: in.ReadOnly, Protected: orEmpty(in.Protected), Rules: orEmpty(in.Rules),
			})
		}
		for i := range checkouts {
			checkout := &checkouts[i]
			p.Checkouts = append(p.Checkouts, podCheckout{
				Alias: checkout.input.Alias, Repository: checkout.repo.Name, Provider: checkout.repo.Kind,
				Instance: checkout.repo.Instance, RemoteID: checkout.repo.RemoteID,
				SourceBranch: checkout.input.SourceBranch, SourceCommit: checkout.input.SourceCommit,
				WorkBranch: checkout.input.WorkBranch, ReadOnly: checkout.input.ReadOnly,
				Path: "/workspace/" + checkout.input.Alias, Protected: orEmpty(checkout.input.Protected), Rules: orEmpty(checkout.input.Rules),
			})
		}
		s.mu.Lock()
		s.pods[p.ID] = p
		s.mu.Unlock()
		_, err := s.change(ctx, p.ID, func(*devPod) error { return nil })
		s.createMu.Unlock()
		if err == nil {
			err = s.build(ctx, p.ID, repo, checkouts)
		}
		if err != nil {
			cleanupErr := s.discard(ctx, p.ID)
			if cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("cleaning up the failed dev pod: %w", cleanupErr))
			}
			return createResult{}, fmt.Errorf("the dev pod could not be created: %w", err)
		}
		ready, ok := s.pod(p.ID)
		if !ok {
			return createResult{}, fmt.Errorf("the dev pod %s disappeared after creation", p.ID)
		}
		return result(&ready, false), nil
	}
}

// discard clears away a dev pod that failed to start, also when the request that asked for it
// was given up.
func (s *service) discard(ctx context.Context, id string) error {
	clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.devPodDiscardTimeout)
	defer cancel()
	if err := s.destroy(clean, id); err != nil {
		s.log.Warn("clearing away a dev pod that failed to start", "pod", id, "error", err)
		return err
	}
	return nil
}

// named finds the pod of a repository with a name. Pods without a name are never reused.
func (s *service) named(repo, name string) (devPod, bool) {
	if name == "" {
		return devPod{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.pods {
		if p.Repository == repo && p.Name == name {
			return p.copy(), true
		}
	}
	return devPod{}, false
}

func (s *service) namedOrResource(repo, name, key string) (devPod, bool) {
	if key != "" {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, p := range s.pods {
			if p.ResourceKey == key {
				return p.copy(), true
			}
		}
		return devPod{}, false
	}
	return s.named(repo, name)
}

// reuse lets another run continue in a live pod. Rules given with the request replace the
// pod's rules; protected paths are added, because a protection cannot be taken back.
func (s *service) reuse(ctx context.Context, existing *devPod, repo *repository, in *createInput) (createResult, error) {
	repository := ""
	if repo != nil {
		repository = repo.Name
	}
	if existing.ResourceKey != "" && (existing.Repository != repository || existing.SourceBranch != in.SourceBranch || existing.WorkBranch != in.WorkBranch || existing.ReadOnly != in.ReadOnly) {
		return createResult{}, statusError(409, "dev pod %q has different repository, branch, or access configuration", existing.Name)
	}
	if existing.ResourceKey != "" && !sameCheckoutConfig(existing.Checkouts, in.Checkouts) {
		return createResult{}, statusError(409, "dev pod resource %q was already created with different checkout configuration", existing.ResourceKey)
	}
	if existing.ResourceKey != "" && len(in.Checkouts) == 0 && len(existing.Checkouts) == 1 {
		checkout := existing.Checkouts[0]
		if !slices.Equal(checkout.Protected, in.Protected) || !slices.Equal(checkout.Rules, in.Rules) {
			return createResult{}, statusError(409, "dev pod resource %q was already created with different protection or rules", existing.ResourceKey)
		}
	}
	if !strings.EqualFold(existing.SourceCommit, in.SourceCommit) {
		return createResult{}, statusError(409, "dev pod %q was created with source commit %q, not %q", existing.Name, existing.SourceCommit, in.SourceCommit)
	}
	timeoutSeconds, timeoutMode := s.resolvePodTimeout(repo, in)
	if existing.ResourceKey != "" && (existing.TimeoutSeconds != timeoutSeconds || existing.TimeoutMode != timeoutMode) {
		return createResult{}, statusError(409, "dev pod resource %q was already created with different lifetime configuration", existing.ResourceKey)
	}
	added := []string{}
	for _, pattern := range in.Protected {
		if !contains(existing.Protected, pattern) {
			added = append(added, pattern)
		}
	}
	if len(added) > 0 {
		if _, err := s.helper(ctx, existing.ID, "/protect", map[string]any{"paths": append(existing.Protected, added...)}); err != nil {
			return createResult{}, fmt.Errorf("protecting paths in the reused dev pod: %w", err)
		}
	}
	p, err := s.change(ctx, existing.ID, func(p *devPod) error {
		p.Protected = append(p.Protected, added...)
		if in.Rules != nil {
			p.Rules = in.Rules
		}
		if !contains(p.Users, in.Run) {
			p.Users = append(p.Users, in.Run)
		}
		now := s.now()
		p.Holds[in.Run] = now
		p.LastActivity = now
		p.TimeoutSeconds = timeoutSeconds
		p.TimeoutMode = timeoutMode
		return nil
	})
	if err != nil {
		return createResult{}, err
	}
	return result(&p, true), nil
}

func sameCheckoutConfig(stored []podCheckout, requested []checkoutInput) bool {
	if len(requested) == 0 {
		return len(stored) <= 1
	}
	if len(stored) != len(requested) {
		return false
	}
	for i := range requested {
		a, b := stored[i], requested[i]
		if a.Alias != b.Alias || a.Repository != b.Repository || a.SourceBranch != b.SourceBranch ||
			a.SourceCommit != b.SourceCommit || a.WorkBranch != b.WorkBranch || a.ReadOnly != b.ReadOnly ||
			!slices.Equal(a.Protected, b.Protected) || !slices.Equal(a.Rules, b.Rules) {
			return false
		}
	}
	return true
}

func contains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

func updateCheckoutState(p *devPod, alias string, update func(*podCheckout)) error {
	if alias == "" || alias == checkoutDefault {
		for i := range p.Checkouts {
			if p.Checkouts[i].Alias == checkoutDefault {
				update(&p.Checkouts[i])
				p.PullRequest, p.Pushed = p.Checkouts[i].PullRequest, p.Checkouts[i].Pushed
				return nil
			}
		}
		checkout := podCheckout{Alias: checkoutDefault, PullRequest: p.PullRequest, Pushed: p.Pushed}
		update(&checkout)
		p.PullRequest, p.Pushed = checkout.PullRequest, checkout.Pushed
		return nil
	}
	for i := range p.Checkouts {
		if p.Checkouts[i].Alias == alias {
			update(&p.Checkouts[i])
			return nil
		}
	}
	return statusError(409, "checkout %q no longer exists in dev pod %s", alias, p.ID)
}

// build starts the pod and prepares its workspace: optional clone and setup command,
// protected paths, and only then the network policy, because the setup command may use the
// internet.
func (s *service) build(ctx context.Context, id string, repo *repository, checkouts []resolvedCheckout) error {
	p, ok := s.pod(id)
	if !ok {
		return statusError(404, "dev pod %s does not exist", id)
	}
	tokens := map[string]string{"work-token": randomHex(24), "helper-token": randomHex(24)}
	labels := map[string]string{"app": "devpod-token", "devpod-id": id}
	if err := s.kube.ApplySecret(ctx, podName(id), labels, tokens); err != nil {
		return err
	}
	if err := s.kube.CreatePod(ctx, s.podSpecMulti(&p, repo, checkouts)); err != nil {
		return err
	}
	if err := s.waitReady(ctx, id); err != nil {
		return err
	}
	startCommit := ""
	if repo != nil {
		cloneReq := map[string]any{
			"url": repo.URL, "source_branch": p.SourceBranch, "work_branch": p.WorkBranch,
			"author_name": "Factory agent", "author_email": authorEmail,
			"read_only": p.ReadOnly,
		}
		if p.PRNumber > 0 {
			cloneReq["pr_number"] = p.PRNumber
		}
		if p.SourceCommit != "" {
			cloneReq["source_commit"] = p.SourceCommit
		}
		var opToken string
		if repo.GitHubInstallationID != nil {
			var tokErr error
			opToken, tokErr = s.repoToken(ctx, repo)
			if tokErr != nil {
				return fmt.Errorf("minting token for %s: %w", repo.Name, tokErr)
			}
			cloneReq["token"] = opToken
		}
		cloned, err := s.helper(ctx, id, "/clone", cloneReq)
		if err != nil {
			return fmt.Errorf("cloning %s: %s", repo.URL, scrubSecret(err.Error(), opToken))
		}
		startCommit = cloned.StartCommit
		if len(p.Checkouts) == 1 && p.Checkouts[0].Alias == checkoutDefault {
			p.Checkouts[0].StartCommit = startCommit
		}
		if strings.TrimSpace(repo.SetupCommand) != "" {
			out, runErr := s.runCommand(ctx, id, repo.SetupCommand, 600)
			if runErr != nil {
				return fmt.Errorf("running the setup command: %w", runErr)
			}
			if out.ExitCode != 0 {
				return fmt.Errorf("the setup command %q ended with exit code %d: %s", repo.SetupCommand, out.ExitCode, tail(out.Stdout+"\n"+out.Stderr, 2000))
			}
		}
	}
	if len(checkouts) > 0 {
		for i := range checkouts {
			checkout := &checkouts[i]
			cloneReq := map[string]any{
				"checkout": checkout.input.Alias, "url": checkout.repo.URL,
				"source_branch": checkout.input.SourceBranch, "work_branch": checkout.input.WorkBranch,
				"author_name": "Factory agent", "author_email": authorEmail, "read_only": checkout.input.ReadOnly,
			}
			if checkout.input.SourceCommit != "" {
				cloneReq["source_commit"] = checkout.input.SourceCommit
			}
			if checkout.repo.GitHubInstallationID != nil {
				token, tokenErr := s.repoToken(ctx, &checkout.repo)
				if tokenErr != nil {
					return fmt.Errorf("minting token for checkout %s: %w", checkout.input.Alias, tokenErr)
				}
				cloneReq["token"] = token
			} else if checkout.repo.Credential != credentialNone {
				cloneReq["credential_file"] = "/credentials/" + checkout.input.Alias + "/token"
			}
			cloned, cloneErr := s.helper(ctx, id, "/clone", cloneReq)
			if cloneErr != nil {
				return fmt.Errorf("cloning checkout %s: %w", checkout.input.Alias, cloneErr)
			}
			p.Checkouts[i].StartCommit = cloned.StartCommit
		}
		for i := range checkouts {
			checkout := &checkouts[i]
			if strings.TrimSpace(checkout.repo.SetupCommand) != "" {
				out, runErr := s.runCommand(ctx, id, "cd /workspace/"+checkout.input.Alias+" && "+checkout.repo.SetupCommand, 600)
				if runErr != nil {
					return fmt.Errorf("running setup for checkout %s: %w", checkout.input.Alias, runErr)
				}
				if out.ExitCode != 0 {
					return fmt.Errorf("checkout %s setup ended with exit code %d: %s", checkout.input.Alias, out.ExitCode, tail(out.Stdout+"\n"+out.Stderr, 2000))
				}
			}
			protected := append([]string(nil), checkout.input.Protected...)
			if checkout.input.ReadOnly && !contains(protected, "**") {
				protected = append(protected, "**")
			}
			if len(protected) > 0 {
				if _, protectErr := s.helper(ctx, id, "/protect", map[string]any{"checkout": checkout.input.Alias, "paths": protected}); protectErr != nil {
					return fmt.Errorf("protecting checkout %s: %w", checkout.input.Alias, protectErr)
				}
			}
		}
	}
	if p.ReadOnly && !contains(p.Protected, "**") {
		p.Protected = append(p.Protected, "**")
	}
	if len(p.Protected) > 0 {
		if _, err := s.helper(ctx, id, "/protect", map[string]any{"paths": p.Protected}); err != nil {
			return fmt.Errorf("protecting paths: %w", err)
		}
	}
	err := s.kube.ApplyNetworkPolicy(ctx, podName(id), s.networkPolicyMulti(id, repo, checkouts))
	if err != nil {
		return err
	}
	readyCheckouts := append([]podCheckout(nil), p.Checkouts...)
	readyProtected := append([]string(nil), p.Protected...)
	_, err = s.change(ctx, id, func(p *devPod) error {
		p.State, p.StartCommit, p.LastActivity = stateReady, startCommit, s.now()
		p.Checkouts = readyCheckouts
		p.Protected = readyProtected
		return nil
	})
	return err
}

func tail(text string, n int) string {
	text = strings.TrimSpace(text)
	if len(text) > n {
		return "..." + text[len(text)-n:]
	}
	return text
}

// waitReady waits until both servers of the pod answer /healthz.
func (s *service) waitReady(ctx context.Context, id string) error {
	deadline := time.Now().Add(s.cfg.startTimeout)
	var last string
	for {
		info, err := s.kube.Pod(ctx, podName(id))
		switch {
		case err != nil:
			last = err.Error()
		case info.Phase == "Failed" || info.Phase == "Succeeded":
			return fmt.Errorf("the pod ended while starting (phase %s)", info.Phase)
		case info.IP == "":
			last = "the pod has no address yet (phase " + info.Phase + ")"
		default:
			s.forget(id)
			if err = s.healthy(ctx, id); err == nil {
				return nil
			}
			last = err.Error()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the pod did not answer within %s: %s", s.cfg.startTimeout, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.cfg.poll):
		}
	}
}

func (s *service) healthy(ctx context.Context, id string) error {
	for _, server := range []podServer{workServer, helperServer} {
		check, cancel := context.WithTimeout(ctx, s.cfg.devPodHealthTimeout)
		status, _, err := s.callPod(check, id, server, http.MethodGet, "/healthz", nil)
		cancel()
		if err != nil {
			return err
		}
		if status != 200 {
			return fmt.Errorf("dev pod server %s answered /healthz with status %d", server, status)
		}
	}
	return nil
}

// destroy deletes the pod and everything that belongs to it. The record stays when the pod
// could not be deleted, so the next sweep tries again.
func (s *service) destroy(ctx context.Context, id string) error {
	if err := s.kube.DeletePod(ctx, podName(id)); err != nil {
		return err
	}
	if err := s.kube.DeleteNetworkPolicy(ctx, podName(id)); err != nil {
		s.log.Warn("deleting a dev pod's network policy", "pod", id, "error", err)
	}
	if err := s.kube.DeleteSecret(ctx, podName(id)); err != nil {
		s.log.Warn("deleting a dev pod's token secret", "pod", id, "error", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.blobs.delete(ctx, podObject(id)); err != nil {
		return err
	}
	delete(s.pods, id)
	delete(s.conns, id)
	return nil
}

func (s *service) deletePod(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, ok := s.pod(id)
	if !ok {
		s.fail(w, 404, errors.New("this dev pod does not exist"))
		return
	}
	if p.ResourceKey != "" && len(s.heldBy(&p)) > 0 {
		s.fail(w, 409, fmt.Errorf("dev pod %s is held by a run; release its ownership before deleting it", id))
		return
	}
	if p.MutationOperation != "" {
		s.fail(w, 409, fmt.Errorf("dev pod %s still has mutation %q in flight", id, p.MutationOperation))
		return
	}
	if err := s.destroy(r.Context(), id); err != nil {
		s.fail(w, 502, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type runInput struct {
	Run string `json:"run"`
}

type resourceRunInput struct {
	ResourceKey string `json:"resource_key"`
	Run         string `json:"run"`
}

func (s *service) podByResource(key string) (devPod, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.pods {
		if p.ResourceKey == key {
			return p.copy(), true
		}
	}
	return devPod{}, false
}

func (s *service) releasePodByResource(w http.ResponseWriter, r *http.Request) {
	var in resourceRunInput
	if err := s.readJSON(w, r, &in); err != nil {
		s.fail(w, 400, err)
		return
	}
	if strings.TrimSpace(in.ResourceKey) == "" {
		s.fail(w, 400, errors.New("resource_key is required"))
		return
	}
	if !segment.MatchString(in.Run) {
		s.fail(w, 400, errors.New("run is required"))
		return
	}
	p, ok := s.podByResource(strings.TrimSpace(in.ResourceKey))
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	updated, err := s.change(r.Context(), p.ID, func(p *devPod) error {
		delete(p.Holds, in.Run)
		return nil
	})
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	writeJSON(w, 200, s.view(&updated, phaseOf(&updated, podInfo{Phase: "Running"}, true)))
}

func (s *service) stopPodByResource(w http.ResponseWriter, r *http.Request) {
	var in resourceRunInput
	if err := s.readJSON(w, r, &in); err != nil {
		s.fail(w, 400, err)
		return
	}
	if strings.TrimSpace(in.ResourceKey) == "" {
		s.fail(w, 400, errors.New("resource_key is required"))
		return
	}
	if !segment.MatchString(in.Run) {
		s.fail(w, 400, errors.New("run is required"))
		return
	}
	p, ok := s.podByResource(strings.TrimSpace(in.ResourceKey))
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if p.MutationOperation != "" {
		s.fail(w, 409, fmt.Errorf("dev pod %s still has mutation %q in flight", p.ID, p.MutationOperation))
		return
	}
	for held := range p.Holds {
		if held != in.Run {
			s.fail(w, 409, fmt.Errorf("dev pod %s is still held by run %s", p.ID, held))
			return
		}
	}
	if err := s.destroy(r.Context(), p.ID); err != nil {
		s.fail(w, 502, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *service) holdPod(w http.ResponseWriter, r *http.Request) {
	var in runInput
	if err := s.readJSON(w, r, &in); err != nil {
		s.fail(w, 400, err)
		return
	}
	if !segment.MatchString(in.Run) {
		s.fail(w, 400, errors.New("run is required"))
		return
	}
	p, err := s.change(r.Context(), r.PathValue("id"), func(p *devPod) error {
		if p.Holds == nil {
			p.Holds = map[string]time.Time{}
		}
		p.Holds[in.Run] = s.now()
		if !contains(p.Users, in.Run) {
			p.Users = append(p.Users, in.Run)
		}
		return nil
	})
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	writeJSON(w, 200, s.view(&p, phaseOf(&p, podInfo{Phase: "Running"}, true)))
}

// releasePod ends a run's hold. Releasing a pod that is gone already is not an error.
func (s *service) releasePod(w http.ResponseWriter, r *http.Request) {
	var in runInput
	if err := s.readJSON(w, r, &in); err != nil {
		s.fail(w, 400, err)
		return
	}
	if _, ok := s.pod(r.PathValue("id")); !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	p, err := s.change(r.Context(), r.PathValue("id"), func(p *devPod) error {
		delete(p.Holds, in.Run)
		return nil
	})
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	writeJSON(w, 200, s.view(&p, phaseOf(&p, podInfo{Phase: "Running"}, true)))
}

// sweepLoop looks for pods to delete at the configured interval.
func (s *service) sweepLoop(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.sweep)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sweep(ctx)
		}
	}
}

// sweep deletes the pods no run holds and no agent used for their idle time, clears away
// pods whose creation was cut off, and brings records and cluster back in line.
func (s *service) sweep(ctx context.Context) {
	s.mu.Lock()
	if !s.loaded {
		s.mu.Unlock()
		return
	}
	pods := make([]devPod, 0, len(s.pods))
	for _, p := range s.pods {
		pods = append(pods, p.copy())
	}
	s.mu.Unlock()
	now := s.now()
	infos, listErr := s.kube.Pods(ctx, podSelector)
	inCluster := map[string]bool{}
	for _, info := range infos {
		inCluster[info.Name] = true
	}
	known := map[string]bool{}
	for i := range pods {
		p := &pods[i]
		known[podName(p.ID)] = true
		reason := ""
		ttl := s.timeoutDuration(p)
		mode := s.effectiveTimeoutMode(p)
		switch {
		case p.State == stateNew && now.Sub(p.Created) > s.cfg.startTimeout+s.cfg.devPodStaleCreationGrace:
			reason = "its creation was cut off"
		case p.State == stateReady && listErr == nil && !inCluster[podName(p.ID)]:
			reason = "its pod no longer exists"
		case p.State == stateReady && mode == timeoutModeAfterStart && now.Sub(p.Created) > ttl:
			reason = "its timeout after start (" + ttl.String() + ") expired"
		case p.State == stateReady && mode == timeoutModeSinceLastUsage && len(s.heldBy(p)) == 0 && now.Sub(p.LastActivity) > ttl:
			reason = "no run holds it and no agent used it for " + ttl.String()
		}
		if reason == "" {
			continue
		}
		if err := s.destroy(ctx, p.ID); err != nil {
			s.log.Warn("deleting a dev pod failed", "pod", p.ID, "error", err)
			continue
		}
		s.log.Info("dev pod deleted", "pod", p.ID, "repository", p.Repository, "reason", reason)
	}
	// A pod without a record cannot be used by anyone.
	for _, info := range infos {
		if !known[info.Name] && !info.Deleting && !s.recorded(info.Name) {
			if err := s.kube.DeletePod(ctx, info.Name); err != nil {
				s.log.Warn("deleting a dev pod without a record failed", "pod", info.Name, "error", err)
			}
		}
	}
}

// recorded reports whether a pod of the cluster has a record by now; a creation may have
// added one after the sweep took its copy.
func (s *service) recorded(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.pods[strings.TrimPrefix(name, "devpod-")]
	return ok
}
