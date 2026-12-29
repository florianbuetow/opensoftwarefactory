package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

import "opensoftwarefactory/orchestrator/pipeline"

const (
	bindingPrefix = "intake-bindings"
	sourceFactory = "factory"
	sourceGitHub  = "github"
)

var (
	intakeIDPattern          = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	repositoryNamePattern    = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?$`)
	integrationInstanceIDPat = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	workflowNamePattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)*$`)
)

var supportedGitHubEventTypes = map[string]bool{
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

var supportedIntegrationEventTypes = map[string]map[string]bool{
	"gitlab":    providerIntegrationEventTypes(),
	"forgejo":   providerIntegrationEventTypes(),
	"gitea":     providerIntegrationEventTypes(),
	"bitbucket": providerIntegrationEventTypes(),
	"azure":     providerIntegrationEventTypes(),
	"linear": {
		"issue.created":       true,
		"issue.updated":       true,
		"issue.state_changed": true,
		"issue.labeled":       true,
		"comment.created":     true,
		"mention":             true,
	},
	"jira": {
		"issue.created":      true,
		"issue.updated":      true,
		"issue.transitioned": true,
		"comment.created":    true,
		"mention":            true,
	},
	"confluence": {
		"page.created":    true,
		"page.updated":    true,
		"comment.created": true,
		"mention":         true,
	},
	"slack": {
		"message.created": true,
		"mention":         true,
		"thread.reply":    true,
		"reaction.added":  true,
	},
	"telegram": {
		"message.created": true,
		"command":         true,
		"mention":         true,
		"callback_query":  true,
	},
	"discord": {
		"message.created": true,
		"mention":         true,
		"thread.created":  true,
		"reaction.added":  true,
	},
	"twitch": {
		"chat.message": true,
		"chat.command": true,
		"chat.mention": true,
	},
}

func providerIntegrationEventTypes() map[string]bool {
	return map[string]bool{
		"push":                   true,
		"change_request.opened":  true,
		"change_request.updated": true,
		"comment.created":        true,
	}
}

func isGitProviderSource(source string) bool {
	switch source {
	case "gitlab", "forgejo", "gitea", "bitbucket", "azure":
		return true
	default:
		return false
	}
}

// GitHubIntakeFilter narrows a source:"github" intake binding to specific connected
// repositories, normalized GitHub event types, optional labels, branches, and noise guards.
type GitHubIntakeFilter struct {
	IgnoreBots    *bool    `json:"ignore_bots,omitempty"`
	IgnoreDrafts  *bool    `json:"ignore_drafts,omitempty"`
	MentionHandle string   `json:"mention_handle,omitempty"`
	Repositories  []string `json:"repositories"`
	EventTypes    []string `json:"event_types"`
	Labels        []string `json:"labels,omitempty"`
	Branches      []string `json:"branches,omitempty"`
}

// IntegrationIntakeFilter narrows an external integration binding to specific configured
// connector instances, event types, scopes, labels, states, roles, and mentions/commands.
type IntegrationIntakeFilter struct {
	IgnoreBots    *bool    `json:"ignore_bots,omitempty"`
	MentionHandle string   `json:"mention_handle,omitempty"`
	CommandPrefix string   `json:"command_prefix,omitempty"`
	Instances     []string `json:"instances"`
	EventTypes    []string `json:"event_types"`
	Scopes        []string `json:"scopes,omitempty"`
	Labels        []string `json:"labels,omitempty"`
	States        []string `json:"states,omitempty"`
	AllowedRoles  []string `json:"allowed_roles,omitempty"`
}

// IntakeBinding starts a pinned workflow version when a matching Factory, GitHub, or
// external integration event arrives.
type IntakeBinding struct {
	GitHub          *GitHubIntakeFilter      `json:"github,omitempty"`
	Integration     *IntegrationIntakeFilter `json:"integration,omitempty"`
	ID              string                   `json:"id"`
	Revision        string                   `json:"revision"`
	Name            string                   `json:"name"`
	Source          string                   `json:"source"`
	Workflow        string                   `json:"workflow"`
	Description     string                   `json:"description,omitempty"`
	SourceWorkflows []string                 `json:"source_workflows"`
	Outcomes        []string                 `json:"outcomes"`
	WorkflowVersion int                      `json:"workflow_version"`
	Enabled         bool                     `json:"enabled"`
}

type bindingStatus struct {
	LastAccepted time.Time `json:"last_accepted,omitempty"`
	LastError    string    `json:"last_error,omitempty"`
	Pending      uint64    `json:"pending"`
}

type factoryWorkflowEvent struct {
	OccurredAt        time.Time `json:"occurred_at"`
	ID                string    `json:"id"`
	Type              string    `json:"type"`
	TraceID           string    `json:"trace_id"`
	ExecutionID       string    `json:"execution_id"`
	ParentExecutionID string    `json:"parent_execution_id,omitempty"`
	Workflow          string    `json:"workflow"`
	Status            string    `json:"status"`
	SchemaVersion     int       `json:"schema_version"`
	WorkflowVersion   int       `json:"workflow_version"`
}

type githubIntakeEvent struct {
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

type integrationEventActor struct {
	ID    string   `json:"id,omitempty"`
	Name  string   `json:"name,omitempty"`
	Roles []string `json:"roles,omitempty"`
	IsBot bool     `json:"is_bot,omitempty"`
}

type integrationEventTarget struct {
	Workspace string `json:"team_or_workspace,omitempty"`
	Project   string `json:"project_or_space,omitempty"`
	Channel   string `json:"channel_or_chat,omitempty"`
	ThreadID  string `json:"thread_id,omitempty"`
	ItemID    string `json:"issue_key_or_page_id,omitempty"`
	URL       string `json:"url,omitempty"`
}

type integrationIntakeEvent struct {
	OccurredAt    time.Time              `json:"occurred_at"`
	EventID       string                 `json:"event_id"`
	Kind          string                 `json:"kind"`
	InstanceID    string                 `json:"instance_id"`
	EventType     string                 `json:"event_type"`
	Title         string                 `json:"title,omitempty"`
	Body          string                 `json:"body,omitempty"`
	Instruction   string                 `json:"instruction,omitempty"`
	State         string                 `json:"state,omitempty"`
	Target        integrationEventTarget `json:"target"`
	Labels        []string               `json:"labels,omitempty"`
	Raw           json.RawMessage        `json:"raw,omitempty"`
	Actor         integrationEventActor  `json:"actor"`
	SchemaVersion int                    `json:"schema_version"`
}

type intakeBlobStore interface {
	pipeline.Store
	pipeline.ConditionalStore
	List(ctx context.Context, prefix string) (dirs, objects []string, err error)
	Delete(ctx context.Context, id string) error
}

type intakeJetStream interface {
	Stream(ctx context.Context, stream string) (jetstream.Stream, error)
	Consumer(ctx context.Context, stream, consumer string) (jetstream.Consumer, error)
	DeleteConsumer(ctx context.Context, stream, consumer string) error
}

type intakeService struct {
	authority         *server
	blobs             intakeBlobStore
	js                intakeJetStream
	submit            func(ctx context.Context, req *intakeRunRequest) (intakeRunResult, int, error)
	log               *slog.Logger
	bindings          map[string]IntakeBinding
	status            map[string]bindingStatus
	workflowStream    string
	githubStream      string
	integrationStream string
	maxBodyBytes      int64
	tickInterval      time.Duration
	ackWait           time.Duration
	fetchMaxWait      time.Duration
	fetchBatchSize    int
	mu                sync.Mutex
	bindingMu         sync.Mutex
	loaded            bool
}

func newIntakeService(
	blobs intakeBlobStore,
	js intakeJetStream,
	submit func(ctx context.Context, req *intakeRunRequest) (intakeRunResult, int, error),
	log *slog.Logger,
	workflowStream, githubStream, integrationStream string,
	maxBodyBytes int64,
	settings intakeSettings,
) *intakeService {
	return &intakeService{
		blobs:             blobs,
		js:                js,
		submit:            submit,
		log:               log,
		workflowStream:    workflowStream,
		githubStream:      githubStream,
		integrationStream: integrationStream,
		maxBodyBytes:      maxBodyBytes,
		tickInterval:      settings.TickInterval,
		ackWait:           settings.AckWait,
		fetchMaxWait:      settings.FetchMaxWait,
		fetchBatchSize:    settings.FetchBatchSize,
		bindings:          map[string]IntakeBinding{},
		status:            map[string]bindingStatus{},
	}
}

func bindingObject(id string) string { return bindingPrefix + "/" + id + ".json" }

func durableBindingName(id string) string {
	sum := sha256.Sum256([]byte(id))
	return "factory-intake-" + hex.EncodeToString(sum[:8])
}

func pendingEvents(info *jetstream.ConsumerInfo) uint64 {
	pending := info.NumPending
	if info.NumAckPending > 0 {
		pending += uint64(info.NumAckPending)
	}
	return pending
}

func validateBinding(b *IntakeBinding) error {
	if !intakeIDPattern.MatchString(b.ID) {
		return errors.New("id must be a safe non-empty identifier")
	}
	if strings.TrimSpace(b.Name) == "" {
		return errors.New("name is required")
	}
	if !workflowNamePattern.MatchString(b.Workflow) || b.WorkflowVersion < 1 {
		return errors.New("workflow must be a full grouped name and workflow_version must be positive")
	}
	switch b.Source {
	case sourceFactory:
		if len(b.SourceWorkflows) == 0 || len(b.Outcomes) == 0 {
			return errors.New("source_workflows and outcomes must be explicit non-empty filters")
		}
		for _, name := range b.SourceWorkflows {
			if !workflowNamePattern.MatchString(name) {
				return fmt.Errorf("invalid source workflow %q", name)
			}
		}
		validOutcome := map[string]bool{"completed": true, "failed": true, "cancelled": true, "blocked": true, "terminated": true, "timed_out": true}
		for _, outcome := range b.Outcomes {
			if !validOutcome[outcome] {
				return fmt.Errorf("invalid outcome %q", outcome)
			}
		}
		return nil
	case sourceGitHub:
		if b.GitHub == nil || len(b.GitHub.Repositories) == 0 || len(b.GitHub.EventTypes) == 0 {
			return errors.New("github.repositories and github.event_types must be explicit non-empty filters")
		}
		for _, repoName := range b.GitHub.Repositories {
			if !repositoryNamePattern.MatchString(repoName) {
				return fmt.Errorf("invalid github repository %q", repoName)
			}
		}
		for _, eventType := range b.GitHub.EventTypes {
			if !supportedGitHubEventTypes[eventType] {
				return fmt.Errorf("invalid github event type %q", eventType)
			}
		}
		return nil
	default:
		allowedEvents, ok := supportedIntegrationEventTypes[b.Source]
		if !ok {
			return errors.New(`source must be "factory", a supported Git provider, or a configured integration kind`)
		}
		if b.Integration == nil || len(b.Integration.Instances) == 0 || len(b.Integration.EventTypes) == 0 {
			return errors.New("integration.instances and integration.event_types must be explicit non-empty filters")
		}
		for _, instanceID := range b.Integration.Instances {
			valid := integrationInstanceIDPat.MatchString(instanceID)
			if isGitProviderSource(b.Source) {
				valid = repositoryNamePattern.MatchString(instanceID)
			}
			if !valid {
				return fmt.Errorf("invalid integration instance %q", instanceID)
			}
		}
		for _, eventType := range b.Integration.EventTypes {
			if !allowedEvents[eventType] {
				return fmt.Errorf("invalid %s event type %q", b.Source, eventType)
			}
		}
		return nil
	}
}

func createsCycle(bindings []IntakeBinding, candidate *IntakeBinding) bool {
	if candidate.Source != "" && candidate.Source != sourceFactory {
		return false
	}
	edges := map[string][]string{}
	add := func(b *IntakeBinding) {
		if (b.Source != "" && b.Source != sourceFactory) || (b.ID == candidate.ID && b.ID != "" && b.Revision != candidate.Revision) {
			return
		}
		for _, source := range b.SourceWorkflows {
			edges[source] = append(edges[source], b.Workflow)
		}
	}
	for i := range bindings {
		add(&bindings[i])
	}
	add(candidate)
	for _, source := range candidate.SourceWorkflows {
		seen := map[string]bool{}
		var visit func(string) bool
		visit = func(at string) bool {
			if at == source {
				return true
			}
			if seen[at] {
				return false
			}
			seen[at] = true
			for _, next := range edges[at] {
				if visit(next) {
					return true
				}
			}
			return false
		}
		if visit(candidate.Workflow) {
			return true
		}
	}
	return false
}

func (s *intakeService) streamForBinding(b *IntakeBinding) string {
	if b == nil {
		return s.workflowStream
	}
	switch b.Source {
	case "", sourceFactory:
		return s.workflowStream
	case sourceGitHub:
		return s.githubStream
	default:
		return s.integrationStream
	}
}

func bindingFilterSubjects(b *IntakeBinding) []string {
	if b == nil {
		return []string{"factory.workflow.started", "factory.workflow.finished"}
	}
	switch b.Source {
	case "", sourceFactory:
		return []string{"factory.workflow.started", "factory.workflow.finished"}
	case sourceGitHub:
		return []string{"factory.github.>"}
	default:
		return []string{"integrations." + b.Source + ".>"}
	}
}

func (s *intakeService) loadBindings(ctx context.Context) ([]IntakeBinding, error) {
	_, ids, err := s.blobs.List(ctx, bindingPrefix)
	if err != nil {
		return nil, err
	}
	out := make([]IntakeBinding, 0, len(ids))
	for _, id := range ids {
		data, revision, err := s.blobs.GetWithRevision(ctx, id)
		if err != nil {
			return nil, err
		}
		var b IntakeBinding
		if err := json.Unmarshal(data, &b); err != nil {
			return nil, err
		}
		b.Revision = revision
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *intakeService) snapshotBindings() []IntakeBinding {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]IntakeBinding, 0, len(s.bindings))
	for k := range s.bindings {
		out = append(out, s.bindings[k])
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (s *intakeService) setLoadedBindings(list []IntakeBinding) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bindings = make(map[string]IntakeBinding, len(list))
	for i := range list {
		s.bindings[list[i].ID] = list[i]
	}
	s.loaded = true
}

func (s *intakeService) listBindingsHandler(w http.ResponseWriter, r *http.Request) {
	bindings, err := s.loadBindings(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	s.setLoadedBindings(bindings)
	writeJSON(w, http.StatusOK, bindings)
}

func (s *intakeService) getBindingHandler(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	data, revision, err := s.blobs.GetWithRevision(r.Context(), bindingObject(id))
	if errors.Is(err, pipeline.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "binding not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	var b IntakeBinding
	if json.Unmarshal(data, &b) != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "stored binding is invalid"})
		return
	}
	b.Revision = revision
	writeJSON(w, http.StatusOK, b)
}

func (s *intakeService) postBindingHandler(w http.ResponseWriter, r *http.Request) {
	var b IntakeBinding
	if err := s.decodeBinding(w, r, &b); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if strings.TrimSpace(b.ID) != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id must not be set when creating a binding"})
		return
	}
	id, err := newRunID()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("generating binding id: %v", err)})
		return
	}
	s.saveBinding(w, r, id, &b, http.StatusCreated, "factory/binding_create")
}

