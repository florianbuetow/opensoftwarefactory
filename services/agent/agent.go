package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
)

// StepRequest is the activity input every service receives.
type StepRequest struct {
	Skills                    map[string]string `json:"skills,omitempty"`
	TraceID                   string            `json:"trace_id"`
	Workflow                  string            `json:"workflow"`
	StepID                    string            `json:"step_id"`
	Agent                     string            `json:"agent,omitempty"`
	OutputArtifact            string            `json:"output_artifact"`
	ProducerTraceID           string            `json:"producer_trace_id,omitempty"`
	TargetTraceID             string            `json:"target_trace_id,omitempty"`
	TargetExecutionID         string            `json:"target_execution_id,omitempty"`
	ExecutionID               string            `json:"execution_id,omitempty"`
	ParentExecutionID         string            `json:"parent_execution_id,omitempty"`
	DevPod                    string            `json:"dev_pod,omitempty"`
	Pods                      []WorkspacePod    `json:"pods,omitempty"`
	ManifestRef               string            `json:"manifest_ref,omitempty"`
	Ping                      string            `json:"ping,omitempty"`
	ShutdownMarker            string            `json:"shutdown_marker,omitempty"`
	Inputs                    []InputItem       `json:"inputs"`
	TimeoutSeconds            int               `json:"timeout_seconds,omitempty"`
	SkillScriptTimeoutSeconds int               `json:"skill_script_timeout_seconds,omitempty"`
}

// WorkspacePod is one logical workspace authorized for this recipient. PodID is
// transport authority and is never shown to the model. Alias and checkout aliases
// are the selectors the model uses when more than one target is available.
type WorkspacePod struct {
	Alias     string              `json:"alias"`
	PodID     string              `json:"pod_id"`
	Access    string              `json:"access"`
	Checkouts []WorkspaceCheckout `json:"checkouts,omitempty"`
}

// WorkspaceCheckout is one repository checkout inside an authorized workspace.
type WorkspaceCheckout struct {
	Alias        string `json:"alias"`
	Path         string `json:"path,omitempty"`
	Repository   string `json:"repository,omitempty"`
	Provider     string `json:"provider,omitempty"`
	Instance     string `json:"instance,omitempty"`
	RemoteID     string `json:"remote_id,omitempty"`
	SourceBranch string `json:"source_branch,omitempty"`
	SourceCommit string `json:"source_commit,omitempty"`
	WorkBranch   string `json:"work_branch,omitempty"`
	RulesRef     string `json:"rules_ref,omitempty"`
	ReadOnly     bool   `json:"read_only,omitempty"`
}

// InputItem is one step input: the artifact that a source produced in one of its rounds.
// The source is a step ID, or "input" for the run input.
type InputItem struct {
	Source   string `json:"source"`
	Artifact string `json:"artifact"`
	// Kind marks the items a rejected gate sends back: "rejection" (the gate's decision
	// record), "previous" (the step's own earlier output) or "reviewed" (a document the person
	// was shown). A normal input has none.
	Kind  string `json:"kind,omitempty"`
	Round int    `json:"round"`
}

// The kinds of the input items a rejected gate sends back.
const (
	inputKindRejection = "rejection"
	inputKindPrevious  = "previous"
	inputKindReviewed  = "reviewed"
)

// StepResult is the activity output every service returns.
type StepResult struct {
	Artifact string `json:"artifact"`
	// Blocked is the reason the agent gave with report_blocked; empty when it finished its work.
	Blocked string `json:"blocked,omitempty"`
}

// Definition is the agent.json of a pinned agent version.
type Definition struct {
	Temperature         *float64        `json:"temperature"`
	UnpackInputs        *bool           `json:"unpack_inputs"`
	OutputContract      *OutputContract `json:"output_contract,omitempty"`
	Name                string          `json:"name"`
	Description         string          `json:"description"`
	Effort              string          `json:"effort"`
	PingPrompt          string          `json:"ping_prompt,omitempty"`
	PingMode            string          `json:"ping_mode,omitempty"`
	Models              []string        `json:"models"`
	Tools               []string        `json:"tools"`
	Commands            []string        `json:"commands,omitempty"`
	SchemaVersion       int             `json:"schema_version"`
	MaxTurns            int             `json:"max_turns"`
	MaxRetries          int             `json:"max_retries"`
	TimeoutSeconds      int             `json:"timeout_seconds"`
	PingIntervalSeconds int             `json:"ping_interval_seconds,omitempty"`
}

// turns is the number of model calls one attempt may make: max_turns, or for a version stored
// before it, one more than max_retries. An agent.json with neither gets one turn.
func (d *Definition) turns() int {
	if d.MaxTurns > 0 {
		return d.MaxTurns
	}
	return 1 + max(d.MaxRetries, 0)
}

// The roles of the messages in a conversation with a model.
const (
	roleSystem    = "system"
	roleUser      = "user"
	roleAssistant = "assistant"
	roleTool      = "tool"
)

// jsonTypeObject is the JSON schema type of the one object an agent with an output contract answers with.
const jsonTypeObject = "object"

// chatRequest builds the model request of this agent for the given conversation.
func (d *Definition) chatRequest(messages, tools []any) chatRequest {
	// A tool turn may return a function call instead of the final document.
	// Apply a response schema only for text-only requests. The completed
	// artifact is always checked against the pinned output contract.
	var responseFormat map[string]any
	if d.OutputContract != nil && len(tools) == 0 {
		responseFormat = map[string]any{
			"type":        "json_schema",
			"json_schema": map[string]any{"name": "output", "schema": d.OutputContract.schema()},
		}
	}
	return chatRequest{Model: d.Models[0], Messages: messages, Tools: tools, ReasoningEffort: d.Effort, Temperature: d.Temperature, ResponseFormat: responseFormat}
}

// RunRecord is stored next to the output artifact as <artifact>.run.json.
type RunRecord struct {
	Agent                 string          `json:"agent"`
	Model                 string          `json:"model"`
	Effort                string          `json:"effort,omitempty"`
	Temperature           *float64        `json:"temperature,omitempty"`
	Started               time.Time       `json:"started"`
	Finished              time.Time       `json:"finished"`
	Messages              []any           `json:"messages"`
	Usage                 *usage          `json:"usage,omitempty"`
	EstimatedInputTokens  *int64          `json:"estimated_input_tokens,omitempty"`
	EstimatedOutputTokens *int64          `json:"estimated_output_tokens,omitempty"`
	ProcessingTimeMS      *int64          `json:"processing_time_ms,omitempty"`
	EstimationMethod      string          `json:"estimation_method,omitempty"`
	Status                string          `json:"status,omitempty"`
	Error                 string          `json:"error,omitempty"`
	TraceID               string          `json:"trace_id,omitempty"`
	SpanID                string          `json:"span_id,omitempty"`
	ExecutionID           string          `json:"execution_id,omitempty"`
	ParentExecutionID     string          `json:"parent_execution_id,omitempty"`
	ActivityID            string          `json:"activity_id,omitempty"`
	PromptEvidence        *PromptEvidence `json:"prompt_evidence,omitempty"`
	OutputValidation      string          `json:"output_validation,omitempty"`
	Events                []RunEvent      `json:"events,omitempty"`
	ModelCalls            int             `json:"model_calls"`
	Attempt               int32           `json:"attempt,omitempty"`
	ActivityAttempt       int32           `json:"activity_attempt,omitempty"`
}

// The statuses of a run record and of the events in it.
const (
	statusRunning   = "running"
	statusCompleted = "completed"
	statusFailed    = "failed"
	statusCanceled  = "canceled"
	statusBlocked   = "blocked"
)

