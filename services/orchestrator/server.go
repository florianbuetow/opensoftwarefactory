package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

import "opensoftwarefactory/orchestrator/pipeline"

// RunStatus describes one pipeline run. Nodes is the state of its merge and batch steps: a
// pipeline.MergeState or pipeline.BatchState per step ID. It is left out for a run without
// such steps. Status is "Blocked", with the reason in Error, for a run an agent ended with
// report_blocked. DevPod is the run's dev pod and PullRequest the object ID of the pull
// request record the connector service stored for the run, when they exist. Rounds counts
// the runs of every step that ran again after a rejection; the results of the earlier runs
// are stored as <step>.round-<n>.
type RunStatus struct {
	TraceID          string            `json:"trace_id"`
	Workflow         string            `json:"workflow,omitempty"`
	Started          time.Time         `json:"started,omitempty"`
	Finished         time.Time         `json:"finished,omitempty"`
	Status           string            `json:"status"`
	Artifacts        map[string]string `json:"artifacts,omitempty"`
	Error            string            `json:"error,omitempty"`
	FailedStep       string            `json:"failed_step,omitempty"`
	FailedAgent      string            `json:"failed_agent,omitempty"`
	FailedTeamMember string            `json:"failed_team_member,omitempty"`
	DevPod           *pipeline.DevPod  `json:"dev_pod,omitempty"`
	PullRequest      string            `json:"pull_request,omitempty"`
	Rounds           map[string]int    `json:"rounds,omitempty"`
	Nodes            json.RawMessage   `json:"nodes,omitempty"`
	DurationMS       int64             `json:"duration_ms,omitempty"`
	DurationKnown    bool              `json:"duration_known"`
}

// RunRecord is stored as runs/<trace>/run.json when a run starts.
type RunRecord struct {
	Started           time.Time                `json:"started"`
	ScheduledDueAt    *time.Time               `json:"scheduled_due_at,omitempty"`
	DevPodOverride    *pipeline.DevPodOverride `json:"dev_pod_override,omitempty"`
	TraceID           string                   `json:"trace_id"`
	ExecutionID       string                   `json:"execution_id,omitempty"`
	ParentExecutionID string                   `json:"parent_execution_id,omitempty"`
	Workflow          string                   `json:"workflow"`
	StartedBy         string                   `json:"started_by"`
	InputArtifact     string                   `json:"input_artifact"`
	Source            string                   `json:"source,omitempty"`
	TriggerKind       string                   `json:"trigger_kind,omitempty"`
	WorkflowVersion   int                      `json:"workflow_version"`
}

type runStartObligation struct {
	Run      RunRecord   `json:"run"`
	Metadata RunMetadata `json:"metadata"`
}

const runStartObligationPrefix = "run-start-obligations"

// PendingDecision is a gate step of a running workflow that waits for a person.
type PendingDecision struct {
	WorkflowID string `json:"workflow_id"`
	TraceID    string `json:"trace_id"`
	Workflow   string `json:"workflow"`
	pipeline.PendingGate
}

// DecisionRequest is what the UI posts to decide a pending gate.
type DecisionRequest struct {
	WorkflowID string `json:"workflow_id"`
	pipeline.Decision
}

// WaitingSession is an interactive step of a running workflow whose chat session is open.
type WaitingSession struct {
	WorkflowID string `json:"workflow_id"`
	TraceID    string `json:"trace_id"`
	Workflow   string `json:"workflow"`
	pipeline.PendingSession
}

// CompleteRequest is what the UI posts to complete a session with one of its files.
type CompleteRequest struct {
	WorkflowID string `json:"workflow_id"`
	pipeline.Completion
}

// SessionChatRequest is one browser chat turn. Skill settings in the body are accepted for
// compatibility and ignored; the orchestrator always derives them from the waiting session's
// pinned agent.
type SessionChatRequest struct {
	ManifestRef               string                  `json:"manifest_ref,omitempty"`
	ExecutionID               string                  `json:"execution_id,omitempty"`
	Workflow                  string                  `json:"workflow,omitempty"`
	WorkflowID                string                  `json:"workflow_id"`
	TraceID                   string                  `json:"trace_id"`
	StepID                    string                  `json:"step_id"`
	Session                   string                  `json:"session"`
	Tab                       string                  `json:"tab"`
	Agent                     string                  `json:"agent"`
	Message                   string                  `json:"message"`
	CreatedBy                 string                  `json:"created_by"`
	DevPod                    string                  `json:"dev_pod,omitempty"`
	Skills                    map[string]string       `json:"skills,omitempty"`
	Pods                      []pipeline.WorkspacePod `json:"pods,omitempty"`
	TimeoutSeconds            int                     `json:"timeout_seconds,omitempty"`
	SkillScriptTimeoutSeconds int                     `json:"skill_script_timeout_seconds,omitempty"`
}

// RunningTeam is a team step of a running workflow.
type RunningTeam struct {
	WorkflowID    string   `json:"workflow_id"`
	TraceID       string   `json:"trace_id"`
	Workflow      string   `json:"workflow"`
	ActivityError string   `json:"activity_error,omitempty"`
	ActiveMembers []string `json:"active_members"`
	pipeline.PendingTeam
}

