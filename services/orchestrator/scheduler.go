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
	"strings"
	"sync"
	"time"
)

import "opensoftwarefactory/orchestrator/pipeline"

const (
	schedulePrefix      = "schedules"
	scheduleStatePrefix = "schedule-state"
	scheduleClaimPrefix = "schedule-claims"

	scheduleCreator = "scheduler"
	sourcePrefix    = "schedule:"

	missedSkip       = "skip"
	missedCatchupOne = "catchup_one"

	overlapSkip  = "skip"
	overlapAllow = "allow"

	cooldownFromStart  = "start"
	cooldownFromFinish = "finish"

	cooldownScopeSchedule = "schedule"
	cooldownScopeWorkflow = "workflow"

	inputModeEmpty    = "empty"
	inputModePrompt   = "prompt"
	inputModeArtifact = "artifact"

	triggerScheduled = "scheduled"
	triggerCatchup   = "catchup"
	triggerManual    = "manual"
	triggerSkipped   = "skipped"

	decisionStarted         = "started"
	decisionCatchup         = "catchup"
	decisionManual          = "manual"
	decisionSkippedCooldown = "skipped_cooldown"
	decisionSkippedOverlap  = "skipped_overlap"
	decisionSkippedMissed   = "skipped_missed"
	decisionError           = "error"

	runStateRunning = "Running"
	runStateSkipped = "Skipped"
	runStateError   = "Error"

	defaultTemplateName = "default"
)

// ScheduleInput defines how a scheduled workflow receives its initial input.
type ScheduleInput struct {
	Mode       string `json:"mode"`
	Prompt     string `json:"prompt,omitempty"`
	ArtifactID string `json:"artifact_id,omitempty"`
	Template   string `json:"template,omitempty"`
}

// Schedule defines a recurring workflow trigger.
type Schedule struct {
	ID                    string        `json:"id"`
	Revision              string        `json:"revision,omitempty"`
	Name                  string        `json:"name"`
	Workflow              string        `json:"workflow"`
	Cron                  string        `json:"cron"`
	Timezone              string        `json:"timezone"`
	MissedPolicy          string        `json:"missed_policy"`
	OverlapPolicy         string        `json:"overlap_policy"`
	Cooldown              string        `json:"cooldown"`
	CooldownFrom          string        `json:"cooldown_from"`
	CooldownScope         string        `json:"cooldown_scope"`
	Input                 ScheduleInput `json:"input"`
	WorkflowVersion       int           `json:"workflow_version"`
	Enabled               bool          `json:"enabled"`
	CooldownIncludeFailed bool          `json:"cooldown_include_failed"`
}

// ScheduleTick records one non-run decision or error for a schedule.
type ScheduleTick struct {
	EvaluatedAt time.Time `json:"evaluated_at"`
	DueAt       time.Time `json:"due_at,omitempty"`
	Kind        string    `json:"kind,omitempty"`
	Decision    string    `json:"decision"`
	Reason      string    `json:"reason,omitempty"`
	TraceID     string    `json:"trace_id,omitempty"`
}

// ScheduleState persists the durable scheduler cursor and recent tick log.
type ScheduleState struct {
	LastCheckedAt time.Time      `json:"last_checked_at,omitempty"`
	LastDueAt     time.Time      `json:"last_due_at,omitempty"`
	LastRunAt     time.Time      `json:"last_run_at,omitempty"`
	ScheduleID    string         `json:"schedule_id"`
	LastRunTrace  string         `json:"last_run_trace_id,omitempty"`
	LastDecision  string         `json:"last_decision,omitempty"`
	LastError     string         `json:"last_error,omitempty"`
	RecentTicks   []ScheduleTick `json:"recent_ticks,omitempty"`
	SchemaVersion int            `json:"schema_version"`
}

// ScheduleView pairs a stored schedule with its live state summary.
type ScheduleView struct {
	NextDueAt     *time.Time    `json:"next_due_at,omitempty"`
	LastRunStatus string        `json:"last_run_status,omitempty"`
	State         ScheduleState `json:"state"`
	Schedule
}

// ScheduleRunItem represents one entry in a schedule's recent runs timeline.
type ScheduleRunItem struct {
	Time     time.Time `json:"time"`
	DueAt    time.Time `json:"due_at,omitempty"`
	Finished time.Time `json:"finished,omitempty"`
	Kind     string    `json:"kind"`
	Decision string    `json:"decision"`
	Status   string    `json:"status"`
	TraceID  string    `json:"trace_id,omitempty"`
	Error    string    `json:"error,omitempty"`
	Reason   string    `json:"reason,omitempty"`
	Workflow string    `json:"workflow,omitempty"`
	Version  int       `json:"workflow_version,omitempty"`
}

type scheduleClaim struct {
	DueAt         time.Time `json:"due_at"`
	ClaimedAt     time.Time `json:"claimed_at"`
	ScheduleID    string    `json:"schedule_id"`
	TraceID       string    `json:"trace_id"`
	Kind          string    `json:"kind"`
	SchemaVersion int       `json:"schema_version"`
}

type sqldbRunRow struct {
	TraceID         string `json:"trace_id"`
	Workflow        string `json:"workflow"`
	Started         string `json:"started"`
	Finished        string `json:"finished"`
	Status          string `json:"status"`
	StartedBy       string `json:"started_by"`
	InputArtifact   string `json:"input_artifact"`
	Source          string `json:"source"`
	WorkflowVersion int    `json:"workflow_version"`
}

type schedulerStore interface {
	pipeline.Store
	pipeline.ConditionalStore
	BatchGet(ctx context.Context, ids []string) (map[string][]byte, error)
	List(ctx context.Context, prefix string) (dirs, objects []string, err error)
	Delete(ctx context.Context, id string) error
}

type schedulerService struct {
	server   *server
	store    schedulerStore
	now      func() time.Time
	locks    map[string]*sync.Mutex
	settings schedulerSettings
	locksMu  sync.Mutex
}

func newSchedulerService(srv *server, store schedulerStore, settings schedulerSettings) *schedulerService {
	return &schedulerService{
		server:   srv,
		store:    store,
		settings: settings,
		now:      func() time.Time { return time.Now().UTC() },
		locks:    map[string]*sync.Mutex{},
	}
}

func (s *schedulerService) lockFor(id string) *sync.Mutex {
	s.locksMu.Lock()
	defer s.locksMu.Unlock()
	mu, ok := s.locks[id]
	if !ok {
		mu = &sync.Mutex{}
		s.locks[id] = mu
	}
	return mu
}

func scheduleObject(id string) string {
	return schedulePrefix + "/" + id + ".json"
}

func scheduleStateObject(id string) string {
	return scheduleStatePrefix + "/" + id + ".json"
}

func scheduleClaimID(scheduleID string, dueAt time.Time) (string, error) {
	b, err := json.Marshal([]string{scheduleID, dueAt.UTC().Format(time.RFC3339)})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return scheduleClaimPrefix + "/" + hex.EncodeToString(sum[:]) + ".json", nil
}