// PromptEvidence links the exact registry sources and immutable run snapshots used to build
// this attempt's effective system prompt.
type PromptEvidence struct {
	AgentSourceArtifact     string           `json:"agent_source_artifact"`
	SourcePromptArtifact    string           `json:"source_prompt_artifact"`
	EffectivePromptArtifact string           `json:"effective_prompt_artifact,omitempty"`
	Policies                []PolicyEvidence `json:"policies,omitempty"`
	Skills                  []SkillEvidence  `json:"skills,omitempty"`
}

// PolicyEvidence links one policy version to the copy of it kept in the run folder.
type PolicyEvidence struct {
	ID               string `json:"id"`
	Version          string `json:"version"`
	SourceArtifact   string `json:"source_artifact"`
	SnapshotArtifact string `json:"snapshot_artifact"`
}

// RunEvent is one externally meaningful operation in an agent attempt.
type RunEvent struct {
	Kind                  string    `json:"kind"`
	Name                  string    `json:"name,omitempty"`
	Status                string    `json:"status"`
	Started               time.Time `json:"started"`
	Finished              time.Time `json:"finished"`
	ProcessingTimeMS      *int64    `json:"processing_time_ms,omitempty"`
	Usage                 *usage    `json:"usage,omitempty"` // token counts of a model call, when the model reports them
	EstimatedInputTokens  *int64    `json:"estimated_input_tokens,omitempty"`
	EstimatedOutputTokens *int64    `json:"estimated_output_tokens,omitempty"`
	EstimationMethod      string    `json:"estimation_method,omitempty"`
	Error                 string    `json:"error,omitempty"`
	Warning               string    `json:"warning,omitempty"`
	Category              string    `json:"error_category,omitempty"`
	ToolCallID            string    `json:"tool_call_id,omitempty"`
	Model                 string    `json:"model,omitempty"`
	Service               string    `json:"service,omitempty"`
	TraceID               string    `json:"trace_id,omitempty"`
	SpanID                string    `json:"span_id,omitempty"`
	Inputs                []string  `json:"input_artifacts,omitempty"`
	Output                string    `json:"output_artifact,omitempty"`
	MeasurementID         string    `json:"measurement_id,omitempty"`
	Policies              []string  `json:"policies,omitempty"`
	DurationMS            int64     `json:"duration_ms"`
	Turn                  int       `json:"turn,omitempty"`
}

// The kinds of the model and tool call events.
const (
	kindModelCall = "model_call"
	kindToolCall  = "tool_call"
)

// The error categories the agent itself assigns.
const (
	categoryCanceled   = "canceled"
	categoryTimeout    = "timeout"
	categoryMCPGateway = "mcp_gateway"
	categoryTool       = "tool"
)

const (
	appErrAgentTimeout = "AgentTimeout"
	appErrInvalidAgent = "InvalidAgent"
)

type correlation struct {
	workflow, member, workspace, pod           string
	manifestRef                                string
	traceID, stepID, agentRef, traceparent     string
	executionID, parentExecutionID, activityID string
	activityAttempt                            int32
	turn                                       int
}
type correlationKey struct{}

type categorizedError struct{ category, message string }

func (e categorizedError) Error() string         { return e.message }
func (e categorizedError) ErrorCategory() string { return e.category }

type agentTimeoutError struct {
	agent   string
	seconds int
}

func (e agentTimeoutError) Error() string {
	return fmt.Sprintf("agent %s timed out after %ds", e.agent, e.seconds)
}

func (e agentTimeoutError) ErrorCategory() string { return categoryTimeout }

// withAgentTimeout bounds ctx by reqTimeout when positive, otherwise defTimeout.
func withAgentTimeout(ctx context.Context, ref string, reqTimeout, defTimeout int) (context.Context, context.CancelFunc) {
	seconds := reqTimeout
	if seconds <= 0 {
		seconds = defTimeout
	}
	return context.WithTimeoutCause(ctx, time.Duration(seconds)*time.Second, agentTimeoutError{agent: ref, seconds: seconds})
}

func translateAgentTimeout(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	var timeout agentTimeoutError
	if errors.As(err, &timeout) {
		return timeout
	}
	if errors.As(context.Cause(ctx), &timeout) && errors.Is(err, context.DeadlineExceeded) {
		return timeout
	}
	return err
}

func agentActivityError(ctx context.Context, err error) error {
	err = translateAgentTimeout(ctx, err)
	var timeout agentTimeoutError
	if errors.As(err, &timeout) {
		return temporal.NewApplicationError(timeout.Error(), appErrAgentTimeout, timeout)
	}
	return err
}

func mcpGatewayOrTimeout(ctx context.Context, err error) error {
	err = translateAgentTimeout(ctx, err)
	if errorCategory(err) == categoryTimeout {
		return err
	}
	return categorizedError{categoryMCPGateway, err.Error()}
}

func withCorrelation(ctx context.Context, req *StepRequest, ref string, attempt int32) context.Context {
	sum := sha256.Sum256([]byte(req.TraceID + "\x00" + req.OutputArtifact + "\x00" + req.StepID + "\x00" + ref + "\x00" + strconv.Itoa(int(attempt))))
	trace := sha256.Sum256([]byte(req.TraceID))
	c := correlation{
		traceID: req.TraceID, stepID: req.StepID, agentRef: ref, workflow: req.Workflow, pod: req.DevPod, manifestRef: req.ManifestRef,
		traceparent:     fmt.Sprintf("00-%x-%x-01", trace[:16], sum[:8]),
		activityAttempt: attempt,
		executionID:     req.ExecutionID, parentExecutionID: req.ParentExecutionID,
	}
	if activity.IsActivity(ctx) {
		info := activity.GetInfo(ctx)
		if c.executionID == "" {
			c.executionID = info.WorkflowExecution.RunID
		}
		c.activityID = info.ActivityID
	}
	return context.WithValue(ctx, correlationKey{}, c)
}

func withModelTurn(ctx context.Context, turn int) context.Context {
	c, ok := ctx.Value(correlationKey{}).(correlation)
	if !ok {
		return ctx
	}
	c.turn = turn
	return context.WithValue(ctx, correlationKey{}, c)
}

func toolOperation(ctx context.Context, id string) string {
	c, _ := ctx.Value(correlationKey{}).(correlation)
	return fmt.Sprintf("%s/%s/%s/%d/%s", c.executionID, c.stepID, c.member, c.turn, id)
}

func setCorrelationHeaders(req *http.Request) {
	if c, ok := req.Context().Value(correlationKey{}).(correlation); ok {
		req.Header.Set("X-Trace-Id", c.traceID)
		req.Header.Set("X-Step-Id", c.stepID)
		req.Header.Set("X-Agent-Ref", c.agentRef)
		if c.executionID != "" {
			req.Header.Set("X-Execution-Id", c.executionID)
		}
		if c.parentExecutionID != "" {
			req.Header.Set("X-Parent-Execution-Id", c.parentExecutionID)
		}
		if c.activityID != "" {
			req.Header.Set("X-Activity-Id", c.activityID)
		}
		req.Header.Set("X-Activity-Attempt", strconv.Itoa(int(c.activityAttempt)))
		if c.turn > 0 {
			req.Header.Set("X-Turn", strconv.Itoa(c.turn))
		}
		if req.Header.Get("Traceparent") == "" {
			req.Header.Set("Traceparent", c.traceparent)
		}
	}
	otel.GetTextMapPropagator().Inject(req.Context(), propagation.HeaderCarrier(req.Header))
}