// errRunNotFound reports an unknown trace ID.
var errRunNotFound = errors.New("run not found")

const (
	runStatusBlocked   = "Blocked"
	runStatusCanceled  = "Canceled"
	runStatusCompleted = "Completed"
	runStatusFailed    = "Failed"
)

// Runner starts, inspects, decides, completes, and removes pipeline runs.
type Runner interface {
	Start(ctx context.Context, in *pipeline.Input) error
	Status(ctx context.Context, traceID string) (RunStatus, error)
	Pending(ctx context.Context) ([]PendingDecision, error)
	Decide(ctx context.Context, workflowID string, d pipeline.Decision) error
	Sessions(ctx context.Context) ([]WaitingSession, error)
	Complete(ctx context.Context, workflowID string, c pipeline.Completion) error
	FailSession(ctx context.Context, workflowID string, failure pipeline.SessionFailure) error
	Teams(ctx context.Context) ([]RunningTeam, error)
	SignalTeamMessage(ctx context.Context, workflowID string) error
	SignalShutdown(ctx context.Context, workflowID string, s pipeline.ShutdownRequest) error
	Remove(ctx context.Context, traceID string) error
}

// runObjects is the blobstore access that removing a run needs.
type runObjects interface {
	TraceObjects(ctx context.Context, traceID string) ([]string, error)
	Delete(ctx context.Context, id string) error
}

type server struct {
	workerKey             string
	blobs                 pipeline.Store
	comms                 pipeline.TeamComms
	runner                Runner
	scheduler             *schedulerService
	now                   func() time.Time
	assignments           map[string]workerAssignment
	registryURLs          map[string]string
	httpClient            *http.Client
	agents                func(ctx context.Context, ref string) (AgentSettings, error)
	agentsWithPolicies    func(ctx context.Context, ref string, policies *replayPolicyPins) (AgentSettings, error)
	functions             func(ctx context.Context, ref string) (FunctionSettings, error)
	logger                *slog.Logger
	events                *eventService
	workflows             *workflowStore
	intake                *intakeService
	gatewayKey            string
	registryKey           string
	agentURL              string
	evaluationURL         string
	sqldbURL              string
	limits                pipeline.OperationalLimits
	commsConfig           teamCommsSettings
	recalculation         recalculationSettings
	maxBodyBytes          int64
	metadataSchemaVersion int
	sqldbTimeout          time.Duration
	registryTimeout       time.Duration
	assignmentMu          sync.Mutex
}

func (s *server) withScheduler(fn func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.scheduler == nil {
			s.fail(w, http.StatusServiceUnavailable, errors.New("scheduler is unavailable"))
			return
		}
		fn(w, r)
	}
}