func (s *intakeService) putBindingHandler(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var b IntakeBinding
	if err := s.decodeBinding(w, r, &b); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.saveBinding(w, r, id, &b, http.StatusOK, "factory/binding_update")
}

func (s *intakeService) decodeBinding(w http.ResponseWriter, r *http.Request, out *IntakeBinding) error {
	if s.maxBodyBytes <= 0 {
		return errors.New("http max_body_bytes must be positive")
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.maxBodyBytes))
	if err != nil {
		return fmt.Errorf("the request body cannot be read: %w", err)
	}
	if strings.TrimSpace(string(data)) == "" {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("the request body is not valid JSON: %w", err)
	}
	return nil
}

func (s *intakeService) saveBinding(w http.ResponseWriter, r *http.Request, id string, b *IntakeBinding, statusCode int, tool string) {
	s.bindingMu.Lock()
	defer s.bindingMu.Unlock()
	b.ID = id
	if err := validateBinding(b); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if s.authority != nil {
		caller, authorized := s.authority.requireFactoryCaller(w, r, tool)
		if !authorized {
			return
		}
		if caller != nil {
			cfg, configErr := s.authority.config()
			if configErr != nil {
				s.authority.fail(w, http.StatusInternalServerError, configErr)
				return
			}
			def, found := cfg.find(b.Workflow, b.WorkflowVersion)
			if !found {
				s.authority.fail(w, http.StatusUnprocessableEntity, errors.New("pinned workflow not found"))
				return
			}
			if authorityErr := s.authority.callerMayRun(r.Context(), caller, cfg, &def); authorityErr != nil {
				s.authority.fail(w, http.StatusForbidden, authorityErr)
				return
			}
		}
	}
	all, err := s.loadBindings(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	var current *IntakeBinding
	filtered := make([]IntakeBinding, 0, len(all))
	for i := range all {
		if all[i].ID == id {
			current = &all[i]
		} else {
			filtered = append(filtered, all[i])
		}
	}
	if createsCycle(filtered, b) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "binding creates an automatic workflow trigger cycle"})
		return
	}
	create := current == nil
	if !create && (b.Revision == "" || b.Revision != current.Revision) {
		writeJSON(w, http.StatusPreconditionFailed, map[string]string{"error": "binding revision is stale"})
		return
	}
	source := configReference{Kind: "binding", Name: id, Version: "v1"}
	targets := []configReference{{Kind: configurationWorkflowKind, Name: b.Workflow, Version: fmt.Sprintf("v%d", b.WorkflowVersion)}}
	previousTargets := []configReference{}
	if current != nil {
		previousTargets = []configReference{{Kind: configurationWorkflowKind, Name: current.Workflow, Version: fmt.Sprintf("v%d", current.WorkflowVersion)}}
	}
	if s.authority != nil {
		if syncErr := s.authority.syncConfigReferences(r.Context(), source, targets); syncErr != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": syncErr.Error()})
			return
		}
	}
	requestedRevision := b.Revision
	b.Revision = ""
	streamName := s.streamForBinding(b)
	provisioned := false
	if create && s.js != nil {
		if err = s.provisionBindingConsumer(r.Context(), b); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": fmt.Sprintf("provisioning binding checkpoint: %v", err)})
			return
		}
		provisioned = true
	}
	encoded, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	var revision string
	if create {
		revision, err = s.blobs.PutIfAbsent(r.Context(), bindingObject(id), encoded, pipeline.Meta{Creator: "orchestrator"})
	} else {
		revision, err = s.blobs.PutIfMatch(r.Context(), bindingObject(id), encoded, pipeline.Meta{Creator: "orchestrator"}, requestedRevision)
	}
	if errors.Is(err, pipeline.ErrPreconditionFailed) {
		if s.authority != nil {
			s.restoreBindingReferences(r.Context(), source, previousTargets)
		}
		if provisioned {
			if delErr := s.js.DeleteConsumer(r.Context(), streamName, durableBindingName(id)); delErr != nil && !errors.Is(delErr, jetstream.ErrConsumerNotFound) && s.log != nil {
				s.log.Warn("rolling back provisioned intake consumer failed", "binding", id, "error", delErr)
			}
		}
		writeJSON(w, http.StatusPreconditionFailed, map[string]string{"error": "binding revision is stale"})
		return
	}
	if err != nil {
		if s.authority != nil {
			s.restoreBindingReferences(r.Context(), source, previousTargets)
		}
		if provisioned {
			if delErr := s.js.DeleteConsumer(r.Context(), streamName, durableBindingName(id)); delErr != nil && !errors.Is(delErr, jetstream.ErrConsumerNotFound) && s.log != nil {
				err = errors.Join(err, delErr)
			}
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	b.Revision = revision
	s.mu.Lock()
	s.bindings[b.ID] = *b
	s.loaded = true
	s.mu.Unlock()
	writeJSON(w, statusCode, b)
}

func (s *intakeService) deleteBindingHandler(w http.ResponseWriter, r *http.Request) {
	s.bindingMu.Lock()
	defer s.bindingMu.Unlock()
	id := r.PathValue("id")
	data, _, readErr := s.blobs.GetWithRevision(r.Context(), bindingObject(id))
	if readErr != nil && !errors.Is(readErr, pipeline.ErrNotFound) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": readErr.Error()})
		return
	}
	streamName := s.workflowStream
	if readErr == nil {
		var existing IntakeBinding
		if err := json.Unmarshal(data, &existing); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "stored binding is invalid"})
			return
		}
		streamName = s.streamForBinding(&existing)
	}
	if err := s.blobs.Delete(r.Context(), bindingObject(id)); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	if s.js != nil {
		if err := s.js.DeleteConsumer(r.Context(), streamName, durableBindingName(id)); err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
			return
		}
	}
	s.mu.Lock()
	delete(s.bindings, id)
	delete(s.status, id)
	s.mu.Unlock()
	if s.authority != nil {
		if err := s.authority.syncConfigReferences(r.Context(), configReference{Kind: "binding", Name: id, Version: "v1"}, nil); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *intakeService) restoreBindingReferences(ctx context.Context, source configReference, targets []configReference) {
	if err := s.authority.syncConfigReferences(context.WithoutCancel(ctx), source, targets); err != nil && s.log != nil {
		s.log.Warn("restoring binding references failed", "binding_id", source.Name, "error", err)
	}
}