// eventSpan starts the span of an event and returns a copy of the event with the span's IDs.
func eventSpan(ctx context.Context, event *RunEvent, spanName string, attrs ...attribute.KeyValue) (context.Context, RunEvent, trace.Span) {
	if c, ok := ctx.Value(correlationKey{}).(correlation); ok {
		attrs = append(attrs, attribute.String("factory.trace_id", c.traceID))
		if c.executionID != "" {
			attrs = append(attrs, attribute.String("factory.execution_id", c.executionID))
		}
		if c.parentExecutionID != "" {
			attrs = append(attrs, attribute.String("factory.parent_execution_id", c.parentExecutionID))
		}
	}
	ctx, span := otel.Tracer("opensoftwarefactory/agent").Start(ctx, spanName, trace.WithAttributes(attrs...))
	started := *event
	sc := span.SpanContext()
	if sc.IsValid() {
		started.TraceID, started.SpanID = sc.TraceID().String(), sc.SpanID().String()
	}
	return ctx, started, span
}

// finishEventSpan ends the span and returns a finished copy of the event.
func finishEventSpan(event *RunEvent, span trace.Span, status string, err error) RunEvent {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, errorCategory(err))
	} else {
		span.SetStatus(codes.Ok, status)
	}
	span.End()
	return finishEvent(event, status, err)
}

// inputArtifacts lists the object IDs of the step's inputs in list order.
func inputArtifacts(req *StepRequest) []string {
	ids := make([]string, 0, len(req.Inputs))
	for _, item := range req.Inputs {
		ids = append(ids, item.Artifact)
	}
	return ids
}

func promptEvidencePrefix(output string, attempt int32) string {
	parts := strings.Split(output, "/")
	if len(parts) >= 3 && parts[0] == "runs" {
		return strings.Join([]string{parts[0], parts[1], "_evidence", strings.Join(parts[2:], "/"), "attempt-" + strconv.Itoa(int(attempt))}, "/")
	}
	return output + ".evidence/attempt-" + strconv.Itoa(int(attempt))
}

func attemptOf(ctx context.Context) int32 {
	if activity.IsActivity(ctx) {
		return activity.GetInfo(ctx).Attempt
	}
	return 1
}

func errorCategory(err error) string {
	var categorized interface{ ErrorCategory() string }
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return categoryCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return categoryTimeout
	case temporal.IsApplicationError(err):
		return "application"
	case errors.As(err, &categorized):
		return categorized.ErrorCategory()
	default:
		return "transport"
	}
}

// finishEvent returns a copy of the event with its end time, duration, status and error set.
func finishEvent(event *RunEvent, status string, err error) RunEvent {
	finished := *event
	finished.Finished = time.Now().UTC()
	finished.DurationMS = max(0, finished.Finished.Sub(finished.Started).Milliseconds())
	finished.ProcessingTimeMS = int64Ptr(finished.DurationMS)
	finished.Status = status
	if err != nil {
		finished.Error, finished.Category = err.Error(), errorCategory(err)
	}
	return finished
}

func int64Ptr(value int64) *int64 { return &value }

func addEstimate(total **int64, value int64) {
	if *total == nil {
		*total = int64Ptr(value)
		return
	}
	**total += value
}

func addReported(total **int64, incomplete *bool, value *int64) {
	if *incomplete {
		return
	}
	if value == nil {
		*total = nil
		*incomplete = true
		return
	}
	if *total == nil {
		copied := *value
		*total = &copied
		return
	}
	**total += *value
}

func addUsage(total **usage, current *usage) {
	if *total == nil {
		*total = &usage{}
	}
	if current == nil {
		current = &usage{}
	}
	addReported(&(*total).PromptTokens, &(*total).promptIncomplete, current.PromptTokens)
	addReported(&(*total).CompletionTokens, &(*total).completionIncomplete, current.CompletionTokens)
	addReported(&(*total).TotalTokens, &(*total).totalIncomplete, current.TotalTokens)
	addReported(&(*total).CachedInputTokens, &(*total).cachedIncomplete, current.CachedInputTokens)
	addReported(&(*total).ReasoningTokens, &(*total).reasoningIncomplete, current.ReasoningTokens)
}

// finalModelInputEstimate describes only the initial serialized request represented by the handoff.
func finalModelInputEstimate(events []RunEvent) *int64 {
	for i := range events {
		if events[i].Kind == kindModelCall && events[i].EstimatedInputTokens != nil {
			return events[i].EstimatedInputTokens
		}
	}
	return nil
}

// Service runs pinned agent definitions as Temporal step activities.
type Service struct {
	HTTP           *http.Client
	Logger         *slog.Logger
	Store          Store
	WorkerKey      string
	LLMURL         string
	EvaluationURL  string
	ToolGatewayURL string
	MCPGatewayURL  string
	Settings       agentSettings
}

var refPart = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// parseRef splits a pinned reference like "intake@v1" or "intake/triage@v2": the name may
// sit in groups, at most four segments deep, as in the registry.
func parseRef(ref string) (name, version string, err error) {
	name, version, ok := strings.Cut(ref, "@")
	if !ok || !validName(name) || !refPart.MatchString(version) {
		return "", "", fmt.Errorf("agent reference %q must be <name>@<version>", ref)
	}
	return name, version, nil
}

// validName accepts a name of one to four segments separated by "/".
func validName(name string) bool {
	parts := strings.Split(name, "/")
	if len(parts) > 4 {
		return false
	}
	for _, p := range parts {
		if !refPart.MatchString(p) {
			return false
		}
	}
	return true
}

func startHeartbeat(ctx context.Context, note string, interval time.Duration) func() {
	if !activity.IsActivity(ctx) {
		return func() {}
	}
	done := make(chan struct{})
	var once sync.Once
	activity.RecordHeartbeat(ctx, note)
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				activity.RecordHeartbeat(ctx, note)
			}
		}
	}()
	return func() { once.Do(func() { close(done) }) }
}

func stepShutdownMarker(traceID, stepID string) string {
	traceID = strings.TrimSpace(traceID)
	stepID = strings.TrimSpace(stepID)
	if traceID == "" || stepID == "" {
		return ""
	}
	return "runs/" + traceID + "/steps/" + stepID + "/shutdown.json"
}

type shutdownMarkersKey struct{}

func withShutdownMarkers(ctx context.Context, markers ...string) context.Context {
	var cleaned []string
	for _, m := range markers {
		if m = strings.TrimSpace(m); m != "" {
			cleaned = append(cleaned, m)
		}
	}
	if len(cleaned) == 0 {
		return ctx
	}
	return context.WithValue(ctx, shutdownMarkersKey{}, cleaned)
}

func shutdownMarkersFromContext(ctx context.Context) []string {
	v, _ := ctx.Value(shutdownMarkersKey{}).([]string)
	return v
}

func (s *Service) shutdownRequested(ctx context.Context, markers ...string) bool {
	if s.Store == nil {
		return false
	}
	for _, marker := range markers {
		marker = strings.TrimSpace(marker)
		if marker == "" {
			continue
		}
		if _, err := s.Store.Get(ctx, marker); err == nil {
			return true
		}
	}
	return false
}