func (s *server) withIntake(fn func(*intakeService, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.intake == nil {
			s.fail(w, http.StatusServiceUnavailable, errors.New("intake is unavailable"))
			return
		}
		fn(s.intake, w, r)
	}
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	s.registerAssignments(mux)
	s.registerConfigMigration(mux)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /api/workflows", s.getWorkflows)
	mux.HandleFunc("GET /api/workflows/{name}/versions/{version}", s.getWorkflowVersion)
	mux.HandleFunc("POST /api/workflows/{name}/validate", s.validateWorkflow)
	mux.HandleFunc("PATCH /api/workflows/{name}/versions/{version}/description", s.patchWorkflowDescription)
	mux.HandleFunc("PATCH /api/workflows/{name}/versions/{version}/positions", s.patchWorkflowPositions)
	mux.HandleFunc("POST /api/workflows/{name}/versions", s.postWorkflowVersion)
	mux.HandleFunc("POST /api/workflows/{name}/rename", s.renameWorkflow)
	mux.HandleFunc("DELETE /api/workflows/{name}", s.deleteWorkflow)
	mux.HandleFunc("POST /api/workflows/{name}/runs", s.startRun)
	mux.HandleFunc("POST /api/intake/runs", s.startIntakeRun)
	mux.HandleFunc("GET /api/intake/bindings", s.withIntake(func(i *intakeService, w http.ResponseWriter, r *http.Request) { i.listBindingsHandler(w, r) }))
	mux.HandleFunc("POST /api/intake/bindings", s.withIntake(func(i *intakeService, w http.ResponseWriter, r *http.Request) { i.postBindingHandler(w, r) }))
	mux.HandleFunc("GET /api/intake/bindings/{id}", s.withIntake(func(i *intakeService, w http.ResponseWriter, r *http.Request) { i.getBindingHandler(w, r) }))
	mux.HandleFunc("PUT /api/intake/bindings/{id}", s.withIntake(func(i *intakeService, w http.ResponseWriter, r *http.Request) { i.putBindingHandler(w, r) }))
	mux.HandleFunc("DELETE /api/intake/bindings/{id}", s.withIntake(func(i *intakeService, w http.ResponseWriter, r *http.Request) { i.deleteBindingHandler(w, r) }))
	mux.HandleFunc("GET /api/intake/bindings/{id}/status", s.withIntake(func(i *intakeService, w http.ResponseWriter, r *http.Request) { i.bindingStatusHandler(w, r) }))
	mux.HandleFunc("GET /api/schedules", s.withScheduler(func(w http.ResponseWriter, r *http.Request) { s.scheduler.listSchedulesHandler(w, r) }))
	mux.HandleFunc("POST /api/schedules", s.withScheduler(func(w http.ResponseWriter, r *http.Request) { s.scheduler.postScheduleHandler(w, r) }))
	mux.HandleFunc("POST /api/schedules/preview", s.withScheduler(func(w http.ResponseWriter, r *http.Request) { s.scheduler.previewScheduleHandler(w, r) }))
	mux.HandleFunc("GET /api/schedules/{id}", s.withScheduler(func(w http.ResponseWriter, r *http.Request) { s.scheduler.getScheduleHandler(w, r) }))
	mux.HandleFunc("PUT /api/schedules/{id}", s.withScheduler(func(w http.ResponseWriter, r *http.Request) { s.scheduler.putScheduleHandler(w, r) }))
	mux.HandleFunc("DELETE /api/schedules/{id}", s.withScheduler(func(w http.ResponseWriter, r *http.Request) { s.scheduler.deleteScheduleHandler(w, r) }))
	mux.HandleFunc("POST /api/schedules/{id}/run", s.withScheduler(func(w http.ResponseWriter, r *http.Request) { s.scheduler.runScheduleNowHandler(w, r) }))
	mux.HandleFunc("GET /api/schedules/{id}/runs", s.withScheduler(func(w http.ResponseWriter, r *http.Request) { s.scheduler.getScheduleRunsHandler(w, r) }))
	mux.HandleFunc("POST /api/measurement-recalculations", s.startMeasurementRecalculation)
	mux.HandleFunc("GET /api/workflow-events/status", s.workflowEventStatus)
	mux.HandleFunc("GET /api/runs/{trace}", s.getRun)
	mux.HandleFunc("GET /api/runs", s.listRuns)
	mux.HandleFunc("POST /api/runs/{trace}/rerun", s.rerun)
	mux.HandleFunc("POST /api/runs/{trace}/backtest", s.backtest)
	mux.HandleFunc("DELETE /api/runs/{trace}", s.deleteRun)
	mux.HandleFunc("GET /api/artifacts/{id...}", s.getArtifact)
	mux.HandleFunc("GET /api/decisions", s.getDecisions)
	mux.HandleFunc("POST /api/decisions", s.postDecision)
	mux.HandleFunc("GET /api/sessions", s.getSessions)
	mux.HandleFunc("POST /api/sessions/chat", s.postSessionChat)
	mux.HandleFunc("POST /api/sessions/complete", s.postSessionComplete)
	mux.HandleFunc("GET /api/teams", s.getTeams)
	mux.HandleFunc("GET /internal/teams/channels", s.getInternalTeamChannels)
	mux.HandleFunc("POST /internal/teams/pull", s.postInternalTeamPull)
	mux.HandleFunc("GET /api/teams/channels", s.getTeamChannels)
	mux.HandleFunc("GET /api/teams/messages", s.getTeamMessages)
	mux.HandleFunc("POST /api/teams/messages", s.postTeamMessage)
	mux.HandleFunc("POST /api/teams/ack", s.postTeamAck)
	mux.HandleFunc("GET /api/chats", s.getChats)
	mux.HandleFunc("POST /api/runs/{trace}/shutdown", s.shutdownRun)
	mux.HandleFunc("POST /api/runs/{trace}/steps/{step}/shutdown", s.shutdownStep)
	mux.HandleFunc("GET /api/configuration/{kind}/{path...}", s.configurationReferences)
	return mux
}

func (s *server) workflowEventStatus(w http.ResponseWriter, _ *http.Request) {
	if s.events == nil {
		s.fail(w, http.StatusServiceUnavailable, errors.New("workflow event publication is unavailable"))
		return
	}
	s.events.mu.RLock()
	health := s.events.health
	s.events.mu.RUnlock()
	writeJSON(w, http.StatusOK, health)
}

func (s *server) config() (Config, error) {
	return s.workflows.snapshot()
}