func (s *schedulerService) run(ctx context.Context) {
	interval := s.settings.TickInterval
	if interval <= 0 {
		if s.server.logger != nil {
			s.server.logger.Error("scheduler disabled: tick_interval must be positive")
		}
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		s.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *schedulerService) tick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	schedules, err := s.loadSchedules(ctx)
	if err != nil {
		if s.server.logger != nil {
			s.server.logger.Warn("loading schedules failed", "error", err)
		}
		return
	}
	for i := range schedules {
		if ctx.Err() != nil {
			return
		}
		sched := &schedules[i]
		if evalErr := s.evaluateOne(ctx, sched); evalErr != nil && s.server.logger != nil {
			s.server.logger.Warn("schedule evaluation failed", "schedule_id", sched.ID, "name", sched.Name, "error", evalErr)
		}
	}
}

func (s *schedulerService) loadSchedules(ctx context.Context) ([]Schedule, error) {
	_, objects, err := s.store.List(ctx, schedulePrefix)
	if err != nil {
		return nil, err
	}
	out := make([]Schedule, 0, len(objects))
	for _, id := range objects {
		if !strings.HasSuffix(id, ".json") {
			continue
		}
		data, rev, err := s.store.GetWithRevision(ctx, id)
		if errors.Is(err, pipeline.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var sched Schedule
		if err := json.Unmarshal(data, &sched); err != nil {
			return nil, fmt.Errorf("decoding %s: %w", id, err)
		}
		sched.Revision = rev
		out = append(out, sched)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (s *schedulerService) loadState(ctx context.Context, id string) (st ScheduleState, rev string, exists bool, err error) {
	data, rev, err := s.store.GetWithRevision(ctx, scheduleStateObject(id))
	if errors.Is(err, pipeline.ErrNotFound) {
		return ScheduleState{SchemaVersion: 1, ScheduleID: id}, "", false, nil
	}
	if err != nil {
		return ScheduleState{}, "", false, err
	}
	if err = json.Unmarshal(data, &st); err != nil {
		return ScheduleState{}, "", false, fmt.Errorf("decoding schedule state %s: %w", id, err)
	}
	if st.SchemaVersion == 0 {
		st.SchemaVersion = 1
	}
	if st.ScheduleID == "" {
		st.ScheduleID = id
	}
	return st, rev, true, nil
}

func (s *schedulerService) saveState(ctx context.Context, st *ScheduleState, rev string, exists bool) error {
	if limit := s.settings.MaxHistoryEntries; limit > 0 && len(st.RecentTicks) > limit {
		st.RecentTicks = st.RecentTicks[:limit]
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if !exists {
		_, err = s.store.PutIfAbsent(ctx, scheduleStateObject(st.ScheduleID), data, pipeline.Meta{Creator: scheduleCreator})
		return err
	}
	_, err = s.store.PutIfMatch(ctx, scheduleStateObject(st.ScheduleID), data, pipeline.Meta{Creator: scheduleCreator}, rev)
	return err
}

func (s *schedulerService) prependTick(st *ScheduleState, tick *ScheduleTick) {
	st.RecentTicks = append([]ScheduleTick{*tick}, st.RecentTicks...)
	if limit := s.settings.MaxHistoryEntries; limit > 0 && len(st.RecentTicks) > limit {
		st.RecentTicks = st.RecentTicks[:limit]
	}
}

// loadTimezone resolves the IANA timezone a schedule names. There is no default: an empty
// name, which time.LoadLocation would read as UTC, and "Local", the host's zone, are refused.
func loadTimezone(name string) (*time.Location, error) {
	tz := strings.TrimSpace(name)
	if tz == "" {
		return nil, errors.New("timezone is required")
	}
	if tz == "Local" {
		return nil, errors.New("timezone must be an IANA name, not Local")
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("invalid timezone %q: %w", tz, err)
	}
	return loc, nil
}

func (s *schedulerService) normalizeAndValidate(ctx context.Context, sched *Schedule) error {
	sched.Name = strings.TrimSpace(sched.Name)
	sched.Workflow = strings.TrimSpace(sched.Workflow)
	sched.Cron = strings.TrimSpace(sched.Cron)
	sched.Timezone = strings.TrimSpace(sched.Timezone)
	if sched.MissedPolicy == "" {
		sched.MissedPolicy = missedSkip
	}
	if sched.OverlapPolicy == "" {
		sched.OverlapPolicy = overlapSkip
	}
	sched.Cooldown = strings.TrimSpace(sched.Cooldown)
	if sched.Cooldown == "" {
		sched.Cooldown = "0s"
	}
	if sched.CooldownFrom == "" {
		sched.CooldownFrom = cooldownFromStart
	}
	if sched.CooldownScope == "" {
		sched.CooldownScope = cooldownScopeSchedule
	}
	if sched.Input.Mode == "" {
		sched.Input.Mode = inputModeEmpty
	}
	sched.Input.Template = strings.TrimSpace(sched.Input.Template)
	sched.Input.ArtifactID = strings.TrimSpace(sched.Input.ArtifactID)

	if sched.Name == "" {
		return errors.New("name is required")
	}
	if sched.Workflow == "" || sched.WorkflowVersion < 1 {
		return errors.New("workflow and a positive workflow_version are required")
	}
	cfg, err := s.server.config()
	if err != nil {
		return err
	}
	if _, ok := cfg.find(sched.Workflow, sched.WorkflowVersion); !ok {
		return fmt.Errorf("workflow %q v%d not found", sched.Workflow, sched.WorkflowVersion)
	}
	if _, err = parseCron(sched.Cron); err != nil {
		return err
	}
	if _, err = loadTimezone(sched.Timezone); err != nil {
		return err
	}
	if sched.MissedPolicy != missedSkip && sched.MissedPolicy != missedCatchupOne {
		return fmt.Errorf("missed_policy must be %q or %q", missedSkip, missedCatchupOne)
	}
	if sched.OverlapPolicy != overlapSkip && sched.OverlapPolicy != overlapAllow {
		return fmt.Errorf("overlap_policy must be %q or %q", overlapSkip, overlapAllow)
	}
	cooldown, err := time.ParseDuration(sched.Cooldown)
	if err != nil || cooldown < 0 {
		return errors.New("cooldown must be a non-negative duration (such as 30m or 0s)")
	}
	if sched.CooldownFrom != cooldownFromStart && sched.CooldownFrom != cooldownFromFinish {
		return fmt.Errorf("cooldown_from must be %q or %q", cooldownFromStart, cooldownFromFinish)
	}
	if sched.CooldownScope != cooldownScopeSchedule && sched.CooldownScope != cooldownScopeWorkflow {
		return fmt.Errorf("cooldown_scope must be %q or %q", cooldownScopeSchedule, cooldownScopeWorkflow)
	}
	return s.validateScheduleInput(ctx, &sched.Input)
}

func (s *schedulerService) validateScheduleInput(ctx context.Context, in *ScheduleInput) error {
	if in.Template != "" && in.Template != defaultTemplateName {
		tmplID := "templates/tasks/" + in.Template + ".md"
		if !pipeline.ValidID(tmplID) {
			return fmt.Errorf("invalid template name %q", in.Template)
		}
		if _, err := s.store.Get(ctx, tmplID); errors.Is(err, pipeline.ErrNotFound) {
			return fmt.Errorf("template %q not found", in.Template)
		} else if err != nil {
			return fmt.Errorf("checking template %q: %w", in.Template, err)
		}
	}
	switch in.Mode {
	case inputModeEmpty:
		in.Prompt = ""
		in.ArtifactID = ""
	case inputModePrompt:
		in.ArtifactID = ""
		if strings.TrimSpace(in.Prompt) == "" {
			return errors.New("prompt text is required when input mode is prompt")
		}
	case inputModeArtifact:
		in.Prompt = ""
		if !pipeline.ValidID(in.ArtifactID) {
			return errors.New("artifact_id must be a valid blobstore object ID")
		}
		if _, err := s.store.Get(ctx, in.ArtifactID); errors.Is(err, pipeline.ErrNotFound) {
			return fmt.Errorf("input artifact %q not found", in.ArtifactID)
		} else if err != nil {
			return fmt.Errorf("checking input artifact %q: %w", in.ArtifactID, err)
		}
	default:
		return fmt.Errorf("input.mode must be %q, %q, or %q", inputModeEmpty, inputModePrompt, inputModeArtifact)
	}
	return nil
}

func composeTemplate(template, input string) string {
	t := strings.TrimSpace(template)
	body := strings.TrimSpace(input)
	if t == "" {
		return body
	}
	if strings.Contains(t, "{{task}}") {
		return strings.TrimSpace(strings.ReplaceAll(t, "{{task}}", body))
	}
	if body == "" {
		return t
	}
	return t + "\n\n" + body
}

func (s *schedulerService) resolveInput(ctx context.Context, in *ScheduleInput) ([]byte, error) {
	tmpl := ""
	if in.Template != "" {
		tmplID := "templates/tasks/" + in.Template + ".md"
		if !pipeline.ValidID(tmplID) {
			return nil, fmt.Errorf("invalid template %q", in.Template)
		}
		data, err := s.store.Get(ctx, tmplID)
		switch {
		case errors.Is(err, pipeline.ErrNotFound) && in.Template == defaultTemplateName:
			tmpl = "{{task}}"
		case err != nil:
			return nil, fmt.Errorf("reading template %q: %w", in.Template, err)
		default:
			tmpl = string(data)
		}
	}
	switch in.Mode {
	case inputModeEmpty, "":
		if in.Template == "" || in.Template == defaultTemplateName {
			return []byte{}, nil
		}
		return []byte(composeTemplate(tmpl, "")), nil
	case inputModePrompt:
		if strings.TrimSpace(in.Prompt) == "" {
			return nil, errors.New("prompt is empty")
		}
		return []byte(composeTemplate(tmpl, in.Prompt)), nil
	case inputModeArtifact:
		if !pipeline.ValidID(in.ArtifactID) {
			return nil, fmt.Errorf("invalid artifact_id %q", in.ArtifactID)
		}
		data, err := s.store.Get(ctx, in.ArtifactID)
		if err != nil {
			return nil, fmt.Errorf("reading input artifact %q: %w", in.ArtifactID, err)
		}
		if tmpl == "" {
			return data, nil
		}
		return []byte(composeTemplate(tmpl, string(data))), nil
	default:
		return nil, fmt.Errorf("unsupported input mode %q", in.Mode)
	}
}

func (s *schedulerService) evaluateOne(ctx context.Context, sched *Schedule) error {
	mu := s.lockFor(sched.ID)
	mu.Lock()
	defer mu.Unlock()

	now := s.now().UTC()
	st, stRev, stExists, err := s.loadState(ctx, sched.ID)
	if err != nil {
		return err
	}
	if !stExists || st.LastCheckedAt.IsZero() {
		st.LastCheckedAt = now
		return s.saveState(ctx, &st, stRev, stExists)
	}
	if !sched.Enabled {
		return nil
	}

	spec, loc, cooldownDur, err := s.parseRuntimeSchedule(sched)
	if err != nil {
		if st.LastError != err.Error() {
			st.LastError = err.Error()
			st.LastDecision = decisionError
			s.prependTick(&st, &ScheduleTick{EvaluatedAt: now, Decision: decisionError, Reason: err.Error()})
			return s.saveState(ctx, &st, stRev, stExists)
		}
		return nil
	}

	grace := s.settings.DueGraceWindow
	graceFloor := now.Add(-grace)
	currentAfter := st.LastCheckedAt
	if graceFloor.After(currentAfter) {
		currentAfter = graceFloor
	}
	dueAt, hasCurrent := spec.latestBetween(loc, currentAfter, now)
	kind := triggerScheduled
	if !hasCurrent {
		missedAt, hasMissed := spec.latestBetween(loc, st.LastCheckedAt, graceFloor)
		if !hasMissed {
			return nil
		}
		if sched.MissedPolicy == missedSkip {
			st.LastCheckedAt = now
			st.LastDecision = decisionSkippedMissed
			st.LastError = ""
			s.prependTick(&st, &ScheduleTick{
				EvaluatedAt: now, DueAt: missedAt, Kind: triggerSkipped, Decision: decisionSkippedMissed,
				Reason: "Missed due date skipped by schedule policy",
			})
			return s.saveState(ctx, &st, stRev, stExists)
		}
		dueAt = missedAt
		kind = triggerCatchup
	}

	// If this exact (schedule_id, due_at) slot was already claimed before a crash, advance cursor without double-firing.
	claimID, err := scheduleClaimID(sched.ID, dueAt)
	if err != nil {
		return err
	}
	if claimBytes, readErr := s.store.Get(ctx, claimID); readErr == nil {
		var claim scheduleClaim
		if json.Unmarshal(claimBytes, &claim) == nil && claim.TraceID != "" {
			st.LastCheckedAt = now
			st.LastDueAt = dueAt
			if claim.ClaimedAt.After(st.LastRunAt) {
				st.LastRunAt = claim.ClaimedAt
			}
			st.LastRunTrace = claim.TraceID
			st.LastDecision = claim.Kind
			st.LastError = ""
			return s.saveState(ctx, &st, stRev, stExists)
		}
	} else if !errors.Is(readErr, pipeline.ErrNotFound) {
		return fmt.Errorf("reading schedule claim: %w", readErr)
	}

	if cooldownDur > 0 {
		if inCooldown, reason := s.checkCooldown(ctx, sched, &st, now, cooldownDur); inCooldown {
			st.LastCheckedAt = now
			st.LastDecision = decisionSkippedCooldown
			st.LastError = ""
			s.prependTick(&st, &ScheduleTick{
				EvaluatedAt: now, DueAt: dueAt, Kind: triggerSkipped, Decision: decisionSkippedCooldown, Reason: reason,
			})
			return s.saveState(ctx, &st, stRev, stExists)
		}
	}

	if sched.OverlapPolicy == overlapSkip {
		if activeTrace, active := s.checkOverlap(ctx, sched, &st); active {
			st.LastCheckedAt = now
			st.LastDecision = decisionSkippedOverlap
			st.LastError = ""
			s.prependTick(&st, &ScheduleTick{
				EvaluatedAt: now, DueAt: dueAt, Kind: triggerSkipped, Decision: decisionSkippedOverlap,
				Reason: fmt.Sprintf("Previous run %s is still active", shortTrace(activeTrace)),
			})
			return s.saveState(ctx, &st, stRev, stExists)
		}
	}

	return s.triggerSlot(ctx, sched, &st, stRev, stExists, dueAt, kind, now)
}

func (s *schedulerService) parseRuntimeSchedule(sched *Schedule) (*cronSpec, *time.Location, time.Duration, error) {
	spec, err := parseCron(sched.Cron)
	if err != nil {
		return nil, nil, 0, err
	}
	loc, err := loadTimezone(sched.Timezone)
	if err != nil {
		return nil, nil, 0, err
	}
	cd := strings.TrimSpace(sched.Cooldown)
	if cd == "" {
		cd = "0s"
	}
	cooldownDur, err := time.ParseDuration(cd)
	if err != nil || cooldownDur < 0 {
		return nil, nil, 0, fmt.Errorf("invalid cooldown %q", sched.Cooldown)
	}
	return spec, loc, cooldownDur, nil
}

func (s *schedulerService) triggerSlot(ctx context.Context, sched *Schedule, st *ScheduleState, stRev string, stExists bool, dueAt time.Time, kind string, now time.Time) error {
	cfg, err := s.server.config()
	if err != nil {
		return err
	}
	def, ok := cfg.find(sched.Workflow, sched.WorkflowVersion)
	if !ok {
		msg := fmt.Sprintf("Pinned workflow %s v%d not found", sched.Workflow, sched.WorkflowVersion)
		st.LastCheckedAt = now
		st.LastDecision = decisionError
		st.LastError = msg
		s.prependTick(st, &ScheduleTick{EvaluatedAt: now, DueAt: dueAt, Kind: kind, Decision: decisionError, Reason: msg})
		return errors.Join(errors.New(msg), s.saveState(ctx, st, stRev, stExists))
	}
	body, err := s.resolveInput(ctx, &sched.Input)
	if err != nil {
		st.LastCheckedAt = now
		st.LastDecision = decisionError
		st.LastError = err.Error()
		s.prependTick(st, &ScheduleTick{EvaluatedAt: now, DueAt: dueAt, Kind: kind, Decision: decisionError, Reason: err.Error()})
		return errors.Join(err, s.saveState(ctx, st, stRev, stExists))
	}

	traceID, err := newRunID()
	if err != nil {
		return err
	}
	claimID, err := scheduleClaimID(sched.ID, dueAt)
	if err != nil {
		return err
	}
	claimBytes, err := json.MarshalIndent(scheduleClaim{
		SchemaVersion: 1, ScheduleID: sched.ID, DueAt: dueAt, TraceID: traceID, Kind: kind, ClaimedAt: now,
	}, "", "  ")
	if err != nil {
		return err
	}
	if _, err = s.store.PutIfAbsent(ctx, claimID, claimBytes, pipeline.Meta{Creator: scheduleCreator, TraceID: traceID}); err != nil {
		if errors.Is(err, pipeline.ErrPreconditionFailed) {
			st.LastCheckedAt = now
			return s.saveState(ctx, st, stRev, stExists)
		}
		return fmt.Errorf("claiming schedule slot: %w", err)
	}

	runRec, err := s.server.launchWorkflowRun(ctx, cfg, &def, traceID, body, scheduleCreator, sourcePrefix+sched.ID, kind, &dueAt, nil)
	if err != nil {
		var stateErr error
		deleteErr := s.store.Delete(ctx, claimID)
		if errors.Is(deleteErr, pipeline.ErrNotFound) {
			deleteErr = nil
		}
		if st.LastError != err.Error() || st.LastDueAt != dueAt {
			st.LastDecision = decisionError
			st.LastError = err.Error()
			s.prependTick(st, &ScheduleTick{EvaluatedAt: now, DueAt: dueAt, Kind: kind, Decision: decisionError, Reason: err.Error()})
			stateErr = s.saveState(ctx, st, stRev, stExists)
		}
		return errors.Join(err, deleteErr, stateErr)
	}

	st.LastCheckedAt = now
	st.LastDueAt = dueAt
	st.LastRunAt = runRec.Started
	st.LastRunTrace = traceID
	st.LastDecision = kind
	st.LastError = ""
	s.prependTick(st, &ScheduleTick{
		EvaluatedAt: runRec.Started, DueAt: dueAt, Kind: kind, Decision: kind, TraceID: traceID,
	})
	return s.saveState(ctx, st, stRev, stExists)
}

func isFailureStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case statusFailed, statusCancelled, statusTerminated, "timed out", statusTimedOut:
		return true
	default:
		return false
	}
}

func (s *schedulerService) fetchRuns(ctx context.Context, filter url.Values) (runs []sqldbRunRow, err error) {
	if s.server.sqldbURL == "" || s.server.httpClient == nil {
		return nil, nil
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.server.sqldbTimeout)
	defer cancel()
	req, err := s.server.newSQLDBRequest(reqCtx, http.MethodGet, "/api/runs", http.NoBody)
	if err != nil {
		return nil, err
	}
	req.URL.RawQuery = filter.Encode()
	resp, err := s.server.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sqldb GET /api/runs: %s", resp.Status)
	}
	var payload struct {
		Runs []sqldbRunRow `json:"runs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Runs, nil
}

func parseRunTime(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

func (s *schedulerService) checkCooldown(ctx context.Context, sched *Schedule, st *ScheduleState, now time.Time, cooldown time.Duration) (blocked bool, reason string) {
	scope := sched.CooldownScope
	if scope == "" {
		scope = cooldownScopeSchedule
	}
	from := sched.CooldownFrom
	if from == "" {
		from = cooldownFromStart
	}

	q := url.Values{}
	q.Set("limit", "20")
	if scope == cooldownScopeWorkflow {
		q.Set("workflow", sched.Workflow)
	} else {
		q.Set("source", sourcePrefix+sched.ID)
	}
	rows, err := s.fetchRuns(ctx, q)
	if err == nil && len(rows) > 0 {
		for i := range rows {
			row := &rows[i]
			status := row.Status
			started := parseRunTime(row.Started)
			finished := parseRunTime(row.Finished)
			// Refresh live runner status if sqldb still says Running.
			if strings.EqualFold(status, runStateRunning) && s.server.runner != nil {
				if live, statusErr := s.server.runner.Status(ctx, row.TraceID); statusErr == nil {
					status = live.Status
					if !live.Started.IsZero() {
						started = live.Started.UTC()
					}
					if !live.Finished.IsZero() {
						finished = live.Finished.UTC()
					}
				}
			}
			if !sched.CooldownIncludeFailed && isFailureStatus(status) {
				continue
			}
			if inCooldown, reason := cooldownForRun(row.TraceID, status, started, finished, now, cooldown, from); inCooldown {
				return true, reason
			}
			return false, ""
		}
		return false, ""
	}

	// Fallback when sqldb is unconfigured (e.g. isolated unit tests) or has not yet indexed the last run.
	if scope == cooldownScopeSchedule && st.LastRunTrace != "" {
		status := ""
		started := st.LastRunAt
		var finished time.Time
		if s.server.runner != nil {
			if live, statusErr := s.server.runner.Status(ctx, st.LastRunTrace); statusErr == nil {
				status = live.Status
				if !live.Started.IsZero() {
					started = live.Started.UTC()
				}
				if !live.Finished.IsZero() {
					finished = live.Finished.UTC()
				}
			}
		}
		if !sched.CooldownIncludeFailed && isFailureStatus(status) {
			return false, ""
		}
		return cooldownForRun(st.LastRunTrace, status, started, finished, now, cooldown, from)
	}
	return false, ""
}

func cooldownForRun(traceID, status string, started, finished, now time.Time, cooldown time.Duration, from string) (blocked bool, reason string) {
	if from == cooldownFromFinish {
		if strings.EqualFold(status, runStateRunning) {
			return true, fmt.Sprintf("Previous run %s is still running (cooldown from finish)", shortTrace(traceID))
		}
		if finished.IsZero() {
			finished = started
		}
		if !finished.IsZero() {
			elapsed := now.Sub(finished)
			if elapsed < cooldown {
				rem := (cooldown - elapsed).Round(time.Second)
				return true, fmt.Sprintf("Skipped due to %s cooldown after run %s (%s remaining)", cooldown, shortTrace(traceID), rem)
			}
		}
		return false, ""
	}
	if !started.IsZero() {
		elapsed := now.Sub(started)
		if elapsed < cooldown {
			rem := (cooldown - elapsed).Round(time.Second)
			return true, fmt.Sprintf("Skipped due to %s cooldown after run %s (%s remaining)", cooldown, shortTrace(traceID), rem)
		}
	}
	return false, ""
}

func (s *schedulerService) checkOverlap(ctx context.Context, sched *Schedule, st *ScheduleState) (string, bool) {
	q := url.Values{}
	q.Set("source", sourcePrefix+sched.ID)
	q.Set("status", runStateRunning)
	q.Set("limit", "5")
	if rows, err := s.fetchRuns(ctx, q); err == nil {
		for i := range rows {
			if s.server.runner != nil {
				if live, statusErr := s.server.runner.Status(ctx, rows[i].TraceID); statusErr == nil {
					if strings.EqualFold(live.Status, runStateRunning) {
						return rows[i].TraceID, true
					}
					continue
				}
			}
			return rows[i].TraceID, true
		}
	}
	if st.LastRunTrace != "" && s.server.runner != nil {
		if live, statusErr := s.server.runner.Status(ctx, st.LastRunTrace); statusErr == nil && strings.EqualFold(live.Status, runStateRunning) {
			return st.LastRunTrace, true
		}
	}
	return "", false
}

func shortTrace(traceID string) string {
	if len(traceID) <= 10 {
		return traceID
	}
	return traceID[:4] + "…" + traceID[len(traceID)-4:]
}

func (s *schedulerService) buildView(ctx context.Context, sched *Schedule) ScheduleView {
	view := ScheduleView{Schedule: *sched}
	st, _, _, err := s.loadState(ctx, sched.ID)
	if err == nil {
		view.State = st
	}
	if spec, loc, _, parseErr := s.parseRuntimeSchedule(sched); parseErr == nil && sched.Enabled {
		if next, ok := spec.nextAfter(loc, s.now().UTC()); ok {
			view.NextDueAt = &next
		}
	}
	if st.LastRunTrace != "" {
		view.LastRunStatus = s.lookupRunStatus(ctx, st.LastRunTrace, sched.ID)
	}
	return view
}

func (s *schedulerService) lookupRunStatus(ctx context.Context, traceID, scheduleID string) string {
	if s.server.runner != nil {
		if st, err := s.server.runner.Status(ctx, traceID); err == nil && st.Status != "" {
			return st.Status
		}
	}
	q := url.Values{}
	q.Set("source", sourcePrefix+scheduleID)
	q.Set("limit", "10")
	if rows, err := s.fetchRuns(ctx, q); err == nil {
		for i := range rows {
			if rows[i].TraceID == traceID && rows[i].Status != "" {
				return rows[i].Status
			}
		}
	}
	return ""
}

func (s *schedulerService) renameWorkflow(ctx context.Context, oldName, newName string) error {
	schedules, err := s.loadSchedules(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for i := range schedules {
		sched := &schedules[i]
		if sched.Workflow != oldName {
			continue
		}
		mu := s.lockFor(sched.ID)
		mu.Lock()
		data, rev, getErr := s.store.GetWithRevision(ctx, scheduleObject(sched.ID))
		if getErr != nil {
			if !errors.Is(getErr, pipeline.ErrNotFound) {
				errs = append(errs, fmt.Errorf("reading schedule %s: %w", sched.ID, getErr))
			}
			mu.Unlock()
			continue
		}
		var current Schedule
		if unmarshalErr := json.Unmarshal(data, &current); unmarshalErr != nil {
			errs = append(errs, fmt.Errorf("decoding schedule %s: %w", sched.ID, unmarshalErr))
			mu.Unlock()
			continue
		}
		if current.Workflow == oldName {
			current.Workflow = newName
			current.Revision = ""
			encoded, marshalErr := json.MarshalIndent(current, "", "  ")
			if marshalErr != nil {
				errs = append(errs, fmt.Errorf("encoding schedule %s: %w", sched.ID, marshalErr))
				mu.Unlock()
				continue
			}
			if _, putErr := s.store.PutIfMatch(ctx, scheduleObject(sched.ID), append(encoded, '\n'), pipeline.Meta{Creator: scheduleCreator}, rev); putErr != nil {
				errs = append(errs, fmt.Errorf("updating schedule %s: %w", sched.ID, putErr))
			}
		}
		mu.Unlock()
	}
	return errors.Join(errs...)
}

// ---- HTTP Handlers ----

func (s *schedulerService) listSchedulesHandler(w http.ResponseWriter, r *http.Request) {
	schedules, err := s.loadSchedules(r.Context())
	if err != nil {
		s.server.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	views := make([]ScheduleView, 0, len(schedules))
	for i := range schedules {
		views = append(views, s.buildView(r.Context(), &schedules[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"schedules": views})
}

func (s *schedulerService) getScheduleHandler(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !pipeline.ValidID(scheduleObject(id)) {
		s.server.fail(w, http.StatusBadRequest, errors.New("invalid schedule id"))
		return
	}
	data, rev, err := s.store.GetWithRevision(r.Context(), scheduleObject(id))
	if errors.Is(err, pipeline.ErrNotFound) {
		s.server.fail(w, http.StatusNotFound, errors.New("schedule not found"))
		return
	}
	if err != nil {
		s.server.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	var sched Schedule
	if unmarshalErr := json.Unmarshal(data, &sched); unmarshalErr != nil {
		s.server.fail(w, http.StatusInternalServerError, errors.New("stored schedule is invalid"))
		return
	}
	sched.Revision = rev
	writeJSON(w, http.StatusOK, s.buildView(r.Context(), &sched))
}

// decodeSchedule reads a schedule from a request body. It accepts the read-only fields a GET
// returns (next_due_at, last_run_status, state) and ignores them, so a schedule read from the
// API can be sent back as it is; any other unknown field is refused.
func (s *schedulerService) decodeSchedule(w http.ResponseWriter, r *http.Request) (Schedule, error) {
	var view ScheduleView
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.server.maxBodyBytes))
	d.DisallowUnknownFields()
	err := d.Decode(&view)
	return view.Schedule, err
}

func (s *schedulerService) postScheduleHandler(w http.ResponseWriter, r *http.Request) {
	sched, err := s.decodeSchedule(w, r)
	if err != nil {
		s.server.fail(w, http.StatusBadRequest, err)
		return
	}
	if !s.authorizeSchedule(w, r, &sched, "factory/schedule_create") {
		return
	}
	if strings.TrimSpace(sched.ID) != "" {
		s.server.fail(w, http.StatusBadRequest, errors.New("id must not be set when creating a schedule"))
		return
	}
	id, err := newRunID()
	if err != nil {
		s.server.fail(w, http.StatusInternalServerError, fmt.Errorf("generating schedule id: %w", err))
		return
	}
	sched.ID = id
	sched.Revision = ""
	if valErr := s.normalizeAndValidate(r.Context(), &sched); valErr != nil {
		s.server.fail(w, http.StatusUnprocessableEntity, valErr)
		return
	}
	source := configReference{Kind: "schedule", Name: sched.ID, Version: "v1"}
	targets := []configReference{{Kind: configurationWorkflowKind, Name: sched.Workflow, Version: fmt.Sprintf("v%d", sched.WorkflowVersion)}}
	if syncErr := s.server.syncConfigReferences(r.Context(), source, targets); syncErr != nil {
		s.server.fail(w, http.StatusServiceUnavailable, syncErr)
		return
	}
	creator := strings.TrimSpace(r.Header.Get("X-Creator"))
	if creator == "" {
		creator = scheduleCreator
	}
	encoded, err := json.MarshalIndent(sched, "", "  ")
	if err != nil {
		s.server.fail(w, http.StatusInternalServerError, err)
		return
	}
	rev, err := s.store.PutIfAbsent(r.Context(), scheduleObject(sched.ID), append(encoded, '\n'), pipeline.Meta{Creator: creator})
	if err != nil {
		if cleanupErr := s.server.syncConfigReferences(context.WithoutCancel(r.Context()), source, nil); cleanupErr != nil && s.server.logger != nil {
			s.server.logger.Warn("rolling back schedule references failed", "schedule_id", sched.ID, "error", cleanupErr)
		}
		s.server.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	st := ScheduleState{SchemaVersion: 1, ScheduleID: sched.ID, LastCheckedAt: s.now().UTC()}
	if stateErr := s.saveState(r.Context(), &st, "", false); stateErr != nil {
		s.server.fail(w, http.StatusServiceUnavailable, stateErr)
		return
	}
	sched.Revision = rev
	writeJSON(w, http.StatusCreated, s.buildView(r.Context(), &sched))
}

func (s *schedulerService) putScheduleHandler(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !pipeline.ValidID(scheduleObject(id)) {
		s.server.fail(w, http.StatusBadRequest, errors.New("invalid schedule id"))
		return
	}
	sched, err := s.decodeSchedule(w, r)
	if err != nil {
		s.server.fail(w, http.StatusBadRequest, err)
		return
	}
	if !s.authorizeSchedule(w, r, &sched, "factory/schedule_update") {
		return
	}
	reqRev := strings.TrimSpace(sched.Revision)
	if reqRev == "" {
		reqRev = strings.Trim(strings.TrimSpace(r.Header.Get("If-Match")), `"`)
	}
	if reqRev == "" {
		s.server.fail(w, http.StatusPreconditionFailed, errors.New("schedule revision is required"))
		return
	}

	mu := s.lockFor(id)
	mu.Lock()
	defer mu.Unlock()

	curData, curRev, err := s.store.GetWithRevision(r.Context(), scheduleObject(id))
	if errors.Is(err, pipeline.ErrNotFound) {
		s.server.fail(w, http.StatusNotFound, errors.New("schedule not found"))
		return
	}
	if err != nil {
		s.server.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	if reqRev != curRev {
		s.server.fail(w, http.StatusPreconditionFailed, errors.New("schedule revision is stale"))
		return
	}
	var prev Schedule
	if unmarshalErr := json.Unmarshal(curData, &prev); unmarshalErr != nil {
		s.server.fail(w, http.StatusInternalServerError, fmt.Errorf("stored schedule is invalid: %w", unmarshalErr))
		return
	}

	sched.ID = id
	sched.Revision = ""
	if valErr := s.normalizeAndValidate(r.Context(), &sched); valErr != nil {
		s.server.fail(w, http.StatusUnprocessableEntity, valErr)
		return
	}
	source := configReference{Kind: "schedule", Name: sched.ID, Version: "v1"}
	previousTargets := []configReference{{Kind: configurationWorkflowKind, Name: prev.Workflow, Version: fmt.Sprintf("v%d", prev.WorkflowVersion)}}
	targets := []configReference{{Kind: configurationWorkflowKind, Name: sched.Workflow, Version: fmt.Sprintf("v%d", sched.WorkflowVersion)}}
	if syncErr := s.server.syncConfigReferences(r.Context(), source, targets); syncErr != nil {
		s.server.fail(w, http.StatusServiceUnavailable, syncErr)
		return
	}
	creator := strings.TrimSpace(r.Header.Get("X-Creator"))
	if creator == "" {
		creator = scheduleCreator
	}
	encoded, err := json.MarshalIndent(sched, "", "  ")
	if err != nil {
		s.server.fail(w, http.StatusInternalServerError, err)
		return
	}
	newRev, err := s.store.PutIfMatch(r.Context(), scheduleObject(id), append(encoded, '\n'), pipeline.Meta{Creator: creator}, curRev)
	if errors.Is(err, pipeline.ErrPreconditionFailed) {
		s.restoreScheduleReferences(r.Context(), source, previousTargets)
		s.server.fail(w, http.StatusPreconditionFailed, errors.New("schedule revision is stale"))
		return
	}
	if err != nil {
		s.restoreScheduleReferences(r.Context(), source, previousTargets)
		s.server.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	if !prev.Enabled && sched.Enabled {
		st, stRev, stExists, stErr := s.loadState(r.Context(), id)
		if stErr != nil {
			s.server.fail(w, http.StatusServiceUnavailable, stErr)
			return
		}
		st.LastCheckedAt = s.now().UTC()
		st.LastError = ""
		if saveErr := s.saveState(r.Context(), &st, stRev, stExists); saveErr != nil {
			s.server.fail(w, http.StatusServiceUnavailable, saveErr)
			return
		}
	}
	sched.Revision = newRev
	writeJSON(w, http.StatusOK, s.buildView(r.Context(), &sched))
}

func (s *schedulerService) restoreScheduleReferences(ctx context.Context, source configReference, targets []configReference) {
	if err := s.server.syncConfigReferences(context.WithoutCancel(ctx), source, targets); err != nil && s.server.logger != nil {
		s.server.logger.Warn("restoring schedule references failed", "schedule_id", source.Name, "error", err)
	}
}

func (s *schedulerService) deleteScheduleHandler(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !pipeline.ValidID(scheduleObject(id)) {
		s.server.fail(w, http.StatusBadRequest, errors.New("invalid schedule id"))
		return
	}
	mu := s.lockFor(id)
	mu.Lock()
	defer mu.Unlock()
	if _, err := s.store.Get(r.Context(), scheduleObject(id)); errors.Is(err, pipeline.ErrNotFound) {
		s.server.fail(w, http.StatusNotFound, errors.New("schedule not found"))
		return
	} else if err != nil {
		s.server.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	if err := s.store.Delete(r.Context(), scheduleObject(id)); err != nil {
		s.server.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	if err := s.store.Delete(r.Context(), scheduleStateObject(id)); err != nil && !errors.Is(err, pipeline.ErrNotFound) {
		s.server.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	if err := s.server.syncConfigReferences(r.Context(), configReference{Kind: "schedule", Name: id, Version: "v1"}, nil); err != nil {
		s.server.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *schedulerService) runScheduleNowHandler(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !pipeline.ValidID(scheduleObject(id)) {
		s.server.fail(w, http.StatusBadRequest, errors.New("invalid schedule id"))
		return
	}
	mu := s.lockFor(id)
	mu.Lock()
	defer mu.Unlock()

	data, _, err := s.store.GetWithRevision(r.Context(), scheduleObject(id))
	if errors.Is(err, pipeline.ErrNotFound) {
		s.server.fail(w, http.StatusNotFound, errors.New("schedule not found"))
		return
	}
	if err != nil {
		s.server.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	var sched Schedule
	if unmarshalErr := json.Unmarshal(data, &sched); unmarshalErr != nil {
		s.server.fail(w, http.StatusInternalServerError, errors.New("stored schedule is invalid"))
		return
	}
	cfg, err := s.server.config()
	if err != nil {
		s.server.fail(w, http.StatusInternalServerError, err)
		return
	}
	def, ok := cfg.find(sched.Workflow, sched.WorkflowVersion)
	if !ok {
		s.server.fail(w, http.StatusUnprocessableEntity, fmt.Errorf("pinned workflow %s v%d not found", sched.Workflow, sched.WorkflowVersion))
		return
	}
	caller, authorized := s.server.requireFactoryCaller(w, r, "factory/schedule_run")
	if !authorized {
		return
	}
	if err = s.server.callerMayRun(r.Context(), caller, cfg, &def); err != nil {
		s.server.fail(w, http.StatusForbidden, err)
		return
	}
	body, err := s.resolveInput(r.Context(), &sched.Input)
	if err != nil {
		s.server.fail(w, http.StatusUnprocessableEntity, err)
		return
	}
	traceID, err := newRunID()
	if err != nil {
		s.server.fail(w, http.StatusInternalServerError, err)
		return
	}
	startedBy := strings.TrimSpace(r.Header.Get("X-Creator"))
	if startedBy == "" {
		startedBy = scheduleCreator
	}
	now := s.now().UTC()
	runRec, err := s.server.launchWorkflowRun(r.Context(), cfg, &def, traceID, body, startedBy, sourcePrefix+sched.ID, triggerManual, nil, nil)
	if err != nil {
		s.server.fail(w, http.StatusBadGateway, err)
		return
	}
	st, stRev, stExists, stErr := s.loadState(r.Context(), sched.ID)
	if stErr != nil {
		if s.server.logger != nil {
			s.server.logger.Warn("loading schedule state after manual trigger failed", "schedule_id", sched.ID, "error", stErr)
		}
	} else {
		st.LastRunAt = runRec.Started
		st.LastRunTrace = traceID
		st.LastDecision = decisionManual
		st.LastError = ""
		s.prependTick(&st, &ScheduleTick{
			EvaluatedAt: now, Kind: triggerManual, Decision: decisionManual, TraceID: traceID,
		})
		if saveErr := s.saveState(r.Context(), &st, stRev, stExists); saveErr != nil && s.server.logger != nil {
			s.server.logger.Warn("saving schedule state after manual trigger failed", "schedule_id", sched.ID, "error", saveErr)
		}
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"trace_id": traceID, "execution_id": runRec.ExecutionID, "workflow": def.Name, "workflow_version": def.Version,
	})
}

func (s *schedulerService) authorizeSchedule(w http.ResponseWriter, r *http.Request, sched *Schedule, tool string) bool {
	caller, authorized := s.server.requireFactoryCaller(w, r, tool)
	if !authorized || caller == nil {
		return authorized
	}
	cfg, err := s.server.config()
	if err != nil {
		s.server.fail(w, http.StatusInternalServerError, err)
		return false
	}
	def, ok := cfg.find(sched.Workflow, sched.WorkflowVersion)
	if !ok {
		s.server.fail(w, http.StatusUnprocessableEntity, errors.New("pinned workflow not found"))
		return false
	}
	if err = s.server.callerMayRun(r.Context(), caller, cfg, &def); err != nil {
		s.server.fail(w, http.StatusForbidden, err)
		return false
	}
	return true
}

func (s *schedulerService) previewScheduleHandler(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Cron     string `json:"cron"`
		Timezone string `json:"timezone"`
		Count    int    `json:"count"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.server.maxBodyBytes))
	d.DisallowUnknownFields()
	if err := d.Decode(&body); err != nil {
		s.server.fail(w, http.StatusBadRequest, err)
		return
	}
	spec, err := parseCron(body.Cron)
	if err != nil {
		s.server.fail(w, http.StatusUnprocessableEntity, err)
		return
	}
	loc, err := loadTimezone(body.Timezone)
	if err != nil {
		s.server.fail(w, http.StatusUnprocessableEntity, err)
		return
	}
	count := body.Count
	if count < 1 || count > 10 {
		s.server.fail(w, http.StatusUnprocessableEntity, errors.New("count must be between 1 and 10"))
		return
	}
	next := spec.nextN(loc, s.now().UTC(), count)
	writeJSON(w, http.StatusOK, map[string]any{"timezone": loc.String(), "next": next})
}

func (s *schedulerService) getScheduleRunsHandler(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !pipeline.ValidID(scheduleObject(id)) {
		s.server.fail(w, http.StatusBadRequest, errors.New("invalid schedule id"))
		return
	}
	if _, err := s.store.Get(r.Context(), scheduleObject(id)); errors.Is(err, pipeline.ErrNotFound) {
		s.server.fail(w, http.StatusNotFound, errors.New("schedule not found"))
		return
	} else if err != nil {
		s.server.fail(w, http.StatusServiceUnavailable, err)
		return
	}

	st, _, _, err := s.loadState(r.Context(), id)
	if err != nil {
		s.server.fail(w, http.StatusServiceUnavailable, err)
		return
	}

	tickByTrace := map[string]ScheduleTick{}
	for i := range st.RecentTicks {
		tick := st.RecentTicks[i]
		if tick.TraceID != "" {
			if _, exists := tickByTrace[tick.TraceID]; !exists {
				tickByTrace[tick.TraceID] = tick
			}
		}
	}

	q := url.Values{}
	q.Set("source", sourcePrefix+id)
	q.Set("limit", "50")
	dbRuns, dbErr := s.fetchRuns(r.Context(), q)
	if dbErr != nil && s.server.logger != nil {
		s.server.logger.Warn("reading schedule runs from sqldb failed", "schedule_id", id, "error", dbErr)
	}

	seenTrace := map[string]bool{}
	items := make([]ScheduleRunItem, 0, len(dbRuns)+len(st.RecentTicks))
	for i := range dbRuns {
		row := &dbRuns[i]
		seenTrace[row.TraceID] = true
		item := ScheduleRunItem{
			Time:     parseRunTime(row.Started),
			Finished: parseRunTime(row.Finished),
			Kind:     triggerScheduled,
			Decision: decisionStarted,
			Status:   row.Status,
			TraceID:  row.TraceID,
			Workflow: row.Workflow,
			Version:  row.WorkflowVersion,
		}
		if tick, ok := tickByTrace[row.TraceID]; ok {
			if tick.Kind != "" {
				item.Kind = tick.Kind
			}
			item.Decision = tick.Decision
			item.DueAt = tick.DueAt
		} else if data, getErr := s.store.Get(r.Context(), pipeline.ArtifactID(pipeline.RunPrefix(row.TraceID), "run.json")); getErr == nil {
			var rec RunRecord
			if json.Unmarshal(data, &rec) == nil {
				if rec.TriggerKind != "" {
					item.Kind = rec.TriggerKind
				}
				if rec.ScheduledDueAt != nil {
					item.DueAt = *rec.ScheduledDueAt
				}
			}
		}
		if strings.EqualFold(item.Status, runStateRunning) && s.server.runner != nil {
			if live, liveErr := s.server.runner.Status(r.Context(), row.TraceID); liveErr == nil {
				item.Status = live.Status
				if !live.Finished.IsZero() {
					item.Finished = live.Finished.UTC()
				}
				if live.Error != "" {
					item.Error = live.Error
				}
			}
		}
		items = append(items, item)
	}

	for i := range st.RecentTicks {
		tick := st.RecentTicks[i]
		if tick.TraceID != "" {
			if seenTrace[tick.TraceID] {
				continue
			}
			// Fallback when sqldb has not indexed the run yet (or is unconfigured).
			status := runStateRunning
			var finished time.Time
			var runErr string
			if s.server.runner != nil {
				if live, liveErr := s.server.runner.Status(r.Context(), tick.TraceID); liveErr == nil {
					if live.Status != "" {
						status = live.Status
					}
					finished = live.Finished
					runErr = live.Error
				}
			}
			items = append(items, ScheduleRunItem{
				Time:     tick.EvaluatedAt,
				DueAt:    tick.DueAt,
				Finished: finished,
				Kind:     tick.Kind,
				Decision: tick.Decision,
				Status:   status,
				TraceID:  tick.TraceID,
				Error:    runErr,
			})
			seenTrace[tick.TraceID] = true
			continue
		}
		status := runStateSkipped
		if tick.Decision == decisionError {
			status = runStateError
		}
		items = append(items, ScheduleRunItem{
			Time:     tick.EvaluatedAt,
			DueAt:    tick.DueAt,
			Kind:     tick.Kind,
			Decision: tick.Decision,
			Status:   status,
			Reason:   tick.Reason,
			Error:    tick.Reason,
		})
	}

	sort.Slice(items, func(i, j int) bool {
		if !items[i].Time.Equal(items[j].Time) {
			return items[i].Time.After(items[j].Time)
		}
		return items[i].TraceID > items[j].TraceID
	})
	if limit := s.settings.MaxHistoryEntries; limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	s.populateRunErrors(r.Context(), items)
	writeJSON(w, http.StatusOK, map[string]any{"runs": items})
}

func (s *schedulerService) populateRunErrors(ctx context.Context, items []ScheduleRunItem) {
	if s.store == nil {
		return
	}
	idToIndexes := map[string][]int{}
	ids := make([]string, 0, len(items))
	for i := range items {
		item := &items[i]
		if item.TraceID == "" || item.Error != "" {
			continue
		}
		if strings.EqualFold(item.Status, runStateRunning) || strings.EqualFold(item.Status, pipeline.RunCompleted) {
			continue
		}
		metaID := pipeline.ArtifactID(pipeline.RunPrefix(item.TraceID), pipeline.MetadataFile)
		if !pipeline.ValidID(metaID) {
			continue
		}
		if _, seen := idToIndexes[metaID]; !seen {
			ids = append(ids, metaID)
		}
		idToIndexes[metaID] = append(idToIndexes[metaID], i)
	}
	if len(ids) == 0 {
		return
	}
	blobs, err := s.store.BatchGet(ctx, ids)
	if err != nil {
		if s.server.logger != nil {
			s.server.logger.Warn("reading run metadata batch for schedule runs failed", "error", err)
		}
		return
	}
	for metaID, raw := range blobs {
		var meta struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &meta) != nil || meta.Error == "" {
			continue
		}
		for _, idx := range idToIndexes[metaID] {
			items[idx].Error = meta.Error
		}
	}
}