// Process runs the step's agent and stores its final answer and run record.
func (s *Service) Process(ctx context.Context, req *StepRequest) (result StepResult, retErr error) {
	if req == nil {
		return StepResult{}, temporal.NewNonRetryableApplicationError("step request is missing", "InvalidStepRequest", nil)
	}
	stopHB := startHeartbeat(ctx, "running", s.Settings.HeartbeatInterval)
	defer stopHB()
	executionID := req.ExecutionID
	if activity.IsActivity(ctx) {
		executionID = activity.GetInfo(ctx).WorkflowExecution.RunID
	}
	ctx, processSpan := otel.Tracer("opensoftwarefactory/agent").Start(ctx, "agent.process",
		trace.WithAttributes(attribute.String("factory.trace_id", req.TraceID), attribute.String("factory.execution_id", executionID), attribute.String("factory.parent_execution_id", req.ParentExecutionID), attribute.String("factory.step", req.StepID), attribute.String("factory.agent", req.Agent)))
	defer processSpan.End()
	started := time.Now().UTC()
	attempt := attemptOf(ctx)
	record := RunRecord{Agent: req.Agent, Started: started, Attempt: attempt, Status: statusRunning, Messages: []any{}, TraceID: req.TraceID}
	record.ExecutionID, record.ParentExecutionID, record.ActivityAttempt = executionID, req.ParentExecutionID, attempt
	if activity.IsActivity(ctx) {
		record.ActivityID = activity.GetInfo(ctx).ActivityID
	}
	ctx = withCorrelation(ctx, req, req.Agent, attempt)
	if sc := processSpan.SpanContext(); sc.IsValid() {
		record.TraceID, record.SpanID = sc.TraceID().String(), sc.SpanID().String()
	}
	meta := Meta{Creator: "agent:" + req.Agent, TraceID: req.TraceID}
	log := s.Logger.With("trace_id", record.TraceID, "step", req.StepID, "agent", req.Agent,
		"attempt", attempt, "span_id", record.SpanID)
	if err := s.persistRunRecord(&record, req.OutputArtifact, meta); err != nil {
		return StepResult{}, fmt.Errorf("persisting agent start checkpoint: %w", err)
	}
	defer func() {
		if retErr != nil {
			retErr = agentActivityError(ctx, retErr)
		}
		record.Finished = time.Now().UTC()
		record.ProcessingTimeMS = int64Ptr(max(int64(0), record.Finished.Sub(started).Milliseconds()))
		switch {
		case retErr != nil:
			record.Status = statusFailed
			record.Error = retErr.Error()
			if errors.Is(retErr, context.Canceled) {
				record.Status = statusCanceled
			}
		case result.Blocked != "":
			record.Status = statusBlocked
			record.Error = result.Blocked
		default:
			record.Status = statusCompleted
		}
		if err := s.persistRunRecord(&record, req.OutputArtifact, meta); err != nil {
			log.Error("persisting agent run record failed", "error", err)
			if retErr == nil {
				retErr = fmt.Errorf("writing run record: %w", err)
				result = StepResult{}
				record.Status = statusFailed
				record.Error = retErr.Error()
			}
		}
		if retErr != nil {
			processSpan.RecordError(retErr)
			processSpan.SetStatus(codes.Error, errorCategory(retErr))
			log.Error("agent failed", "status", record.Status, "error", retErr)
		} else {
			processSpan.SetStatus(codes.Ok, record.Status)
			log.Info("agent completed", "status", record.Status, "model_calls", record.ModelCalls)
		}
	}()
	name, version, err := parseRef(req.Agent)
	if err != nil {
		return StepResult{}, temporal.NewNonRetryableApplicationError(err.Error(), "InvalidAgent", nil)
	}
	ref := name + "@" + version
	ctx = withCorrelation(ctx, req, ref, attempt)
	pods := req.Pods
	if len(pods) == 0 {
		ctx = withDevPod(ctx, req.DevPod, ref, req.TraceID)
	} else {
		ctx = withDevPods(ctx, pods, ref, req.TraceID)
	}
	ctx = withSkills(ctx, req.Skills, req.SkillScriptTimeoutSeconds)
	record.Agent = ref
	meta.Creator = "agent:" + ref
	log = s.Logger.With("trace_id", record.TraceID, "step", req.StepID, "agent", ref,
		"attempt", attempt, "span_id", record.SpanID)

	ctx = withAssignment(ctx)
	defer func() {
		if releaseErr := s.releaseAssignment(ctx); releaseErr != nil {
			retErr = errors.Join(retErr, releaseErr)
		}
	}()
	prompt, def, err := s.loadAgent(ctx, name, version)
	if err != nil {
		return StepResult{}, err
	}
	ctx, cancelTimeout := withAgentTimeout(ctx, ref, req.TimeoutSeconds, def.TimeoutSeconds)
	defer cancelTimeout()
	record.Model, record.Effort = def.Models[0], def.Effort
	record.Temperature = def.Temperature
	evidencePrefix := promptEvidencePrefix(req.OutputArtifact, attempt)
	record.PromptEvidence = &PromptEvidence{
		AgentSourceArtifact:  "agents/" + name + "/" + version + "/systemprompt.md",
		SourcePromptArtifact: evidencePrefix + "/systemprompt.source.md",
	}
	if putErr := s.Store.Put(ctx, record.PromptEvidence.SourcePromptArtifact, []byte(prompt), meta); putErr != nil {
		return StepResult{}, fmt.Errorf("writing source system prompt evidence: %w", putErr)
	}
	if checkpointErr := s.checkpointRunRecord(&record, req.OutputArtifact, meta, log); checkpointErr != nil {
		return StepResult{}, checkpointErr
	}
	policyTokens, policyParseErr := parsePolicyTokens(prompt)
	if policyParseErr != nil || len(policyTokens) > 0 {
		compileCtx, compileEvent, compileSpan := eventSpan(ctx, &RunEvent{Kind: "policy_compilation", Name: "compile policies", Status: statusRunning, Started: time.Now().UTC()}, "agent.policy_compilation")
		record.Events = append(record.Events, compileEvent)
		if checkpointErr := s.checkpointRunRecord(&record, req.OutputArtifact, meta, log); checkpointErr != nil {
			return StepResult{}, checkpointErr
		}
		var policies []resolvedPolicy
		prompt, policies, err = s.compilePrompt(compileCtx, prompt)
		if err != nil {
			record.Events[len(record.Events)-1] = finishEventSpan(&compileEvent, compileSpan, statusFailed, categorizedError{"policy_registry", err.Error()})
			checkpointErr := s.checkpointRunRecord(&record, req.OutputArtifact, meta, log)
			log.Error("policy compilation failed", "error", err)
			var required requiredPolicyError
			if errors.As(err, &required) {
				return StepResult{}, errors.Join(temporal.NewNonRetryableApplicationError(err.Error(), "InvalidAgent", nil), checkpointErr)
			}
			return StepResult{}, errors.Join(err, checkpointErr)
		}
		provenance := make([]string, 0, len(policies))
		for _, policy := range policies {
			snapshot := evidencePrefix + "/policies/" + policy.ID + "/" + policy.Version + "/policy.md"
			if putErr := s.Store.Put(compileCtx, snapshot, []byte(policy.Content), meta); putErr != nil {
				evidenceErr := fmt.Errorf("writing policy evidence %q: %w", policy.ID, putErr)
				record.Events[len(record.Events)-1] = finishEventSpan(&compileEvent, compileSpan, statusFailed, evidenceErr)
				checkpointErr := s.checkpointRunRecord(&record, req.OutputArtifact, meta, log)
				return StepResult{}, errors.Join(evidenceErr, checkpointErr)
			}
			record.PromptEvidence.Policies = append(record.PromptEvidence.Policies, PolicyEvidence{
				ID: policy.ID, Version: policy.Version,
				SourceArtifact:   "policies/" + policy.ID + "/" + policy.Version + "/policy.md",
				SnapshotArtifact: snapshot,
			})
			provenance = append(provenance, policy.ID+"@"+policy.Version)
		}
		compileEvent.Policies = provenance
		record.Events[len(record.Events)-1] = finishEventSpan(&compileEvent, compileSpan, statusCompleted, nil)
		record.Events[len(record.Events)-1].Policies = provenance
		if checkpointErr := s.checkpointRunRecord(&record, req.OutputArtifact, meta, log); checkpointErr != nil {
			return StepResult{}, checkpointErr
		}
		log.Info("policy compilation completed", "policies", provenance)
	}
	skillNote, skillEvidence, err := s.loadSkillNote(ctx, req.Skills)
	if err != nil {
		return StepResult{}, err
	}
	prompt += skillNote
	record.PromptEvidence.Skills = skillEvidence
	record.PromptEvidence.EffectivePromptArtifact = evidencePrefix + "/systemprompt.effective.md"
	if putErr := s.Store.Put(ctx, record.PromptEvidence.EffectivePromptArtifact, []byte(prompt), meta); putErr != nil {
		return StepResult{}, fmt.Errorf("writing effective system prompt evidence: %w", putErr)
	}
	if checkpointErr := s.checkpointRunRecord(&record, req.OutputArtifact, meta, log); checkpointErr != nil {
		return StepResult{}, checkpointErr
	}
	// Each tool round needs one model call, and the answer one more.
	maxCalls := def.turns()

	user, err := s.firstMessage(ctx, req, *def.UnpackInputs || req.ManifestRef != "")
	if err != nil {
		return StepResult{}, err
	}
	if strings.TrimSpace(req.Ping) != "" {
		user += "\n\n[Scheduled ping]\n" + strings.TrimSpace(req.Ping)
	}
	if len(pods) > 0 {
		user += devPodsNote(def.Commands, pods)
	} else if strings.TrimSpace(req.DevPod) != "" {
		user += devPodNote(def.Commands)
	}

	var tools []any
	routes := map[string]toolRoute{}
	if selected := skillTools(ctx, def.Tools); len(selected) > 0 {
		eventCtx, event, eventTrace := eventSpan(ctx, &RunEvent{Kind: "tool_discovery", Name: "discover tools", Status: statusRunning, Started: time.Now().UTC(), Inputs: inputArtifacts(req)}, "agent.tool_discovery")
		record.Events = append(record.Events, event)
		if checkpointErr := s.checkpointRunRecord(&record, req.OutputArtifact, meta, log); checkpointErr != nil {
			return StepResult{}, checkpointErr
		}
		if tools, routes, err = s.discoverTools(eventCtx, selected); err != nil {
			err = translateAgentTimeout(ctx, err)
			record.Events[len(record.Events)-1] = finishEventSpan(&event, eventTrace, statusFailed, mcpGatewayOrTimeout(ctx, err))
			checkpointErr := s.checkpointRunRecord(&record, req.OutputArtifact, meta, log)
			if errorCategory(err) == categoryTimeout {
				return StepResult{}, errors.Join(err, checkpointErr)
			}
			return StepResult{}, errors.Join(fmt.Errorf("agent %s cannot start: %w", req.Agent, err), checkpointErr)
		}
		record.Events[len(record.Events)-1] = finishEventSpan(&event, eventTrace, statusCompleted, nil)
		if err := s.checkpointRunRecord(&record, req.OutputArtifact, meta, log); err != nil {
			return StepResult{}, err
		}
		defer closeToolRoutes(routes, log)
	}

	messages := []any{
		map[string]string{"role": roleSystem, "content": prompt},
		map[string]string{"role": roleUser, "content": user},
	}
	record.Messages = messages
	var total *usage
	anyReportedUsage := false
	calls := 0
	answer := ""
	done := false
	stopInjected := false
	blocked := ""
	for calls < maxCalls && !done {
		if ctx.Err() != nil {
			return StepResult{}, translateAgentTimeout(ctx, ctx.Err())
		}
		calls++
		record.ModelCalls = calls
		record.Messages = messages
		modelRequest := def.chatRequest(messages, tools)
		inputEstimate := estimateJSONTokens(modelRequest)
		eventCtx, event, eventTrace := eventSpan(ctx, &RunEvent{Kind: kindModelCall, Name: "chat completion", Model: def.Models[0], Turn: calls, Status: statusRunning, Started: time.Now().UTC(), Inputs: inputArtifacts(req), EstimatedInputTokens: &inputEstimate, EstimationMethod: estimationMethod}, "agent.model_call", attribute.String("gen_ai.request.model", def.Models[0]), attribute.Int("factory.turn", calls))
		record.Events = append(record.Events, event)
		if err := s.checkpointRunRecord(&record, req.OutputArtifact, meta, log); err != nil {
			return StepResult{}, err
		}
		c, err := chat(withModelTurn(eventCtx, calls), s.HTTP, s.LLMURL, &modelRequest)
		addEstimate(&record.EstimatedInputTokens, inputEstimate)
		record.EstimationMethod = estimationMethod
		if err != nil {
			err = translateAgentTimeout(ctx, err)
			record.Events[len(record.Events)-1] = finishEventSpan(&event, eventTrace, statusFailed, err)
			log.Warn("model call completed", "model", def.Models[0], "turn", calls, "status", statusFailed,
				"estimated_input_tokens", inputEstimate, "estimation_method", estimationMethod,
				"processing_time_ms", record.Events[len(record.Events)-1].DurationMS, "error_category", errorCategory(err))
			checkpointErr := s.checkpointRunRecord(&record, req.OutputArtifact, meta, log)
			return StepResult{}, errors.Join(err, checkpointErr)
		}
		record.Events[len(record.Events)-1] = finishEventSpan(&event, eventTrace, statusCompleted, nil)
		record.Events[len(record.Events)-1].MeasurementID = c.MeasurementID
		addUsage(&total, c.Usage)
		if c.Usage != nil {
			anyReportedUsage = true
			record.Events[len(record.Events)-1].Usage = c.Usage
		}
		outputEstimate := estimateTokens(string(c.Message))
		processingMS := record.Events[len(record.Events)-1].DurationMS
		record.Events[len(record.Events)-1].EstimatedOutputTokens = &outputEstimate
		record.Events[len(record.Events)-1].ProcessingTimeMS = &processingMS
		record.Events[len(record.Events)-1].EstimationMethod = estimationMethod
		addEstimate(&record.EstimatedOutputTokens, outputEstimate)
		log.Info("model call completed", "model", def.Models[0], "turn", calls,
			"status", record.Events[len(record.Events)-1].Status,
			"estimated_input_tokens", inputEstimate, "estimated_output_tokens", outputEstimate,
			"estimation_method", estimationMethod, "processing_time_ms", processingMS)
		messages = append(messages, c.Message)
		record.Messages, record.ModelCalls = messages, calls
		if anyReportedUsage {
			record.Usage = total
		}
		if err := s.checkpointRunRecord(&record, req.OutputArtifact, meta, log); err != nil {
			return StepResult{}, err
		}
		if len(c.ToolCalls) == 0 && len(tools) > 0 && def.OutputContract != nil && validateOutput(c.Content, *def.OutputContract) != outputValid {
			// Constrain the final document in a separate, tool-free turn. This turn
			// uses the same budget, trace and evidence as the action phase.
			if err := unresolvedPublishError(ctx); err != nil {
				return StepResult{}, err
			}
			tools = nil
			messages = append(messages, map[string]string{"role": roleUser, "content": "Produce the final JSON document from the recorded results. Preserve exact values and report missing evidence. Return only the document."})
			continue
		}
		if len(c.ToolCalls) > 0 && len(tools) == 0 && def.OutputContract != nil {
			return StepResult{}, errors.New("output contract requires a document, received a tool call")
		}
		if len(c.ToolCalls) == 0 {
			record.Events[len(record.Events)-1].Output = req.OutputArtifact
			answer, done = c.Content, true
			break
		}
		for _, tc := range c.ToolCalls {
			service := strings.SplitN(tc.Function.Name, "__", 2)[0]
			toolInputEstimate := estimateJSONTokens(map[string]string{"name": tc.Function.Name, "arguments": tc.Function.Arguments})
			eventCtx, event, eventTrace := eventSpan(ctx, &RunEvent{Kind: kindToolCall, Name: tc.Function.Name, ToolCallID: tc.ID, Service: service, Turn: calls, Status: statusRunning, Started: time.Now().UTC(), Inputs: inputArtifacts(req), EstimatedInputTokens: &toolInputEstimate, EstimationMethod: estimationMethod}, "agent.tool_call", attribute.String("gen_ai.tool.name", tc.Function.Name), attribute.String("factory.mcp_service", service), attribute.Int("factory.turn", calls))
			record.Events = append(record.Events, event)
			if err := s.checkpointRunRecord(&record, req.OutputArtifact, meta, log); err != nil {
				return StepResult{}, err
			}
			text, toolFailed, err := s.runTool(withModelTurn(eventCtx, calls), routes, tc)
			if err != nil {
				err = translateAgentTimeout(ctx, err)
				finished := finishEventSpan(&event, eventTrace, statusFailed, mcpGatewayOrTimeout(ctx, err))
				record.Events[len(record.Events)-1] = finished
				log.Warn("tool output completed", "tool", tc.Function.Name, "turn", calls, "status", statusFailed,
					"estimated_input_tokens", toolInputEstimate, "estimation_method", estimationMethod,
					"processing_time_ms", finished.DurationMS, "error_category", finished.Category)
				checkpointErr := s.checkpointRunRecord(&record, req.OutputArtifact, meta, log)
				log.Warn("tool call completed", "tool", tc.Function.Name, "turn", calls, "outcome", statusFailed,
					"duration_ms", finished.DurationMS, "error_category", finished.Category)
				return StepResult{}, errors.Join(err, checkpointErr)
			}
			status := statusCompleted
			var toolErr error
			if toolFailed {
				status = statusFailed
				toolErr = categorizedError{categoryTool, text}
			}
			finished := finishEventSpan(&event, eventTrace, status, toolErr)
			finished.Warning = skillWarning(routes[tc.Function.Name], text)
			finished.EstimatedInputTokens = &toolInputEstimate
			finished.EstimationMethod = estimationMethod
			toolOutputEstimate := estimateTokens(text)
			finished.EstimatedOutputTokens = &toolOutputEstimate
			finished.ProcessingTimeMS = int64Ptr(finished.DurationMS)
			record.Events[len(record.Events)-1] = finished
			log.Info("tool output completed", "tool", tc.Function.Name, "turn", calls,
				"status", finished.Status, "estimated_input_tokens", toolInputEstimate,
				"estimated_output_tokens", finished.EstimatedOutputTokens,
				"estimation_method", estimationMethod, "processing_time_ms", finished.DurationMS)
			if toolFailed {
				log.Warn("tool call completed", "tool", tc.Function.Name, "turn", calls, "outcome", statusFailed,
					"duration_ms", finished.DurationMS, "error_category", finished.Category)
			} else {
				log.Info("tool call completed", "tool", tc.Function.Name, "turn", calls, "outcome", "success",
					"duration_ms", finished.DurationMS)
			}
			messages = append(messages, map[string]string{"role": roleTool, "tool_call_id": tc.ID, "content": text})
			record.Messages = messages
			if err := s.checkpointRunRecord(&record, req.OutputArtifact, meta, log); err != nil {
				return StepResult{}, err
			}
			// A successful report_blocked ends the work at once: the reason is the output.
			if reason, ok := blockedReason(ctx); ok {
				record.Events[len(record.Events)-1].Output = req.OutputArtifact
				answer, blocked, done = reason, reason, true
				break
			}
		}
		if !done && !stopInjected && s.shutdownRequested(ctx, req.ShutdownMarker, stepShutdownMarker(req.TraceID, req.StepID)) {
			stopInjected = true
			messages = append(messages, map[string]string{
				"role":    roleUser,
				"content": "[Shutdown requested]\nA cooperative shutdown was requested for this run or step. Finish any essential wrap-up cleanly and return your final response now.",
			})
			record.Messages = messages
		}
	}
	if !done {
		return StepResult{}, fmt.Errorf("agent %s gave no final answer within its turn limit (max_turns=%d)", ref, maxCalls)
	}
	if pubErr := unresolvedPublishError(ctx); pubErr != nil {
		return StepResult{}, pubErr
	}

	if len(record.Events) > 0 {
		meta.EstimatedInputTokens = finalModelInputEstimate(record.Events)
		finalOutputEstimate := estimateTokens(answer)
		meta.EstimatedOutputTokens = &finalOutputEstimate
		attemptMS := max(int64(0), time.Since(started).Milliseconds())
		meta.ProcessingTimeMS = &attemptMS
		meta.EstimationMethod = estimationMethod
	}
	attemptMS := max(int64(0), time.Since(started).Milliseconds())
	record.ProcessingTimeMS = &attemptMS
	if err := s.Store.Put(ctx, req.OutputArtifact, []byte(answer), meta); err != nil {
		return StepResult{}, fmt.Errorf("writing artifact %q: %w", req.OutputArtifact, err)
	}
	if def.OutputContract != nil {
		record.OutputValidation = validateOutput(answer, *def.OutputContract)
		payload := makeExtractionRequest(req, ref, *def.OutputContract)
		if payload == nil {
			log.Warn("judge extraction not submitted", "reason", "target identity missing")
		} else {
			if err := s.submitExtraction(ctx, payload); err != nil {
				return StepResult{}, fmt.Errorf("submitting judge extraction: %w", err)
			}
			log.Info("judge extraction submitted", "artifact", payload.ArtifactID, "target_trace_id", payload.TargetTraceID, "validation", record.OutputValidation)
		}
	}
	log.Info("agent finished", "model_calls", calls, "artifact", req.OutputArtifact,
		"estimated_input_tokens", meta.EstimatedInputTokens, "estimated_output_tokens", meta.EstimatedOutputTokens,
		"estimation_method", meta.EstimationMethod, "processing_time_ms", meta.ProcessingTimeMS)
	return StepResult{Artifact: req.OutputArtifact, Blocked: blocked}, nil
}