// startRun stores the request body as the run input, assigns a new trace ID,
// and starts the configured workflow under that ID. The version parameter
// selects a stored version; without it the newest version runs.
func (s *server) startRun(w http.ResponseWriter, r *http.Request) {
	caller, authorized := s.requireFactoryCaller(w, r, "factory/workflow_start")
	if !authorized {
		return
	}
	c, err := s.config()
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	version := 0
	if v := r.URL.Query().Get("version"); v != "" {
		if version, err = strconv.Atoi(v); err != nil || version < 1 {
			s.fail(w, http.StatusBadRequest, errors.New("version must be a number such as 2"))
			return
		}
	}
	def, ok := c.find(r.PathValue("name"), version)
	if !ok {
		if _, known := c.find(r.PathValue("name"), 0); known {
			s.fail(w, http.StatusNotFound, errors.New("unknown workflow version"))
			return
		}
		s.fail(w, http.StatusNotFound, errors.New("unknown workflow"))
		return
	}
	if err = s.callerMayRun(r.Context(), caller, c, &def); err != nil {
		s.fail(w, http.StatusForbidden, err)
		return
	}
	var override *pipeline.DevPodOverride
	qRepo := strings.TrimSpace(r.URL.Query().Get("repository"))
	qBranch := strings.TrimSpace(r.URL.Query().Get("source_branch"))
	qCommit := strings.TrimSpace(r.URL.Query().Get("source_commit"))
	if qRepo != "" || qBranch != "" || qCommit != "" {
		override = &pipeline.DevPodOverride{
			Repository:   qRepo,
			SourceBranch: qBranch,
			SourceCommit: qCommit,
		}
		if err = pipeline.ValidateDevPodOverride(&def, override); err != nil {
			s.fail(w, http.StatusBadRequest, err)
			return
		}
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.maxBodyBytes))
	if err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	// An existing artifact, such as a predefined task under tasks/, can be
	// the input instead of the request body.
	if source := r.URL.Query().Get("input"); source != "" {
		if !pipeline.ValidID(source) {
			s.fail(w, http.StatusBadRequest, errors.New("input must be a valid object id"))
			return
		}
		if body, err = s.blobs.Get(r.Context(), source); errors.Is(err, pipeline.ErrNotFound) {
			s.fail(w, http.StatusNotFound, fmt.Errorf("input artifact %q not found", source))
			return
		} else if err != nil {
			s.fail(w, http.StatusBadGateway, err)
			return
		}
	}
	traceID, err := newRunID()
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	startedBy := strings.TrimSpace(r.Header.Get("X-Creator"))
	if startedBy == "" {
		startedBy = teamCommsCreator
	}
	run, err := s.launchWorkflowRun(r.Context(), c, &def, traceID, body, startedBy, r.URL.Query().Get("input"), "", nil, override)
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	s.logger.Info("run started", "workflow", def.Name, "version", def.Version, "trace_id", traceID)
	writeJSON(w, http.StatusAccepted, map[string]any{"trace_id": traceID, "execution_id": run.ExecutionID, "workflow": def.Name, "workflow_version": def.Version, "input_artifact": run.InputArtifact})
}

func (s *server) currentTime() time.Time {
	if s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *server) deleteObligation(ctx context.Context, obligationID string) error {
	remover, ok := s.blobs.(interface {
		Delete(context.Context, string) error
	})
	if !ok {
		return nil
	}
	if err := remover.Delete(ctx, obligationID); err != nil && !errors.Is(err, pipeline.ErrNotFound) {
		return err
	}
	return nil
}

func (s *server) launchWorkflowRun(ctx context.Context, c Config, def *pipeline.Definition, traceID string, body []byte, startedBy, source, triggerKind string, scheduledDueAt *time.Time, devPodOverride *pipeline.DevPodOverride) (RunRecord, error) {
	return s.launchWorkflowRunPinned(ctx, c, def, traceID, body, startedBy, source, triggerKind, scheduledDueAt, devPodOverride, nil)
}