func (s *intakeService) bindingStatusHandler(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	data, _, err := s.blobs.GetWithRevision(r.Context(), bindingObject(id))
	if errors.Is(err, pipeline.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "binding not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	var b IntakeBinding
	if err := json.Unmarshal(data, &b); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "stored binding is invalid"})
		return
	}
	streamName := s.streamForBinding(&b)
	s.mu.Lock()
	status := s.status[id]
	s.mu.Unlock()
	if s.js != nil {
		consumer, consumerErr := s.js.Consumer(r.Context(), streamName, durableBindingName(id))
		if consumerErr == nil {
			if info, infoErr := consumer.Info(r.Context()); infoErr == nil {
				status.Pending = pendingEvents(info)
			} else {
				status.LastError = infoErr.Error()
			}
		} else if !errors.Is(consumerErr, jetstream.ErrConsumerNotFound) {
			status.LastError = consumerErr.Error()
		}
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *intakeService) run(ctx context.Context) {
	if s.js == nil {
		return
	}
	ticker := time.NewTicker(s.tickInterval)
	defer ticker.Stop()
	for {
		s.consumeBindings(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *intakeService) consumeBindings(ctx context.Context) {
	s.mu.Lock()
	loaded := s.loaded
	s.mu.Unlock()
	if !loaded {
		list, err := s.loadBindings(ctx)
		if err != nil {
			if s.log != nil {
				s.log.Warn("loading intake bindings failed", "error", err)
			}
			return
		}
		s.setLoadedBindings(list)
	}
	bindings := s.snapshotBindings()
	for i := range bindings {
		b := &bindings[i]
		if err := s.provisionBindingConsumer(ctx, b); err != nil {
			s.setBindingError(b.ID, err)
			continue
		}
		if !b.Enabled {
			if consumer, err := s.js.Consumer(ctx, s.streamForBinding(b), durableBindingName(b.ID)); err == nil {
				if info, infoErr := consumer.Info(ctx); infoErr == nil {
					s.setBindingPending(b.ID, pendingEvents(info))
				}
			}
			continue
		}
		if err := s.consumeBinding(ctx, b); err != nil {
			s.setBindingError(b.ID, err)
		}
	}
}

func (s *intakeService) consumeBinding(ctx context.Context, b *IntakeBinding) error {
	streamName := s.streamForBinding(b)
	consumer, err := s.js.Consumer(ctx, streamName, durableBindingName(b.ID))
	if err != nil {
		return err
	}
	if s.fetchBatchSize <= 0 {
		return errors.New("intake fetch_batch_size must be positive")
	}
	if s.fetchMaxWait <= 0 {
		return errors.New("intake fetch_max_wait_ms must be positive")
	}
	batch, err := consumer.Fetch(s.fetchBatchSize, jetstream.FetchMaxWait(s.fetchMaxWait))
	if err != nil {
		return err
	}
	for msg := range batch.Messages() {
		eventID, matched, ok := matchBindingMessage(b, msg.Data())
		if !ok {
			s.setBindingError(b.ID, errors.New("unparsable event message on intake stream"))
			if termErr := msg.Term(); termErr != nil {
				return termErr
			}
			continue
		}
		if !matched {
			if ackErr := msg.Ack(); ackErr != nil {
				return ackErr
			}
			continue
		}
		if err := s.submitBindingEvent(ctx, b, eventID, msg.Data()); err != nil {
			if nakErr := msg.NakWithDelay(time.Second); nakErr != nil {
				return errors.Join(err, nakErr)
			}
			return err
		}
		if err := msg.DoubleAck(ctx); err != nil {
			return err
		}
		s.setBindingAccepted(b.ID)
	}
	if err := batch.Error(); err != nil && !errors.Is(err, jetstream.ErrNoMessages) {
		return err
	}
	if info, err := consumer.Info(ctx); err == nil {
		s.setBindingPending(b.ID, pendingEvents(info))
	}
	return nil
}

func (s *intakeService) submitBindingEvent(ctx context.Context, b *IntakeBinding, eventID string, raw []byte) error {
	encodedBinding, err := json.Marshal(b)
	if err != nil {
		return fmt.Errorf("marshaling intake binding: %w", err)
	}
	req := &intakeRunRequest{
		BindingID:       b.ID,
		EventID:         eventID,
		Workflow:        b.Workflow,
		WorkflowVersion: b.WorkflowVersion,
		BindingRevision: b.Revision,
		Event:           json.RawMessage(raw),
		Binding:         encodedBinding,
	}
	_, _, err = s.submit(ctx, req)
	return err
}

func (s *intakeService) provisionBindingConsumer(ctx context.Context, b *IntakeBinding) error {
	name := durableBindingName(b.ID)
	streamName := s.streamForBinding(b)
	if _, err := s.js.Consumer(ctx, streamName, name); err == nil {
		return nil
	} else if !errors.Is(err, jetstream.ErrConsumerNotFound) {
		return err
	}
	stream, err := s.js.Stream(ctx, streamName)
	if err != nil {
		return err
	}
	info, err := stream.Info(ctx)
	if err != nil {
		return err
	}
	start := info.State.LastSeq + 1
	if start == 0 {
		start = 1
	}
	_, err = stream.CreateConsumer(ctx, bindingConsumerConfigForWithAckWait(b, start, s.ackWait))
	return err
}

func bindingConsumerConfigForWithAckWait(b *IntakeBinding, start uint64, ackWait time.Duration) jetstream.ConsumerConfig {
	return jetstream.ConsumerConfig{
		Durable:        durableBindingName(b.ID),
		AckPolicy:      jetstream.AckExplicitPolicy,
		AckWait:        ackWait,
		FilterSubjects: bindingFilterSubjects(b),
		DeliverPolicy:  jetstream.DeliverByStartSequencePolicy,
		OptStartSeq:    start,
	}
}

func (s *intakeService) setBindingError(id string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.status[id]
	st.LastError = err.Error()
	s.status[id] = st
}

func (s *intakeService) setBindingAccepted(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.status[id]
	st.LastError = ""
	st.LastAccepted = time.Now().UTC()
	s.status[id] = st
}

func (s *intakeService) setBindingPending(id string, pending uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.status[id]
	st.Pending = pending
	s.status[id] = st
}

func matchBindingMessage(b *IntakeBinding, data []byte) (eventID string, matched, valid bool) {
	switch b.Source {
	case "", sourceFactory:
		var ev factoryWorkflowEvent
		if json.Unmarshal(data, &ev) != nil || ev.ID == "" {
			return "", false, false
		}
		return ev.ID, factoryBindingMatches(b, &ev), true
	case sourceGitHub:
		var ev githubIntakeEvent
		if json.Unmarshal(data, &ev) != nil || ev.SchemaVersion != 1 || ev.ID == "" {
			return "", false, false
		}
		return ev.ID, githubBindingMatches(b, &ev), true
	default:
		var ev integrationIntakeEvent
		if json.Unmarshal(data, &ev) != nil || ev.SchemaVersion != 1 || ev.EventID == "" {
			return "", false, false
		}
		return ev.EventID, integrationBindingMatches(b, &ev), true
	}
}

func factoryBindingMatches(binding *IntakeBinding, event *factoryWorkflowEvent) bool {
	if event.SchemaVersion != 1 {
		return false
	}
	if !slices.Contains(binding.SourceWorkflows, event.Workflow) {
		return false
	}
	if event.Type == "workflow.finished" && !slices.Contains(binding.Outcomes, event.Status) {
		return false
	}
	return event.Type == "workflow.finished"
}

func githubBindingMatches(binding *IntakeBinding, ev *githubIntakeEvent) bool {
	if binding == nil || binding.Source != sourceGitHub || binding.GitHub == nil || ev.SchemaVersion != 1 {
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

func integrationBindingMatches(binding *IntakeBinding, ev *integrationIntakeEvent) bool {
	if binding == nil || binding.Integration == nil || ev.SchemaVersion != 1 {
		return false
	}
	if ev.Kind != binding.Source {
		return false
	}
	filter := binding.Integration
	if !slices.Contains(filter.Instances, ev.InstanceID) {
		return false
	}
	if !slices.Contains(filter.EventTypes, ev.EventType) {
		return false
	}
	ignoreBots := filter.IgnoreBots == nil || *filter.IgnoreBots
	if ignoreBots && ev.Actor.IsBot {
		return false
	}
	if len(filter.Scopes) > 0 && !integrationScopeMatches(filter.Scopes, &ev.Target) {
		return false
	}
	if len(filter.Labels) > 0 && !anyFoldMatch(filter.Labels, ev.Labels) {
		return false
	}
	if len(filter.States) > 0 && !anyFoldMatch(filter.States, []string{ev.State}) {
		return false
	}
	if len(filter.AllowedRoles) > 0 && !anyFoldMatch(filter.AllowedRoles, ev.Actor.Roles) {
		return false
	}
	if handle := strings.TrimSpace(filter.MentionHandle); handle != "" {
		if !containsMentionHandle(ev.Title+"\n"+ev.Body, handle) {
			return false
		}
	}
	if prefix := strings.TrimSpace(filter.CommandPrefix); prefix != "" {
		body := strings.TrimSpace(ev.Body)
		if !strings.HasPrefix(strings.ToLower(body), strings.ToLower(prefix)) {
			return false
		}
	}
	return true
}

func integrationScopeMatches(scopes []string, target *integrationEventTarget) bool {
	have := []string{target.Workspace, target.Project, target.Channel}
	for _, want := range scopes {
		want = strings.TrimSpace(want)
		if want == "" {
			continue
		}
		for _, candidate := range have {
			if candidate != "" && strings.EqualFold(want, strings.TrimSpace(candidate)) {
				return true
			}
		}
	}
	return false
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

func githubBranchMatches(branches []string, ev *githubIntakeEvent) bool {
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

func connectIntakeNATS() (*nats.Conn, jetstream.JetStream, error) {
	user, err := requiredEnv("NATS_INTAKE_USER")
	if err != nil {
		return nil, nil, err
	}
	password, err := requiredEnv("NATS_INTAKE_PASSWORD")
	if err != nil {
		return nil, nil, err
	}
	natsURL, err := requiredEnv("NATS_URL")
	if err != nil {
		return nil, nil, err
	}
	nc, err := nats.Connect(natsURL, nats.UserInfo(user, password))
	if err != nil {
		return nil, nil, err
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, nil, err
	}
	return nc, js, nil
}