// checkpointRunRecord makes an in-flight operation and the conversation leading to it durable.
// The agent stops before continuing when durability is unavailable, so no external call can
// complete without a record of what was in flight.
func (s *Service) checkpointRunRecord(record *RunRecord, output string, meta Meta, log *slog.Logger) error {
	if err := s.persistRunRecord(record, output, meta); err != nil {
		log.Warn("persisting agent checkpoint failed", "error", err)
		return fmt.Errorf("persisting agent checkpoint: %w", err)
	}
	return nil
}

func (s *Service) persistRunRecord(record *RunRecord, output string, meta Meta) error {
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	parent := context.Background()
	if traceID, traceErr := trace.TraceIDFromHex(record.TraceID); traceErr == nil {
		if spanID, spanErr := trace.SpanIDFromHex(record.SpanID); spanErr == nil {
			parent = trace.ContextWithRemoteSpanContext(parent, trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: spanID, TraceFlags: trace.FlagsSampled, Remote: true}))
		}
	}
	ctx, cancel := context.WithTimeout(parent, s.Settings.ChatSaveTimeout)
	defer cancel()
	attemptID := output + ".attempt-" + strconv.Itoa(int(record.Attempt)) + ".run.json"
	if err = s.Store.Put(ctx, attemptID, data, meta); err != nil {
		return fmt.Errorf("writing attempt record: %w", err)
	}
	if err = s.Store.Put(ctx, output+".run.json", data, meta); err != nil {
		return fmt.Errorf("writing latest record: %w", err)
	}
	return nil
}