func (s *server) launchWorkflowRunPinned(ctx context.Context, c Config, def *pipeline.Definition, traceID string, body []byte, startedBy, source, triggerKind string, scheduledDueAt *time.Time, devPodOverride *pipeline.DevPodOverride, pinnedPolicies *replayPolicyPins) (RunRecord, error) {
	runCtx, span := startRunSpan(ctx, "orchestrator.start_run", traceID, def.Name)
	defer span.End()
	prefix := pipeline.RunPrefix(traceID)
	input := pipeline.ArtifactID(prefix, pipeline.InputSource)
	// The run record lets the UI name runs by workflow and time instead of trace ID.
	run := RunRecord{
		TraceID: traceID, Workflow: def.Name, WorkflowVersion: def.Version, Started: s.currentTime(), StartedBy: startedBy,
		InputArtifact: input, Source: source, TriggerKind: triggerKind, ScheduledDueAt: scheduledDueAt, DevPodOverride: devPodOverride,
	}
	// Resolve and index every immutable dependency before persisting or starting the run.
	// Registry deletion guards depend on this write, so an unavailable index blocks starts.
	runMeta, err := s.runMetadata(runCtx, c, def, &run, pinnedPolicies)
	if err != nil {
		return RunRecord{}, fmt.Errorf("resolving exact run configuration: %w", err)
	}
	referenceSource := configReference{Kind: "run", Name: traceID, Version: "v1"}
	if syncErr := s.syncConfigReferences(runCtx, referenceSource, runConfigReferences(&runMeta)); syncErr != nil {
		return RunRecord{}, fmt.Errorf("indexing run configuration references: %w", syncErr)
	}
	referencesCommitted, runStarted := true, false
	defer func() {
		if referencesCommitted && !runStarted {
			if cleanupErr := s.syncConfigReferences(context.WithoutCancel(runCtx), referenceSource, nil); cleanupErr != nil && s.logger != nil {
				s.logger.Warn("rolling back run configuration references failed", "trace_id", traceID, "error", cleanupErr)
			}
		}
	}()
	if putErr := s.blobs.Put(runCtx, input, body, pipeline.Meta{Creator: startedBy, TraceID: traceID}); putErr != nil {
		return RunRecord{}, putErr
	}
	s.recordRunArtifact(runCtx, input, traceID, run.ExecutionID, pipeline.InputSource, 1, startedBy)
	record, err := json.MarshalIndent(run, "", "  ")
	if err != nil {
		return RunRecord{}, err
	}
	if putErr := s.blobs.Put(runCtx, pipeline.ArtifactID(prefix, "run.json"), record, pipeline.Meta{Creator: startedBy, TraceID: traceID}); putErr != nil {
		return RunRecord{}, putErr
	}
	// The metadata records what produces the run, so the run can be evaluated later.
	metadata, err := json.MarshalIndent(runMeta, "", "  ")
	if err != nil {
		return RunRecord{}, err
	}
	if metaErr := s.blobs.Put(runCtx, pipeline.ArtifactID(prefix, pipeline.MetadataFile), metadata, pipeline.Meta{Creator: startedBy, TraceID: traceID}); metaErr != nil {
		return RunRecord{}, metaErr
	}
	runInputs := []pipeline.Item{{Source: pipeline.InputSource, Artifact: input, Round: 1}}
	obligationID := runStartObligationPrefix + "/" + traceID + ".json"
	obligationData, err := json.MarshalIndent(runStartObligation{Run: run, Metadata: runMeta}, "", "  ")
	if err != nil {
		return RunRecord{}, err
	}
	if err = s.blobs.Put(runCtx, obligationID, obligationData, pipeline.Meta{Creator: startedBy}); err != nil {
		return RunRecord{}, fmt.Errorf("persisting run acceptance obligation: %w", err)
	}
	runInput := &pipeline.Input{TraceID: traceID, Definition: *def, Inputs: runInputs, Prefix: prefix, DevPodOverride: devPodOverride, Limits: s.limits}
	if pinnedPolicies != nil {
		runInput.Sources = pinnedPolicies.Sources
	}
	if starter, ok := s.runner.(executionStarter); ok {
		run.ExecutionID, err = starter.StartExecution(runCtx, runInput)
	} else {
		err = s.runner.Start(runCtx, runInput)
	}
	if err != nil {
		return RunRecord{}, errors.Join(err, s.deleteObligation(runCtx, obligationID))
	}
	runStarted = true
	s.syncRunStart(runCtx, &run)
	if run.ExecutionID != "" {
		finalized := true
		eventObligated := s.events == nil
		if s.events != nil {
			if eventErr := s.events.acceptExecution(runCtx, &knownOpenExecution{WorkflowID: traceID, ExecutionID: run.ExecutionID, TraceID: traceID, Workflow: def.Name, WorkflowVersion: pipeline.DefinitionVersion(def), AcceptedAt: run.Started}); eventErr != nil {
				if s.logger != nil {
					s.logger.Warn("persisting workflow event obligation failed", "trace_id", traceID, "execution_id", run.ExecutionID, "error", eventErr)
				}
			} else {
				eventObligated = true
			}
		}
		if record, marshalErr := json.MarshalIndent(run, "", "  "); marshalErr != nil {
			if s.logger != nil {
				s.logger.Warn("marshaling accepted run record failed", "trace_id", traceID, "execution_id", run.ExecutionID, "error", marshalErr)
			}
			finalized = false
		} else if err = s.blobs.Put(runCtx, pipeline.ArtifactID(prefix, "run.json"), record, pipeline.Meta{Creator: startedBy, TraceID: traceID}); err != nil {
			if s.logger != nil {
				s.logger.Warn("accepted run metadata deferred to recovery", "trace_id", traceID, "execution_id", run.ExecutionID, "error", err)
			}
			finalized = false
		}
		runMeta.ExecutionID = run.ExecutionID
		if metadata, marshalErr := json.MarshalIndent(runMeta, "", "  "); marshalErr != nil {
			if s.logger != nil {
				s.logger.Warn("marshaling accepted run metadata failed", "trace_id", traceID, "execution_id", run.ExecutionID, "error", marshalErr)
			}
			finalized = false
		} else if err = s.blobs.Put(runCtx, pipeline.ArtifactID(prefix, pipeline.MetadataFile), metadata, pipeline.Meta{Creator: startedBy, TraceID: traceID}); err != nil {
			if s.logger != nil {
				s.logger.Warn("accepted run metadata deferred to recovery", "trace_id", traceID, "execution_id", run.ExecutionID, "error", err)
			}
			finalized = false
		}
		if finalized && eventObligated {
			if delErr := s.deleteObligation(runCtx, obligationID); delErr != nil && s.logger != nil {
				s.logger.Warn("removing run start obligation failed", "trace_id", traceID, "obligation_id", obligationID, "error", delErr)
			}
		}
	} else {
		if delErr := s.deleteObligation(runCtx, obligationID); delErr != nil && s.logger != nil {
			s.logger.Warn("removing run start obligation failed", "trace_id", traceID, "obligation_id", obligationID, "error", delErr)
		}
	}
	return run, nil
}

func (s *server) getRun(w http.ResponseWriter, r *http.Request) {
	trace := r.PathValue("trace")
	if !isTraceID(trace) {
		s.fail(w, http.StatusBadRequest, errors.New("trace id must be 32 lowercase hex characters"))
		return
	}
	st, err := s.runner.Status(r.Context(), trace)
	if errors.Is(err, errRunNotFound) {
		// The run history is kept only for a while; a finished run is then answered from its metadata.
		if stored, ok := s.storedStatus(r.Context(), trace); ok {
			s.addPod(r.Context(), &stored)
			s.writeRunDetail(w, r, &stored)
			return
		}
		s.fail(w, http.StatusNotFound, err)
		return
	}
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	s.addPod(r.Context(), &st)
	s.writeRunDetail(w, r, &st)
}

