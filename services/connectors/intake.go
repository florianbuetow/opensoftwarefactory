package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	bindingPrefix = "intake-bindings"
	sourceFactory = "factory"
)

var (
	intakeIDPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	workflowNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)*$`)
)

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

// IntakeBinding starts a pinned workflow version when a matching Factory or GitHub event arrives.
type IntakeBinding struct {
	GitHub          *GitHubIntakeFilter `json:"github,omitempty"`
	ID              string              `json:"id"`
	Revision        string              `json:"revision"`
	Name            string              `json:"name"`
	Source          string              `json:"source"`
	Workflow        string              `json:"workflow"`
	Description     string              `json:"description,omitempty"`
	SourceWorkflows []string            `json:"source_workflows"`
	Outcomes        []string            `json:"outcomes"`
	WorkflowVersion int                 `json:"workflow_version"`
	Enabled         bool                `json:"enabled"`
}

type bindingStatus struct {
	LastAccepted time.Time `json:"last_accepted,omitempty"`
	LastError    string    `json:"last_error,omitempty"`
	Pending      uint64    `json:"pending"`
}

func bindingObject(id string) string { return bindingPrefix + "/" + id + ".json" }

// pendingEvents counts the events a consumer still owes its binding: those not delivered yet
// and those delivered but not acknowledged.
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
	case kindGitHub:
		if b.GitHub == nil || len(b.GitHub.Repositories) == 0 || len(b.GitHub.EventTypes) == 0 {
			return errors.New("github.repositories and github.event_types must be explicit non-empty filters")
		}
		for _, repoName := range b.GitHub.Repositories {
			if !repositoryName.MatchString(repoName) {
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
		return errors.New(`source must be "factory" or "github"`)
	}
}

func (s *service) loadBindings(ctx context.Context) ([]IntakeBinding, error) {
	ids, err := s.blobs.list(ctx, bindingPrefix)
	if err != nil {
		return nil, err
	}
	out := make([]IntakeBinding, 0, len(ids))
	for _, id := range ids {
		data, revision, err := s.blobs.getWithRevision(ctx, id)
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

func (s *service) listIntakeBindings(w http.ResponseWriter, r *http.Request) {
	bindings, err := s.loadBindings(r.Context())
	if err != nil {
		s.fail(w, 503, err)
		return
	}
	writeJSON(w, 200, bindings)
}

func (s *service) getIntakeBinding(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	data, revision, err := s.blobs.getWithRevision(r.Context(), bindingObject(id))
	if errors.Is(err, errNotFound) {
		s.fail(w, 404, errors.New("binding not found"))
		return
	}
	if err != nil {
		s.fail(w, 503, err)
		return
	}
	var b IntakeBinding
	if json.Unmarshal(data, &b) != nil {
		s.fail(w, 500, errors.New("stored binding is invalid"))
		return
	}
	b.Revision = revision
	writeJSON(w, 200, b)
}

func (s *service) postIntakeBinding(w http.ResponseWriter, r *http.Request) {
	var b IntakeBinding
	if err := readJSON(w, r, &b); err != nil {
		s.fail(w, 400, err)
		return
	}
	if strings.TrimSpace(b.ID) != "" {
		s.fail(w, 400, errors.New("id must not be set when creating a binding"))
		return
	}
	id, err := uuid.NewV7()
	if err != nil {
		s.fail(w, 500, fmt.Errorf("generating binding id: %w", err))
		return
	}
	s.saveIntakeBinding(w, r, id.String(), &b, http.StatusCreated)
}

func (s *service) putIntakeBinding(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var b IntakeBinding
	if err := readJSON(w, r, &b); err != nil {
		s.fail(w, 400, err)
		return
	}
	s.saveIntakeBinding(w, r, id, &b, http.StatusOK)
}

func (s *service) saveIntakeBinding(w http.ResponseWriter, r *http.Request, id string, b *IntakeBinding, statusCode int) {
	s.bindingMu.Lock()
	defer s.bindingMu.Unlock()
	b.ID = id
	if err := validateBinding(b); err != nil {
		s.fail(w, 422, err)
		return
	}
	all, err := s.loadBindings(r.Context())
	if err != nil {
		s.fail(w, 503, err)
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
		s.fail(w, 422, errors.New("binding creates an automatic workflow trigger cycle"))
		return
	}
	create := current == nil
	if !create && (b.Revision == "" || b.Revision != current.Revision) {
		s.fail(w, 412, errors.New("binding revision is stale"))
		return
	}
	requestedRevision := b.Revision
	b.Revision = ""
	streamName := s.streamForBinding(b)
	provisioned := false
	if create {
		if err = s.provisionBindingConsumer(r.Context(), b); err != nil {
			s.fail(w, 503, fmt.Errorf("provisioning binding checkpoint: %w", err))
			return
		}
		provisioned = true
	}
	revision, err := s.blobs.putConditionalJSON(r.Context(), bindingObject(id), b, requestedRevision, create)
	if errors.Is(err, errPrecondition) {
		if provisioned {
			if delErr := s.js.DeleteConsumer(r.Context(), streamName, durableBindingName(id)); delErr != nil && !errors.Is(delErr, jetstream.ErrConsumerNotFound) {
				s.log.Warn("rolling back provisioned intake consumer failed", "binding", id, "error", delErr)
			}
		}
		s.fail(w, 412, errors.New("binding revision is stale"))
		return
	}
	if err != nil {
		if provisioned {
			if delErr := s.js.DeleteConsumer(r.Context(), streamName, durableBindingName(id)); delErr != nil && !errors.Is(delErr, jetstream.ErrConsumerNotFound) {
				err = errors.Join(err, delErr)
			}
		}
		s.fail(w, 503, err)
		return
	}
	b.Revision = revision
	writeJSON(w, statusCode, b)
}

func (s *service) deleteIntakeBinding(w http.ResponseWriter, r *http.Request) {
	s.bindingMu.Lock()
	defer s.bindingMu.Unlock()
	id := r.PathValue("id")
	streamName := s.eventStream
	if data, _, err := s.blobs.getWithRevision(r.Context(), bindingObject(id)); err == nil {
		var existing IntakeBinding
		if json.Unmarshal(data, &existing) == nil {
			streamName = s.streamForBinding(&existing)
		}
	}
	if err := s.blobs.delete(r.Context(), bindingObject(id)); err != nil {
		s.fail(w, 503, err)
		return
	}
	if err := s.js.DeleteConsumer(r.Context(), streamName, durableBindingName(id)); err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) {
		s.fail(w, 503, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *service) intakeBindingStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	data, _, err := s.blobs.getWithRevision(r.Context(), bindingObject(id))
	if errors.Is(err, errNotFound) {
		s.fail(w, 404, errors.New("binding not found"))
		return
	} else if err != nil {
		s.fail(w, 503, err)
		return
	}
	streamName := s.eventStream
	var b IntakeBinding
	if json.Unmarshal(data, &b) == nil {
		streamName = s.streamForBinding(&b)
	}
	s.intakeMu.Lock()
	status := s.intakeStatus[id]
	s.intakeMu.Unlock()
	if consumer, err := s.js.Consumer(r.Context(), streamName, durableBindingName(id)); err == nil {
		if info, infoErr := consumer.Info(r.Context()); infoErr == nil {
			status.Pending = pendingEvents(info)
		}
	}
	writeJSON(w, 200, status)
}

func durableBindingName(id string) string {
	sum := sha256.Sum256([]byte(id))
	return "factory-intake-" + hex.EncodeToString(sum[:8])
}

func (s *service) runIntake(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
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

func (s *service) consumeBindings(ctx context.Context) {
	bindings, err := s.loadBindings(ctx)
	if err != nil {
		s.log.Warn("loading intake bindings failed", "error", err)
		return
	}
	for i := range bindings {
		b := &bindings[i]
		if err := s.provisionBindingConsumer(ctx, b); err != nil {
			s.setBindingError(b.ID, err)
			continue
		}
		if !b.Enabled {
			if consumer, err := s.js.Consumer(ctx, s.streamForBinding(b), durableBindingName(b.ID)); err == nil {
				if info, infoErr := consumer.Info(ctx); infoErr == nil {
					s.intakeMu.Lock()
					st := s.intakeStatus[b.ID]
					st.Pending = pendingEvents(info)
					s.intakeStatus[b.ID] = st
					s.intakeMu.Unlock()
				}
			}
			continue
		}
		if err := s.consumeBinding(ctx, b); err != nil {
			s.setBindingError(b.ID, err)
		}
	}
}

func (s *service) streamForBinding(b *IntakeBinding) string {
	if b != nil && b.Source == kindGitHub {
		return s.githubEventStream
	}
	return s.eventStream
}

func bindingFilterSubjects(b *IntakeBinding) []string {
	if b != nil && b.Source == kindGitHub {
		return []string{"factory.github.>"}
	}
	return []string{"factory.workflow.started", "factory.workflow.finished"}
}

func (s *service) consumeBinding(ctx context.Context, b *IntakeBinding) error {
	streamName := s.streamForBinding(b)
	consumer, err := s.js.Consumer(ctx, streamName, durableBindingName(b.ID))
	if err != nil {
		return err
	}
	batch, err := consumer.Fetch(32, jetstream.FetchMaxWait(100*time.Millisecond))
	if err != nil {
		return err
	}
	for msg := range batch.Messages() {
		eventID, matched, ok := s.matchBindingMessage(b, msg.Data())
		if !ok {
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
		s.intakeMu.Lock()
		st := s.intakeStatus[b.ID]
		st.Pending = pendingEvents(info)
		s.intakeStatus[b.ID] = st
		s.intakeMu.Unlock()
	}
	return nil
}

func (s *service) matchBindingMessage(b *IntakeBinding, data []byte) (eventID string, matched, valid bool) {
	if b.Source == kindGitHub {
		var ev githubEvent
		if json.Unmarshal(data, &ev) != nil || ev.SchemaVersion != 1 || ev.ID == "" {
			return "", false, false
		}
		return ev.ID, githubBindingMatches(b, &ev), true
	}
	var ev factoryEvent
	if json.Unmarshal(data, &ev) != nil {
		return "", false, false
	}
	return ev.ID, bindingMatches(b, &ev), true
}

func (s *service) provisionBindingConsumer(ctx context.Context, b *IntakeBinding) error {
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
	_, err = stream.CreateConsumer(ctx, bindingConsumerConfigFor(b, start))
	return err
}

func bindingConsumerConfigFor(b *IntakeBinding, start uint64) jetstream.ConsumerConfig {
	return jetstream.ConsumerConfig{
		Durable: durableBindingName(b.ID), AckPolicy: jetstream.AckExplicitPolicy, AckWait: 30 * time.Second,
		FilterSubjects: bindingFilterSubjects(b), DeliverPolicy: jetstream.DeliverByStartSequencePolicy, OptStartSeq: start,
	}
}

func bindingConsumerConfig(id string, start uint64) jetstream.ConsumerConfig {
	return bindingConsumerConfigFor(&IntakeBinding{ID: id, Source: sourceFactory}, start)
}

func (s *service) setBindingError(id string, err error) {
	s.intakeMu.Lock()
	defer s.intakeMu.Unlock()
	st := s.intakeStatus[id]
	st.LastError = err.Error()
	s.intakeStatus[id] = st
}

func (s *service) setBindingAccepted(id string) {
	s.intakeMu.Lock()
	defer s.intakeMu.Unlock()
	st := s.intakeStatus[id]
	st.LastError = ""
	st.LastAccepted = time.Now().UTC()
	s.intakeStatus[id] = st
}