// loadAgent fetches systemprompt.md and agent.json from the assigned gateway context.
func (s *Service) loadAgent(ctx context.Context, name, version string) (prompt string, def Definition, err error) {
	u := strings.TrimRight(s.ToolGatewayURL, "/") + "/internal/runtime"
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, u, http.NoBody)
	if err != nil {
		return "", Definition{}, err
	}
	setAssignment(hreq)
	hreq.Header.Set("Authorization", "Bearer "+s.WorkerKey)
	resp, err := s.HTTP.Do(hreq)
	if err != nil {
		return "", Definition{}, fmt.Errorf("runtime assignment: %w", err)
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode == http.StatusOK {
		token := resp.Header.Get("X-Factory-Assignment")
		if token == "" {
			return "", Definition{}, errors.New("missing gateway assignment")
		}
		lease, ok := ctx.Value(assignmentKey{}).(*assignment)
		if !ok {
			return "", Definition{}, errors.New("worker assignment context is missing")
		}
		lease.token = token
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", Definition{}, fmt.Errorf("runtime assignment: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return "", Definition{}, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("agent %s@%s not found in registry", name, version), "AgentNotFound", nil,
		)
	}
	if resp.StatusCode/100 != 2 {
		return "", Definition{}, fmt.Errorf("runtime assignment: POST %s: %s", u, resp.Status)
	}
	var entry struct {
		Files struct {
			Prompt     string     `json:"systemprompt.md"`
			Definition Definition `json:"agent.json"`
		} `json:"files"`
	}
	err = json.Unmarshal(body, &entry)
	if err != nil {
		return "", Definition{}, fmt.Errorf("runtime assignment: invalid response: %w", err)
	}
	if len(entry.Files.Definition.Models) == 0 || entry.Files.Definition.Models[0] == "" {
		return "", Definition{}, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("agent %s@%s: agent.json lists no models", name, version), "InvalidAgent", nil,
		)
	}
	if entry.Files.Definition.UnpackInputs == nil {
		return "", Definition{}, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("agent %s@%s: agent.json has no \"unpack_inputs\"; it must be true or false", name, version), "InvalidAgent", nil,
		)
	}
	if entry.Files.Definition.TimeoutSeconds <= 0 {
		return "", Definition{}, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("agent %s@%s: agent.json has no positive \"timeout_seconds\"", name, version), appErrInvalidAgent, nil,
		)
	}
	return entry.Files.Prompt, entry.Files.Definition, nil
}