// addPod adds the run's dev pod, which the metadata records, and the object ID of its pull
// request record, when the connector service stored one.
func (s *server) addPod(ctx context.Context, st *RunStatus) {
	prefix := pipeline.RunPrefix(st.TraceID)
	if data, err := s.blobs.Get(ctx, pipeline.ArtifactID(prefix, pipeline.MetadataFile)); err == nil {
		var meta struct {
			DevPod       *pipeline.DevPod `json:"dev_pod"`
			FailedStep   string           `json:"failed_step"`
			FailedAgent  string           `json:"failed_agent"`
			FailedMember string           `json:"failed_team_member"`
		}
		if json.Unmarshal(data, &meta) == nil {
			if meta.DevPod != nil && meta.DevPod.ID != "" {
				st.DevPod = meta.DevPod
			}
			st.FailedStep, st.FailedAgent, st.FailedTeamMember = meta.FailedStep, meta.FailedAgent, meta.FailedMember
		}
	}
	record := pipeline.ArtifactID(prefix, pipeline.PullRequestFile)
	if _, err := s.blobs.Get(ctx, record); err == nil {
		st.PullRequest = record
	}
}

// deleteRun removes a run: its history (a running run is terminated first) and every
// artifact under runs/<trace>/.
func (s *server) deleteRun(w http.ResponseWriter, r *http.Request) {
	trace := r.PathValue("trace")
	if !isTraceID(trace) {
		s.fail(w, http.StatusBadRequest, errors.New("trace id must be 32 lowercase hex characters"))
		return
	}
	caller, authorized := s.requireFactoryCaller(w, r, "factory/run_delete")
	if !authorized {
		return
	}
	if caller != nil {
		status, statusErr := s.runner.Status(r.Context(), trace)
		if statusErr == nil && status.Status != runStatusCompleted && status.Status != runStatusFailed && status.Status != runStatusCanceled && status.Status != runStatusBlocked {
			s.fail(w, http.StatusConflict, errors.New("an active run cannot be deleted by a Factory tool"))
			return
		}
		if statusErr != nil && !errors.Is(statusErr, errRunNotFound) {
			s.fail(w, http.StatusBadGateway, statusErr)
			return
		}
		retention, retentionErr := s.runRetention(r.Context(), trace)
		if retentionErr != nil {
			s.fail(w, http.StatusServiceUnavailable, retentionErr)
			return
		}
		if retention.Retained {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "run is retained by evaluation sets", "evaluation_sets": retention.EvaluationSets})
			return
		}
	}
	if err := s.runner.Remove(r.Context(), trace); err != nil && !errors.Is(err, errRunNotFound) {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	if objects, ok := s.blobs.(runObjects); ok {
		ids, err := objects.TraceObjects(r.Context(), trace)
		if err != nil {
			s.fail(w, http.StatusBadGateway, err)
			return
		}
		prefix := pipeline.RunPrefix(trace) + "/"
		for _, id := range ids {
			if !strings.HasPrefix(id, prefix) {
				continue
			}
			if err = objects.Delete(r.Context(), id); err != nil {
				s.fail(w, http.StatusBadGateway, err)
				return
			}
		}
	}
	s.syncRunDelete(r.Context(), trace)
	if s.sqldbURL != "" {
		if referenceErr := s.syncConfigReferences(r.Context(), configReference{Kind: "run", Name: trace, Version: "v1"}, nil); referenceErr != nil {
			if caller != nil {
				s.fail(w, http.StatusServiceUnavailable, referenceErr)
				return
			}
			if s.logger != nil {
				s.logger.Warn("clearing deleted run references failed", "trace_id", trace, "error", referenceErr)
			}
		}
	}
	s.logger.Info("run removed", "trace_id", trace)
	w.WriteHeader(http.StatusNoContent)
}

// getArtifact proxies a blobstore object so the UI can show run results.
func (s *server) getArtifact(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !pipeline.ValidID(id) {
		s.fail(w, http.StatusBadRequest, errors.New("invalid object id"))
		return
	}
	data, err := s.blobs.Get(r.Context(), id)
	if errors.Is(err, pipeline.ErrNotFound) {
		s.fail(w, http.StatusNotFound, err)
		return
	}
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if _, copyErr := io.Copy(w, bytes.NewReader(data)); copyErr != nil && s.logger != nil {
		s.logger.Warn("writing artifact response failed", "artifact", id, "error", copyErr)
	}
}

// getDecisions lists the gate steps of running workflows that wait for a person.
func (s *server) getDecisions(w http.ResponseWriter, r *http.Request) {
	pending, err := s.runner.Pending(r.Context())
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	if pending == nil {
		pending = []PendingDecision{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"decisions": pending})
}

// postDecision delivers a person's decision to a waiting gate step.
func (s *server) postDecision(w http.ResponseWriter, r *http.Request) {
	var req DecisionRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.maxBodyBytes))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	switch {
	case req.WorkflowID == "":
		s.fail(w, http.StatusBadRequest, errors.New("workflow_id is required"))
		return
	case req.Step == "":
		s.fail(w, http.StatusBadRequest, errors.New("step is required"))
		return
	case req.DecidedBy == "":
		s.fail(w, http.StatusBadRequest, errors.New("decided_by is required"))
		return
	case req.Decision.Decision != pipeline.Approved && req.Decision.Decision != pipeline.Rejected && req.Decision.Decision != pipeline.Failed:
		s.fail(w, http.StatusBadRequest, errors.New("decision must be approved, rejected, or failed"))
		return
	}
	// A gate with on_reject sends the reason back to an earlier step, so a rejection needs one;
	// a publish decision only accepts approve or reject.
	needPendingCheck := (req.Decision.Decision == pipeline.Rejected && strings.TrimSpace(req.Comment) == "") ||
		req.Decision.Decision == pipeline.Failed
	if needPendingCheck {
		pending, err := s.runner.Pending(r.Context())
		if err != nil {
			s.fail(w, http.StatusBadGateway, err)
			return
		}
		for i := range pending {
			gate := &pending[i]
			if gate.WorkflowID != req.WorkflowID || gate.Step != req.Step {
				continue
			}
			if req.Decision.Decision == pipeline.Rejected && gate.OnReject != "" {
				s.fail(w, http.StatusBadRequest, errors.New("a rejection at this gate needs a comment with the reason; it goes back to the step that runs again"))
				return
			}
			if req.Decision.Decision == pipeline.Failed && gate.Publish != nil {
				s.fail(w, http.StatusBadRequest, errors.New("publish decisions can only be approved or rejected"))
				return
			}
		}
	}
	if err := s.runner.Decide(r.Context(), req.WorkflowID, req.Decision); err != nil {
		if errors.Is(err, errRunNotFound) {
			s.fail(w, http.StatusNotFound, err)
			return
		}
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	s.logger.Info("decision recorded", "workflow_id", req.WorkflowID, "step", req.Step, "decision", req.Decision.Decision, "decided_by", req.DecidedBy)
	writeJSON(w, http.StatusAccepted, req)
}

// getSessions lists the interactive steps of running workflows whose session is open.
func (s *server) getSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.runner.Sessions(r.Context())
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	if sessions == nil {
		sessions = []WaitingSession{}
	}
	// Execution settings authorize the server-to-server agent call. They are not part of the
	// browser session contract.
	public := make([]WaitingSession, len(sessions))
	copy(public, sessions)
	for i := range public {
		public[i].Skills = nil
		public[i].TimeoutSeconds = 0
		public[i].SkillScriptTimeoutSeconds = 0
		public[i].AgentSettings = nil
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": public})
}