// rejectionSentence ends a first message that carries a rejection.
const rejectionSentence = "Change your previous result so that the rejection no longer applies. Keep what was not criticised."

// rejectionKind reports whether an input item is one a rejected gate sent back.
func rejectionKind(kind string) bool {
	return kind == inputKindRejection || kind == inputKindPrevious || kind == inputKindReviewed
}

// firstMessage renders the documented first user message. With unpack it loads every input
// and writes its content. Without it, it lists only the references. Both keep the list order,
// with the items a rejected gate sent back after the normal inputs.
func (s *Service) firstMessage(ctx context.Context, req *StepRequest, unpack bool) (string, error) {
	parts := []string{fmt.Sprintf("Trace: %s\nWorkflow: %s\nStep: %s\nOutput artifact: %s",
		req.TraceID, req.Workflow, req.StepID, req.OutputArtifact)}
	var normal, back []InputItem
	for _, item := range req.Inputs {
		if rejectionKind(item.Kind) {
			back = append(back, item)
		} else {
			normal = append(normal, item)
		}
	}
	if !unpack {
		if len(normal) > 0 {
			lines := []string{"Inputs (read each with get_artifact):"}
			for _, item := range normal {
				lines = append(lines, fmt.Sprintf("- %q round %d: object %s", item.Source, item.Round, item.Artifact))
			}
			parts = append(parts, strings.Join(lines, "\n"))
		}
		if len(back) > 0 {
			lines := []string{"Rejection (read each with get_artifact):"}
			for _, item := range back {
				switch item.Kind {
				case inputKindRejection:
					lines = append(lines, fmt.Sprintf("- rejection from %q round %d: object %s", item.Source, item.Round, item.Artifact))
				case inputKindPrevious:
					lines = append(lines, fmt.Sprintf("- your previous result round %d: object %s", item.Round, item.Artifact))
				default:
					lines = append(lines, fmt.Sprintf("- reviewed input %q round %d: object %s", item.Source, item.Round, item.Artifact))
				}
			}
			parts = append(parts, strings.Join(lines, "\n"), rejectionSentence)
		}
		return strings.Join(parts, "\n\n"), nil
	}
	// The round is written only for a source that appears more than once.
	perSource := map[string]int{}
	for _, item := range normal {
		perSource[item.Source]++
	}
	for _, item := range normal {
		data, err := s.Store.Get(ctx, item.Artifact)
		if err != nil {
			return "", fmt.Errorf("reading artifact %q: %w", item.Artifact, err)
		}
		round := ""
		if perSource[item.Source] > 1 {
			round = fmt.Sprintf(" round %d", item.Round)
		}
		parts = append(parts, fmt.Sprintf("## Input %q%s (object %s)\n%s", item.Source, round, item.Artifact, data))
	}
	for _, item := range back {
		data, err := s.Store.Get(ctx, item.Artifact)
		if err != nil {
			return "", fmt.Errorf("reading artifact %q: %w", item.Artifact, err)
		}
		switch item.Kind {
		case inputKindRejection:
			// The decision record names the gate and holds the person's reason. A record that
			// cannot be read as such is shown as it is.
			gate, reason := item.Source, string(data)
			var decision struct {
				Comment *string `json:"comment"`
				Step    string  `json:"step"`
			}
			if json.Unmarshal(data, &decision) == nil && decision.Comment != nil {
				reason = *decision.Comment
				if decision.Step != "" {
					gate = decision.Step
				}
			}
			parts = append(parts, fmt.Sprintf("## Rejection from %q (round %d)\n%s", gate, item.Round, reason))
		case inputKindPrevious:
			parts = append(parts, fmt.Sprintf("## Your previous result (round %d) (object %s)\n%s", item.Round, item.Artifact, data))
		default:
			parts = append(parts, fmt.Sprintf("## Input %q round %d (object %s)\n%s", item.Source, item.Round, item.Artifact, data))
		}
	}
	if len(back) > 0 {
		parts = append(parts, rejectionSentence)
	}
	return strings.Join(parts, "\n\n"), nil
}

type configuredTool struct {
	ref, server, name string
}

type toolRoute struct {
	client *mcpClient
	server string // the MCP service the tool belongs to
	name   string
}

func parseConfiguredTool(ref string) (configuredTool, error) {
	server, name, ok := strings.Cut(ref, "/")
	if !ok || !refPart.MatchString(server) || strings.TrimSpace(name) == "" {
		return configuredTool{}, fmt.Errorf("tool reference %q must be <server>/<tool>", ref)
	}
	return configuredTool{ref: ref, server: server, name: name}, nil
}

func modelToolName(ref string, used map[string]string) string {
	var b strings.Builder
	for _, r := range strings.Replace(ref, "/", "__", 1) {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	alias := b.String()
	if len(alias) <= 64 && (used[alias] == "" || used[alias] == ref) {
		return alias
	}
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(ref)))[:8]
	if len(alias) > 55 {
		alias = alias[:55]
	}
	return alias + "_" + sum
}

const namespacesPath = "/api/namespaces"