func (s *server) postSessionChat(w http.ResponseWriter, r *http.Request) {
	var req SessionChatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.maxBodyBytes)).Decode(&req); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	if req.WorkflowID == "" || req.StepID == "" || req.Session == "" || req.Agent == "" {
		s.fail(w, http.StatusBadRequest, errors.New("workflow_id, step_id, session, and agent are required"))
		return
	}
	sessions, err := s.runner.Sessions(r.Context())
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	var waiting *WaitingSession
	for i := range sessions {
		candidate := &sessions[i]
		if candidate.WorkflowID == req.WorkflowID && candidate.Step == req.StepID && candidate.Session == req.Session {
			waiting = candidate
			break
		}
	}
	if waiting == nil {
		s.fail(w, http.StatusNotFound, errors.New("no such waiting session"))
		return
	}
	allowed := waiting.Agent == req.Agent
	for _, ref := range waiting.Agents {
		allowed = allowed || ref == req.Agent
	}
	if !allowed {
		s.fail(w, http.StatusUnprocessableEntity, fmt.Errorf("agent %q does not belong to this session", req.Agent))
		return
	}
	settings, known := waiting.AgentSettings[req.Agent]
	if !known && req.Agent == waiting.Agent {
		settings = pipeline.AgentExecutionSettings{Skills: waiting.Skills, TimeoutSeconds: waiting.TimeoutSeconds, SkillScriptTimeoutSeconds: waiting.SkillScriptTimeoutSeconds}
	}
	out := struct {
		ManifestRef               string                  `json:"manifest_ref,omitempty"`
		ExecutionID               string                  `json:"execution_id,omitempty"`
		Workflow                  string                  `json:"workflow"`
		TraceID                   string                  `json:"trace_id"`
		StepID                    string                  `json:"step_id"`
		Session                   string                  `json:"session"`
		Tab                       string                  `json:"tab"`
		Agent                     string                  `json:"agent"`
		Message                   string                  `json:"message"`
		CreatedBy                 string                  `json:"created_by"`
		DevPod                    string                  `json:"dev_pod,omitempty"`
		Skills                    map[string]string       `json:"skills,omitempty"`
		Pods                      []pipeline.WorkspacePod `json:"pods,omitempty"`
		TimeoutSeconds            int                     `json:"timeout_seconds,omitempty"`
		SkillScriptTimeoutSeconds int                     `json:"skill_script_timeout_seconds,omitempty"`
	}{
		Workflow: s.recordedWorkflowRef(r.Context(), waiting.TraceID, waiting.Workflow), TraceID: waiting.TraceID, StepID: waiting.Step, Session: waiting.Session, Tab: req.Tab,
		Agent: req.Agent, Message: req.Message, CreatedBy: req.CreatedBy, DevPod: waiting.DevPod, Pods: waiting.Pods, ManifestRef: waiting.ManifestRef, ExecutionID: waiting.ExecutionID,
		Skills: settings.Skills, TimeoutSeconds: settings.TimeoutSeconds, SkillScriptTimeoutSeconds: settings.SkillScriptTimeoutSeconds,
	}
	body, err := json.Marshal(out)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	agentURL := strings.TrimRight(s.agentURL, "/")
	if agentURL == "" {
		s.fail(w, http.StatusServiceUnavailable, errors.New("the agent service is not configured"))
		return
	}
	forward, err := http.NewRequestWithContext(r.Context(), http.MethodPost, agentURL+"/chat", strings.NewReader(string(body)))
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	forward.Header.Set("Content-Type", "application/json")
	forward.Header.Set("Authorization", "Bearer "+s.workerKey)
	client := s.httpClient
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(forward)
	if err != nil {
		s.fail(w, http.StatusBadGateway, errors.New("the agent service is not reachable"))
		return
	}
	defer func() {
		if closeErr := response.Body.Close(); closeErr != nil {
			s.logger.Error("closing the answer of the agent service failed", "error", closeErr)
		}
	}()
	responseBody, err := io.ReadAll(http.MaxBytesReader(w, response.Body, s.maxBodyBytes))
	if err != nil {
		s.fail(w, http.StatusBadGateway, errors.New("the agent service returned an unreadable answer"))
		return
	}
	if response.StatusCode == http.StatusUnprocessableEntity {
		var failure struct {
			Error string `json:"error"`
			Type  string `json:"type"`
		}
		if json.Unmarshal(responseBody, &failure) == nil && failure.Type == "SkillScriptNeedsDevPod" {
			if err = s.runner.FailSession(r.Context(), waiting.WorkflowID, pipeline.SessionFailure{Step: waiting.Step, Type: failure.Type, Error: failure.Error}); err != nil {
				s.fail(w, http.StatusBadGateway, fmt.Errorf("failing the session workflow: %w", err))
				return
			}
		}
	}
	w.Header().Set("Content-Type", response.Header.Get("Content-Type"))
	w.WriteHeader(response.StatusCode)
	if _, writeErr := w.Write(responseBody); writeErr != nil && s.logger != nil {
		s.logger.Warn("writing chat response failed", "trace_id", waiting.TraceID, "step", waiting.Step, "error", writeErr)
	}
}

// getTeams lists the team steps of running workflows.
func (s *server) getTeams(w http.ResponseWriter, r *http.Request) {
	teams, err := s.runner.Teams(r.Context())
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	if teams == nil {
		teams = []RunningTeam{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"teams": teams})
}

// postSessionComplete ends a waiting interactive step with one of its session files as output.
func (s *server) postSessionComplete(w http.ResponseWriter, r *http.Request) {
	var req CompleteRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.maxBodyBytes))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	switch {
	case req.WorkflowID == "":
		s.fail(w, http.StatusBadRequest, errors.New("workflow_id is required"))
		return
	case req.Step == "":
		s.fail(w, http.StatusBadRequest, errors.New("step is required"))
		return
	case req.CompletedBy == "":
		s.fail(w, http.StatusBadRequest, errors.New("completed_by is required"))
		return
	case !pipeline.SessionFilePattern.MatchString(req.File):
		s.fail(w, http.StatusBadRequest, errors.New("file must be the name of a .md, .txt, or .json session file"))
		return
	}
	sessions, err := s.runner.Sessions(r.Context())
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	session := ""
	for i := range sessions {
		if open := &sessions[i]; open.WorkflowID == req.WorkflowID && open.Step == req.Step {
			session = open.Session
		}
	}
	if session == "" {
		s.fail(w, http.StatusNotFound, errors.New("no such waiting session"))
		return
	}
	if _, err = s.blobs.Get(r.Context(), session+"/files/"+req.File); errors.Is(err, pipeline.ErrNotFound) {
		s.fail(w, http.StatusNotFound, fmt.Errorf("session file %q not found", req.File))
		return
	} else if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	if err = s.runner.Complete(r.Context(), req.WorkflowID, req.Completion); err != nil {
		if errors.Is(err, errRunNotFound) {
			s.fail(w, http.StatusNotFound, err)
			return
		}
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	s.logger.Info("session completed", "workflow_id", req.WorkflowID, "step", req.Step, "file", req.File, "completed_by", req.CompletedBy)
	writeJSON(w, http.StatusAccepted, req)
}

func (s *server) fail(w http.ResponseWriter, status int, err error) {
	if status >= 500 {
		s.logger.Error("request failed", "status", status, "error", err)
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// closeAfter closes c and adds a failed Close to the error the caller returns.
func closeAfter(err error, c io.Closer) error {
	if closeErr := c.Close(); closeErr != nil {
		return errors.Join(err, closeErr)
	}
	return err
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("writing JSON response failed", "status", status, "error", err)
	}
}