func (s *Service) toolGatewayNamespaces(ctx context.Context) (namespaces map[string]bool, err error) {
	base := strings.TrimRight(strings.TrimSpace(s.ToolGatewayURL), "/")
	if base == "" {
		return nil, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+namespacesPath, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("requesting tool gateway namespaces: %w", err)
	}
	client := s.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("listing tool gateway namespaces: %w", err)
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode != http.StatusOK {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, s.Settings.MaxToolGatewayErrorBytes))
		if readErr != nil {
			return nil, fmt.Errorf("listing tool gateway namespaces: HTTP %d (reading body: %w)", resp.StatusCode, readErr)
		}
		return nil, fmt.Errorf("listing tool gateway namespaces: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload struct {
		Namespaces []string `json:"namespaces"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decoding tool gateway namespaces: %w", err)
	}
	namespaces = make(map[string]bool, len(payload.Namespaces))
	for _, ns := range payload.Namespaces {
		if ns != "" {
			namespaces[ns] = true
		}
	}
	return namespaces, nil
}

// discoverTools asks tool-gateway for built-in factory namespaces and mcp-gateway for external MCP services.
func (s *Service) discoverTools(ctx context.Context, selected []string) (tools []any, routes map[string]toolRoute, err error) {
	byServer := map[string][]configuredTool{}
	seenRef := map[string]bool{}
	for _, ref := range selected {
		tool, parseErr := parseConfiguredTool(ref)
		if parseErr != nil {
			return nil, nil, temporal.NewNonRetryableApplicationError(parseErr.Error(), "InvalidAgent", nil)
		}
		if !seenRef[ref] {
			seenRef[ref] = true
			byServer[tool.server] = append(byServer[tool.server], tool)
		}
	}
	servers := make([]string, 0, len(byServer))
	for server := range byServer {
		servers = append(servers, server)
	}
	sort.Strings(servers)
	factoryNamespaces, nsErr := s.toolGatewayNamespaces(ctx)
	if nsErr != nil {
		return nil, nil, nsErr
	}
	routes = map[string]toolRoute{}
	aliases := map[string]string{}
	clients := []*mcpClient{}
	closeClients := func() error {
		var closeErrs []error
		for _, client := range clients {
			if closeErr := client.close(); closeErr != nil {
				closeErrs = append(closeErrs, closeErr)
			}
		}
		return errors.Join(closeErrs...)
	}
	toolBase := strings.TrimRight(s.ToolGatewayURL, "/")
	mcpBase := strings.TrimRight(s.MCPGatewayURL, "/")
	for _, server := range servers {
		base, gatewayLabel := mcpBase, "the MCP gateway"
		if server == "factory" && !factoryNamespaces[server] {
			return nil, nil, errors.Join(errors.New("factory namespace missing from tool gateway"), closeClients())
		}
		if factoryNamespaces[server] {
			base, gatewayLabel = toolBase, "the tool gateway"
		}
		client := &mcpClient{
			builtIn:               factoryNamespaces[server],
			url:                   base + "/mcp/" + url.PathEscape(server),
			service:               server,
			http:                  s.HTTP,
			maxResponseBytes:      s.Settings.MaxMCPResponseBytes,
			maxSkillResponseBytes: s.Settings.MaxSkillResponseBytes,
			maxErrorBytes:         s.Settings.MaxMCPErrorBytes,
			cleanupTimeout:        s.Settings.MCPCleanupTimeout,
		}
		clients = append(clients, client)
		if connectErr := client.connect(ctx); connectErr != nil {
			return nil, nil, errors.Join(fmt.Errorf("discovering MCP service %q: %w", server, connectErr), closeClients())
		}
		offered, listErr := client.listTools(ctx)
		if listErr != nil {
			return nil, nil, errors.Join(fmt.Errorf("listing MCP service %q: %w", server, listErr), closeClients())
		}
		available := map[string]mcpTool{}
		for _, tool := range offered {
			if _, exists := available[tool.Name]; !exists {
				available[tool.Name] = tool
			}
		}
		for _, selection := range byServer[server] {
			tool, ok := available[selection.name]
			if !ok {
				return nil, nil, errors.Join(fmt.Errorf("configured tool %q is not offered by %s", selection.ref, gatewayLabel), closeClients())
			}
			alias := modelToolName(selection.ref, aliases)
			aliases[alias] = selection.ref
			params := tool.InputSchema
			if len(params) == 0 || string(params) == "null" {
				params = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			if server == devPodService {
				params = trimDevPodSchema(params)
			}
			if server == skillsService {
				params = hideToolArguments(params, skillIdentity)
			}
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{
				"name": alias, "description": tool.Description, "parameters": params,
			}})
			routes[alias] = toolRoute{client: client, server: server, name: selection.name}
		}
	}
	return tools, routes, nil
}

func closeToolRoutes(routes map[string]toolRoute, log *slog.Logger) {
	closed := map[*mcpClient]bool{}
	for _, route := range routes {
		if !closed[route.client] {
			closed[route.client] = true
			if err := route.client.close(); err != nil {
				log.Warn("closing MCP session failed", "error", err)
			}
		}
	}
}

// runTool executes one tool call and returns the text for the tool message.
// Problems the model can fix (unknown tool, bad arguments, tool errors) become
// tool output; transport failures fail the activity.
func (s *Service) runTool(ctx context.Context, routes map[string]toolRoute, tc toolCall) (text string, failed bool, err error) {
	alias := tc.Function.Name
	route, ok := routes[alias]
	if !ok {
		return fmt.Sprintf("Error: tool %q is not available", alias), true, nil
	}
	args := json.RawMessage(tc.Function.Arguments)
	if strings.TrimSpace(tc.Function.Arguments) == "" {
		args = json.RawMessage(`{}`)
	}
	var obj map[string]any
	if parseErr := json.Unmarshal(args, &obj); parseErr != nil {
		return fmt.Sprintf("Error: invalid arguments for tool %q: %v", alias, parseErr), true, nil
	}
	devPod := route.server == devPodService
	pod := devPodOf(ctx)
	if route.server == skillsService {
		refusal, argErr := setSkillArguments(ctx, route.name, obj, toolOperation(ctx, tc.ID))
		if refusal != "" || argErr != nil {
			return refusal, refusal != "", argErr
		}
		args, err = json.Marshal(obj)
		if err != nil {
			return "", false, err
		}
	} else if devPod {
		// The harness, which knows the run, sets the pod and who is calling, whatever the
		// model passed. The stored tool call stays as the model wrote it.
		if obj == nil {
			obj = map[string]any{}
		}
		if pod == nil || len(pod.pods) == 0 {
			return fmt.Sprintf("Error: tool %q works in a dev pod, and this run has none. The workflow needs a devpod step before this step.", alias), true, nil
		}
		targetPod, checkout, refusal := pod.target(obj)
		if refusal != "" {
			return "Error: " + refusal, true, nil
		}
		obj["pod"], obj["agent"], obj["run"] = targetPod.PodID, pod.agent, pod.run
		obj["operation"] = toolOperation(ctx, tc.ID)
		if !pod.legacy {
			obj["pod_alias"], obj["checkout"] = targetPod.Alias, checkout.Alias
		}
		args, err = json.Marshal(obj)
		if err != nil {
			return "", false, err
		}
	}
	text, failed, err = route.client.callTool(ctx, route.name, args)
	if err != nil {
		return "", false, err
	}
	if devPod {
		target := ""
		if !pod.legacy {
			target = fmt.Sprintf("%s/%s", obj["pod_alias"], obj["checkout"])
		}
		recordPublishResult(ctx, route.name, target, failed, text)
	}
	if failed {
		text = "Error: " + text
	} else if devPod && strings.HasSuffix(route.name, blockedTool) {
		reason, _ := obj["reason"].(string)
		if reason = strings.TrimSpace(reason); reason == "" {
			reason = noBlockedReason
		}
		pod.blocked, pod.reason = true, reason
	}
	return text, failed, nil
}

// closeAfter closes c and adds a failed Close to the error the caller returns.
func closeAfter(err error, c io.Closer) error {
	if closeErr := c.Close(); closeErr != nil {
		return errors.Join(err, closeErr)
	}
	return err
}
