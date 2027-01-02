// Package pipeline contains the Temporal workflow that executes configured
// workflow graphs and the helpers that services use to implement steps.
package pipeline

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// TaskQueue is the queue the orchestrator's own Temporal worker polls.
const TaskQueue = "orchestrator"

// WorkflowName is the registered Temporal workflow type.
const WorkflowName = "Pipeline"

// DefaultActivity is the activity type a step calls when none is configured.
const DefaultActivity = "Process"

// InputSource is the source of the item that refers to the run's input document.
const InputSource = "input"

// Services the orchestrator treats specially.
const (
	// AgentService is the task queue of the agent service; its steps name a pinned agent.
	AgentService = "agent"
	// GateService marks a step the orchestrator holds until a person records a decision.
	GateService = "gate"
	// RouteService marks a step that starts the workflow named in its input artifact.
	RouteService = "route"
	// InteractiveService marks a step the orchestrator holds while a person works with its
	// agents in a chat session, until a Completion names the session file that is its output.
	InteractiveService = "interactive"
	// FunctionService marks a step that runs a pinned Go WASI function on the function queue.
	FunctionService = "function"
)

// FileBinding resolves a JSON Pointer from a direct predecessor's output into a named guest file.
type FileBinding struct {
	Name    string `yaml:"name" json:"name"`
	From    string `yaml:"from" json:"from"`
	Pointer string `yaml:"pointer" json:"pointer"`
}

// DecisionSignal is the Temporal signal that delivers a Decision to a gate step.
const DecisionSignal = "decision"

// CompleteSignal is the Temporal signal that delivers a Completion to an interactive step.
const CompleteSignal = "complete"

// SessionFailureSignal ends an interactive step when a chat turn encountered a failure that
// the workflow contract says is terminal.
const SessionFailureSignal = "session-failure"

// SessionFailure is sent only for a terminal error of a chat turn belonging to an open
// interactive step.
type SessionFailure struct {
	Step  string `json:"step"`
	Type  string `json:"type"`
	Error string `json:"error"`
}

// PendingQuery is the Temporal query that returns the gate steps waiting for a decision and
// the interactive steps waiting for their session to be completed.
const PendingQuery = "pending"

// Step is one node of a configured workflow graph.
type Step struct {
	Pods       Aliases        `yaml:"pods,omitempty" json:"pods,omitzero"`
	MemberPods MemberBindings `yaml:"member_pods,omitempty" json:"member_pods,omitzero"`
	PodAlias   Selector       `yaml:"pod_alias,omitempty" json:"pod_alias,omitempty"`
	Checkout   Selector       `yaml:"checkout,omitempty" json:"checkout,omitempty"`
	Checkouts  CheckoutList   `yaml:"checkouts,omitempty" json:"checkouts,omitzero"`
	ID         string         `yaml:"id" json:"id"`
	Service    string         `yaml:"service" json:"service"`
	Activity   string         `yaml:"activity,omitempty" json:"activity,omitempty"`
	Agent      string         `yaml:"agent,omitempty" json:"agent,omitempty"`
	Agents     []string       `yaml:"agents,omitempty" json:"agents,omitempty"`
	Question   string         `yaml:"question,omitempty" json:"question,omitempty"`
	// Description overrides the referenced agent or workflow description on the canvas.
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	// Workflow names the workflow version a workflow step runs as a child run, such as build@v2.
	Workflow string `yaml:"workflow,omitempty" json:"workflow,omitempty"`
	// Workflows, Channels, Human, EntryChannel, and MaxTurns configure a team step; Agent is its
	// lead agent and Agents are its other agent members. Workflows names pinned versions, such as docs@v1.
	Workflows    []string      `yaml:"workflows,omitempty" json:"workflows,omitempty"`
	Channels     []ChannelSpec `yaml:"channels,omitempty" json:"channels,omitempty"`
	EntryChannel string        `yaml:"entry_channel,omitempty" json:"entry_channel,omitempty"`
	// MemberPositions keeps where the editor shows the members of a team step, by member name:
	// x in percent of the panel width, y in pixels. It has no effect on a run.
	MemberPositions map[string]Point `yaml:"member_positions,omitempty" json:"member_positions,omitempty"`
	// OnReject names the target of a gate rejection or the direct agent dependency
	// that receives a command’s nonzero exit and runs again before the command.
	OnReject string `yaml:"on_reject,omitempty" json:"on_reject,omitempty"`
	// Repository, SourceBranch, SourceCommit, WorkBranch, Name, Protected, and Rules configure a
	// devpod step. The work branch may hold {trace_id}, the full trace ID. A name reuses the
	// live pod of the same repository and name. The agents cannot change the protected paths,
	// and a rule blocks a tool call with a message.
	Repository   string   `yaml:"repository,omitempty" json:"repository,omitempty"`
	SourceBranch string   `yaml:"source_branch,omitempty" json:"source_branch,omitempty"`
	SourceCommit string   `yaml:"source_commit,omitempty" json:"source_commit,omitempty"`
	WorkBranch   string   `yaml:"work_branch,omitempty" json:"work_branch,omitempty"`
	Name         string   `yaml:"name,omitempty" json:"name,omitempty"`
	Protected    []string `yaml:"protected,omitempty" json:"protected,omitempty"`
	Rules        []Rule   `yaml:"rules,omitempty" json:"rules,omitempty"`
	TimeoutMode  string   `yaml:"timeout_mode,omitempty" json:"timeout_mode,omitempty"`
	// Command, AllowFailure, and RunInput configure a command step: the command it runs in the
	// run's dev pod, whether an exit code other than 0 lets the run go on, and whether the
	// command receives the run input on its standard input.
	Command string `yaml:"command,omitempty" json:"command,omitempty"`
	// Function, Params, and Files configure a function step: a pinned Go WASI function
	// (such as reports/summarize@v2), an optional JSON parameter object, and named file bindings.
	Function  string         `yaml:"function,omitempty" json:"function,omitempty"`
	Params    map[string]any `yaml:"params,omitempty" json:"params,omitempty"`
	Files     []FileBinding  `yaml:"files,omitempty" json:"files,omitempty"`
	Timeout   string         `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Position  *Point         `yaml:"position,omitempty" json:"position,omitempty"`
	DependsOn []string       `yaml:"depends_on,omitempty" json:"depends_on,omitempty"`
	// Capacity, Size, and InputTimeout configure merge and batch steps: the waiting entries a
	// merge may hold, the items a batch collects, and the seconds either waits for input.
	TimeoutSeconds int   `yaml:"timeout_seconds,omitempty" json:"timeout_seconds,omitempty"`
	MaxTurns       int   `yaml:"max_turns,omitempty" json:"max_turns,omitempty"`
	MaxRejections  int   `yaml:"max_rejections,omitempty" json:"max_rejections,omitempty"`
	Capacity       int   `yaml:"capacity,omitempty" json:"capacity,omitempty"`
	Size           int   `yaml:"size,omitempty" json:"size,omitempty"`
	InputTimeout   int   `yaml:"input_timeout,omitempty" json:"input_timeout,omitempty"`
	MaxAttempts    int32 `yaml:"max_attempts,omitempty" json:"max_attempts,omitempty"`
	AllowFailure   bool  `yaml:"allow_failure,omitempty" json:"allow_failure,omitempty"`
	RunInput       bool  `yaml:"run_input,omitempty" json:"run_input,omitempty"`
	ReadOnly       bool  `yaml:"read_only,omitempty" json:"read_only,omitempty"`
	Human          bool  `yaml:"human,omitempty" json:"human,omitempty"`
	StopOnExit     bool  `yaml:"stop_on_exit,omitempty" json:"stop_on_exit,omitempty"`
}

// Point is a step's position in the graphical editor.
type Point struct {
	X float64 `yaml:"x" json:"x"`
	Y float64 `yaml:"y" json:"y"`
}

// Definition is one version of a named workflow graph. The orchestrator sets Version,
// Created, and CreatedBy when it stores the version. Its graph stays fixed; the version's
// descriptive text can be edited in place without creating a new version.
type Definition struct {
	Name        string `yaml:"name" json:"name"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	// Created is the RFC 3339 time the version was stored.
	Created   string `yaml:"created,omitempty" json:"created,omitempty"`
	CreatedBy string `yaml:"created_by,omitempty" json:"created_by,omitempty"`
	Steps     []Step `yaml:"steps" json:"steps"`
	// Groups are the labelled parts of the graph the editor draws a frame around, such
	// as "Input triage". They are optional and have no effect on a run.
	Groups  []Group `yaml:"groups,omitempty" json:"groups,omitempty"`
	Version int     `yaml:"version,omitempty" json:"version"`
}

// Group marks some nodes of a workflow as one labelled part of it. The editor draws a
// frame around those nodes with the label; a run ignores it.
type Group struct {
	Label string   `yaml:"label" json:"label"`
	Nodes []string `yaml:"nodes" json:"nodes"`
}

// Input starts a pipeline run. The definition is a snapshot so later
// configuration edits never affect a running workflow. Inputs is what the
// steps without dependencies receive: for a top-level run the item of the
// run input, with InputSource as its source. Prefix is the artifact prefix
// of this run's steps; it defaults to RunPrefix(TraceID).
type Input struct {
	Sources   []RecordedSource `json:"sources,omitempty"`
	Inherited []WorkspacePod   `json:"inherited,omitempty"`
	TaskRef   string           `json:"task_ref,omitempty"`

	TraceID string `json:"trace_id"`
	// ExecutionID and ParentExecutionID distinguish this Temporal execution from the
	// business run and its nested executions. Temporal fills ExecutionID for intake runs.
	ExecutionID       string `json:"execution_id,omitempty"`
	ParentExecutionID string `json:"parent_execution_id,omitempty"`
	Inputs            []Item `json:"inputs"`
	Prefix            string `json:"prefix,omitempty"`
	// Run changes whenever the step that started this run runs again after a rejection, so
	// the teams inside can tell that from a retry.
	Run string `json:"run,omitempty"`
	// DevPod is the dev pod of the run that started this one; every step of a nested run
	// works in it. It is nil for a top-level run, whose pod a devpod step creates.
	DevPod *DevPod `json:"dev_pod,omitempty"`
	// DevPodOverride overrides the workflow's devpod step repository, source branch, and/or
	// source commit for this run (for backtesting or re-running on another target).
	DevPodOverride *DevPodOverride `json:"dev_pod_override,omitempty"`
	// Intake is set only for automatically accepted factory events. Manual and legacy
	// inputs leave it nil and replay the original command path.
	Intake     *IntakeInput `json:"intake,omitempty"`
	Definition Definition   `json:"definition"`
	// Depth counts the workflow steps and team members above this run; a top-level run has 0.
	Depth int `json:"depth,omitempty"`
	// ResolveAgentSettings is set by new parent workflows for nested team workflows. An
	// absent field preserves histories recorded before skills were supported.
	Scoped               bool              `json:"scoped,omitempty"`
	ResolveAgentSettings bool              `json:"resolve_agent_settings,omitempty"`
	Limits               OperationalLimits `json:"limits,omitempty"`
}

// IntakeInput is the immutable trigger snapshot accepted by the orchestrator.
type IntakeInput struct {
	Metadata        json.RawMessage `json:"metadata"`
	BindingID       string          `json:"binding_id"`
	BindingRevision string          `json:"binding_revision"`
	EventID         string          `json:"event_id"`
	AcceptanceHash  string          `json:"acceptance_hash"`
	Event           json.RawMessage `json:"event"`
	Binding         json.RawMessage `json:"binding"`
}

// Result maps every step ID to the artifact it produced. Steps of a routed
// workflow appear as "<route step>/<step>". For a step after a merge or batch
// it holds the artifact of the newest pass. Final holds every item the single
// final step of the definition produced, in order. Blocked holds the reason when an
// agent ended its work with report_blocked, and BlockedStep the step it ran in; the
// steps after it did not run. Rounds counts the runs of every step that ran again
// after a rejection; the earlier runs are kept as <step>.round-<n>.
type Result struct {
	WorkspaceRef string            `json:"workspace_ref,omitempty"`
	TraceID      string            `json:"trace_id"`
	Artifacts    map[string]string `json:"artifacts"`
	Blocked      string            `json:"blocked,omitempty"`
	BlockedStep  string            `json:"blocked_step,omitempty"`
	Rounds       map[string]int    `json:"rounds,omitempty"`
	Final        []Item            `json:"final,omitempty"`
}

// StepRequest is the activity input every service receives. DevPod is the ID of the run's
// dev pod, empty when the step works without one.
type StepRequest struct {
	Pods        []WorkspacePod `json:"pods,omitempty"`
	ManifestRef string         `json:"manifest_ref,omitempty"`

	Skills                    map[string]string `json:"skills,omitempty"`
	TraceID                   string            `json:"trace_id"`
	ExecutionID               string            `json:"execution_id,omitempty"`
	ParentExecutionID         string            `json:"parent_execution_id,omitempty"`
	Workflow                  string            `json:"workflow"`
	StepID                    string            `json:"step_id"`
	Agent                     string            `json:"agent,omitempty"`
	Function                  string            `json:"function,omitempty"`
	Params                    map[string]any    `json:"params,omitempty"`
	Files                     []FileBinding     `json:"files,omitempty"`
	OutputArtifact            string            `json:"output_artifact"`
	DevPod                    string            `json:"dev_pod,omitempty"`
	ProducerTraceID           string            `json:"producer_trace_id,omitempty"`
	TargetTraceID             string            `json:"target_trace_id,omitempty"`
	TargetExecutionID         string            `json:"target_execution_id,omitempty"`
	MappingVersion            string            `json:"mapping_version,omitempty"`
	BindingRevision           string            `json:"binding_revision,omitempty"`
	Ping                      string            `json:"ping,omitempty"`
	ShutdownMarker            string            `json:"shutdown_marker,omitempty"`
	Inputs                    []Item            `json:"inputs"`
	TimeoutSeconds            int               `json:"timeout_seconds,omitempty"`
	SkillScriptTimeoutSeconds int               `json:"skill_script_timeout_seconds,omitempty"`
}

// StepResult is the activity output every service returns: the artifact the step wrote. The
// pipeline turns it into the step's item. Blocked holds the reason when the agent ended its
// work with report_blocked; the run then ends as blocked.
type StepResult struct {
	Artifact      string   `json:"artifact"`
	Blocked       string   `json:"blocked,omitempty"`
	WorkspaceRefs []string `json:"workspace_refs,omitempty"`
}

// items returns the result as a list: one item, or none when the step named no artifact.
func (r StepResult) items() []Item {
	if r.Artifact == "" {
		return nil
	}
	return []Item{{Artifact: r.Artifact}}
}

// Decision is what a person sends to a waiting gate step.
type Decision struct {
	Step      string `json:"step"`
	Decision  string `json:"decision"`
	Comment   string `json:"comment,omitempty"`
	DecidedBy string `json:"decided_by"`
}

// Decision values.
const (
	Approved = "approved"
	Rejected = "rejected"
	Failed   = "failed"
)

// PendingGate describes a gate step that waits for a decision.
type PendingGate struct {
	Step     string `json:"step"`
	Question string `json:"question,omitempty"`
	Artifact string `json:"artifact"`
	// OnReject is the step a rejection goes back to, empty for a plain gate.
	OnReject string `json:"on_reject"`
	// Publish is set for a decision about a publish request of a dev pod instead of a gate
	// step: Step is then "<step>.publish-<n>", and a rejection does not end the run.
	Publish *PublishInfo `json:"publish,omitempty"`
	Inputs  []Item       `json:"inputs"`
	// Round is 1 for the first review and grows with every rejection sent back.
	Round int `json:"round"`
	// Pass is the pass of a gate that runs after a merge or batch.
	Pass int `json:"pass,omitempty"`
	// MaxRejections is the number of rejections a gate with on_reject sends back.
	MaxRejections int `json:"max_rejections,omitempty"`
}

// PendingSession describes an interactive step whose chat session waits to be completed.
// Agents lists the main agent first, then the step's other agents. Session is the blob
// prefix of the session's files and chats.
type PendingSession struct {
	Pods        []WorkspacePod `json:"pods,omitempty"`
	ManifestRef string         `json:"manifest_ref,omitempty"`
	ExecutionID string         `json:"execution_id,omitempty"`

	Step     string   `json:"step"`
	Agent    string   `json:"agent"`
	Agents   []string `json:"agents"`
	Artifact string   `json:"artifact"`
	Session  string   `json:"session"`
	// DevPod is the ID of the run's dev pod, left out when the session works without one.
	DevPod string            `json:"dev_pod,omitempty"`
	Skills map[string]string `json:"skills,omitempty"`
	// AgentSettings maps every selectable pinned agent to the skills and timeout sent with
	// that agent's chat requests.
	AgentSettings map[string]AgentExecutionSettings `json:"agent_settings,omitempty"`
	Inputs        []Item                            `json:"inputs"`
	// Pass is the pass of a session that runs after a merge or batch.
	Pass                      int `json:"pass,omitempty"`
	TimeoutSeconds            int `json:"timeout_seconds,omitempty"`
	SkillScriptTimeoutSeconds int `json:"skill_script_timeout_seconds,omitempty"`
}

// RoundsQuery is the Temporal query that returns how often every step that ran again after
// a rejection has run.
const RoundsQuery = "rounds"

// Completion is what a person sends to a waiting interactive step: the session file that
// becomes the step's output.
type Completion struct {
	Step        string `json:"step"`
	File        string `json:"file"`
	CompletedBy string `json:"completed_by"`
}

// SessionFilePattern matches the name of a file in a session's files folder.
var SessionFilePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}\.(md|txt|json)$`)

// PendingState answers PendingQuery.
type PendingState struct {
	TraceID  string           `json:"trace_id"`
	Workflow string           `json:"workflow"`
	Gates    []PendingGate    `json:"gates"`
	Sessions []PendingSession `json:"sessions"`
	Teams    []PendingTeam    `json:"teams"`
}

// RunPrefix is the artifact prefix of a top-level run.
func RunPrefix(traceID string) string {
	return "runs/" + traceID
}

// ArtifactID names the blob for a step output under a run prefix, or the
// run input when step is InputSource.
func ArtifactID(prefix, step string) string {
	return prefix + "/" + step
}

// SessionPath names the blob prefix of an interactive step's session: "user-sessions/", the
// run prefix without its leading "runs/", and the step ID.
func SessionPath(prefix, step string) string {
	return "user-sessions/" + strings.TrimPrefix(prefix, "runs/") + "/" + step
}

// SessionAgents returns the agents of an interactive step: the main agent first, then the
// others, without duplicates.
func (s *Step) SessionAgents() []string {
	agents := []string{s.Agent}
	for _, a := range s.Agents {
		known := false
		for _, have := range agents {
			known = known || have == a
		}
		if !known {
			agents = append(agents, a)
		}
	}
	return agents
}

// StartToCloseWithLimits returns the step's configured activity timeout. Agent steps use
// timeout_seconds from their agent definition; command steps use the immutable operational
// snapshot carried by the workflow when they set no timeout.
func (s *Step) StartToCloseWithLimits(limits *OperationalLimits) (time.Duration, error) {
	if s.Timeout == "" {
		if s.Service == AgentService {
			return 0, nil
		}
		if s.Service == CommandService {
			return limits.DefaultCommandTimeout, nil
		}
		return limits.DefaultStepTimeout, nil
	}
	d, err := time.ParseDuration(s.Timeout)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("step %q: timeout must be a positive duration such as 30s or 10m", s.ID)
	}
	return d, nil
}

// Pipeline runs every step once all of its dependencies have finished,
// handing each step the items of its dependencies' outputs. Gate
// steps wait for a Decision signal, interactive steps wait for a Completion
// signal, and route steps start the workflow named in their input artifact as
// a child workflow. Merge and batch steps collect the results of their sources
// and forward them as one message; the steps after them run once per message.
// A top-level run records how it ended in its metadata.
func Pipeline(ctx workflow.Context, in *Input) (Result, error) {
	limits, err := operationalLimitsForWorkflow(&in.Limits)
	if err != nil {
		return Result{}, temporal.NewNonRetryableApplicationError(err.Error(), "InvalidOperationalLimits", nil)
	}
	version := workflow.GetVersion(ctx, "factory-measurements-v1", workflow.DefaultVersion, 1)
	if version == 1 {
		info := workflow.GetInfo(ctx)
		in.ExecutionID = info.WorkflowExecution.RunID
		if info.ParentWorkflowExecution != nil {
			in.ParentExecutionID = info.ParentWorkflowExecution.RunID
		}
	}
	if workflow.GetVersion(ctx, "factory-lifecycle-open-v1", workflow.DefaultVersion, 1) == 1 {
		info := workflow.GetInfo(ctx)
		prefix := in.Prefix
		if prefix == "" {
			prefix = RunPrefix(in.TraceID)
		}
		lifecycleCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{TaskQueue: TaskQueue, StartToCloseTimeout: limits.ActivityTimeout, RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 0}})
		if openErr := workflow.ExecuteActivity(lifecycleCtx, RecordExecutionOpenActivity, ExecutionOpenRecord{WorkflowID: info.WorkflowExecution.ID, ExecutionID: info.WorkflowExecution.RunID, TraceID: in.TraceID, Workflow: in.Definition.Name, WorkflowVersion: DefinitionVersion(&in.Definition), ArtifactPrefix: prefix, ParentExecutionID: in.ParentExecutionID, AcceptedAt: info.WorkflowStartTime}).Get(lifecycleCtx, nil); openErr != nil {
			return Result{}, openErr
		}
	}
	in.ResolveAgentSettings = workflow.GetVersion(ctx, "factory-skills-v1", workflow.DefaultVersion, 1) == 1
	if version == 1 && in.Intake != nil && in.Depth == 0 {
		var initialized InitializeIntakeResult
		activityCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			TaskQueue: TaskQueue, StartToCloseTimeout: limits.ActivityTimeout,
			RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 0},
		})
		if initErr := workflow.ExecuteActivity(activityCtx, InitializeIntakeActivity, InitializeIntakeRequest{
			TraceID: in.TraceID, ExecutionID: in.ExecutionID, Prefix: in.Prefix, Definition: in.Definition, Intake: *in.Intake,
		}).Get(activityCtx, &initialized); initErr != nil {
			return Result{}, initErr
		}
		if !initialized.Proceed {
			return Result{TraceID: in.TraceID, Artifacts: map[string]string{}}, nil
		}
	}
	held := map[string]*DevPod{}
	if workflow.GetVersion(ctx, "factory-workspaces-v1", workflow.DefaultVersion, 1) == 1 {
		in.Scoped = in.Scoped || len(in.Sources) > 0 || UsesWorkspaces(&in.Definition)
	}
	if in.TaskRef == "" && len(in.Inputs) > 0 {
		in.TaskRef = in.Inputs[0].Artifact
	}
	res, err := runPipeline(ctx, in, &limits, held)
	for i := range in.Definition.Steps {
		s := &in.Definition.Steps[i]
		if pod := held[s.ID]; pod != nil {
			var cleanup error
			if s.StopOnExit && !pod.Reused {
				cleanup = stopPod(ctx, in, &limits, pod)
			} else {
				cleanup = releasePod(ctx, in, &limits, pod)
			}
			if cleanup != nil {
				err = errors.Join(err, fmt.Errorf("cleanup pod %q: %w", s.ID, cleanup))
			}
		}
	}
	if in.Depth == 0 {
		finishRun(ctx, in, &limits, &res, err)
	}
	return res, err
}

func stopPod(ctx workflow.Context, in *Input, limits *OperationalLimits, pod *DevPod) error {
	dctx, cancel := workflow.NewDisconnectedContext(ctx)
	defer cancel()
	dctx = workflow.WithActivityOptions(dctx, workflow.ActivityOptions{
		TaskQueue:           TaskQueue,
		StartToCloseTimeout: limits.ActivityTimeout,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: limits.ActivityMaxAttempts},
	})
	stop := StopDevPodRequest{TraceID: in.TraceID, Pod: pod.ID, ResourceKey: pod.ResourceKey}
	return workflow.ExecuteActivity(dctx, StopDevPodActivity, stop).Get(dctx, nil)
}

// releasePod tells the connector service that the run which created the dev pod is over. It
// uses a disconnected context, so it also runs when the run failed or was cancelled.
func releasePod(ctx workflow.Context, in *Input, limits *OperationalLimits, pod *DevPod) error {
	dctx, cancel := workflow.NewDisconnectedContext(ctx)
	defer cancel()
	dctx = workflow.WithActivityOptions(dctx, workflow.ActivityOptions{
		TaskQueue:           TaskQueue,
		StartToCloseTimeout: limits.ActivityTimeout,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: limits.ActivityMaxAttempts},
	})
	release := ReleaseDevPodRequest{Pod: pod.ID, Run: in.TraceID, ResourceKey: pod.ResourceKey}
	return workflow.ExecuteActivity(dctx, ReleaseDevPodActivity, release).Get(dctx, nil)
}

// finishRun records the end of a top-level run in its metadata. It uses a disconnected
// context, so it also runs when the run was cancelled. A failure to record does not change
// the result of the run.
func finishRun(ctx workflow.Context, in *Input, limits *OperationalLimits, res *Result, runErr error) {
	prefix := in.Prefix
	if prefix == "" {
		prefix = RunPrefix(in.TraceID)
	}
	req := FinishRunRequest{TraceID: in.TraceID, Workspaces: res.WorkspaceRef, Metadata: ArtifactID(prefix, MetadataFile), Status: RunCompleted}
	if runErr != nil {
		req.Status, req.Error = RunFailed, runErr.Error()
		if temporal.IsCanceledError(runErr) || ctx.Err() != nil {
			req.Status = RunCancelled
		} else {
			req.FailedStep, req.FailedAgent, req.FailedTeamMember = failureDetails(&in.Definition, req.Error)
		}
	} else if res.Blocked != "" {
		// An agent ended its work with report_blocked: the run is blocked, not failed.
		req.Status, req.Error = RunBlocked, res.Blocked
	}
	dctx, cancel := workflow.NewDisconnectedContext(ctx)
	defer cancel()
	dctx = workflow.WithActivityOptions(dctx, workflow.ActivityOptions{
		TaskQueue:           TaskQueue,
		StartToCloseTimeout: limits.ActivityTimeout,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: limits.ActivityMaxAttempts},
	})
	if err := workflow.ExecuteActivity(dctx, FinishRunActivity, req).Get(dctx, nil); err != nil {
		workflow.GetLogger(ctx).Warn("recording the end of the run failed", "trace_id", in.TraceID, "error", err)
	}
}

var (
	failedStepPattern       = regexp.MustCompile(`step "([^"]+)"`)
	failedTeamMemberPattern = regexp.MustCompile(`turn of team member "([^"]+)" failed`)
)

// failureDetails preserves the execution location separately from Temporal's error chain.
// Existing error text remains unchanged for old clients and historical runs. The first step
// wrapper is the node owned by this workflow; deeper and repeated Temporal wrappers remain in
// Error for the UI's historical nested-path rendering.
func failureDetails(def *Definition, failure string) (stepPath, agent, member string) {
	if match := failedStepPattern.FindStringSubmatch(failure); len(match) == 2 {
		stepPath = match[1]
	}
	if match := failedTeamMemberPattern.FindStringSubmatch(failure); len(match) == 2 {
		member = match[1]
	}
	if def == nil || stepPath == "" {
		return stepPath, "", member
	}
	rootStep := strings.Split(stepPath, "/")[0]
	for i := range def.Steps {
		step := &def.Steps[i]
		if step.ID != rootStep {
			continue
		}
		switch step.Service {
		case AgentService, InteractiveService:
			agent = step.Agent
		case TeamService:
			for _, teamMember := range step.TeamMembers() {
				if teamMember.Name == member && teamMember.Kind == AgentMember {
					agent = teamMember.Ref
					break
				}
			}
		}
		break
	}
	return stepPath, agent, member
}

// runPipeline executes the steps of the definition. It sets held to the dev pod a devpod
// step of this run created, which the caller releases when the run ends.
func runPipeline(ctx workflow.Context, in *Input, limits *OperationalLimits, held map[string]*DevPod) (Result, error) {
	if err := validate(&in.Definition, limits, in.Inherited); err != nil {
		return Result{}, temporal.NewNonRetryableApplicationError(err.Error(), "InvalidDefinition", nil)
	}
	if in.Depth > limits.MaxDepth {
		return Result{}, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("workflow %q is nested deeper than %d levels", in.Definition.Name, limits.MaxDepth), "NestingTooDeep", nil,
		)
	}
	if in.Prefix == "" {
		in.Prefix = RunPrefix(in.TraceID)
	}
	ctx, cancel := workflow.WithCancel(ctx)
	defer cancel()
	res := Result{TraceID: in.TraceID, Artifacts: map[string]string{}}
	// outputs holds the items of every step that has finished its current run.
	outputs := map[string][]Item{}
	// final is the single final step of the definition; its items are the output of a nested run.
	final := ""
	if last := FinalSteps(&in.Definition); len(last) == 1 {
		final = last[0]
	}
	// nodes are the merge and batch steps. A step after one of them runs once per message the
	// node forwards: passes counts those runs, and inPass tells a run of the current pass
	// from the first run of a new one.
	nodes := newNodes(&in.Definition, limits)
	passStep := map[string]bool{}
	for _, n := range nodes {
		for _, id := range n.segment {
			passStep[id] = true
		}
	}
	passes := map[string]int{}
	inPass := map[string]bool{}
	started := map[string]bool{}
	gates := map[string]PendingGate{}
	sessions := map[string]PendingSession{}
	completing := map[string]bool{}
	teams := map[string]PendingTeam{}
	// rounds counts the rejections each gate or command has sent back; rejections holds the
	// rejection a team step receives when it runs again.
	rounds := map[string]int{}
	rejections := map[string]*TeamRejection{}
	// gen counts how often a step was reset by a rejection that went back to a team it depends
	// on. A step in flight at that time ends with a result of an old generation, which is
	// dropped, and the step then runs again. cancels stops the child workflows in flight.
	gen := map[string]int{}
	cancels := map[string]workflow.CancelFunc{}
	forceCancels := map[string]workflow.CancelFunc{}
	coopStopped := map[string]bool{}
	persistentWake := map[string]workflow.Channel{}
	teamWorkflowIDs := map[string]string{}
	childWorkflowIDs := map[string]string{}
	// kept counts how often a step's results were kept as <step>.round-<n> before it ran
	// again; extra holds the items a rejection adds to the inputs of the step it goes back
	// to; holds keeps a step from running again while its earlier results are being kept.
	kept := map[string]int{}
	extra := map[string][]Item{}
	holds := map[string]int{}
	// publishNext continues a step after a person decided one of its publish requests.
	publishNext := map[string]func(){}
	type receipt struct{ alias, artifact string }
	receipts := map[string][]receipt{}
	bindings, bindErr := workspaceBindings(&in.Definition, in.Inherited, nil)
	if bindErr != nil {
		return res, bindErr
	}
	children := map[string][]string{}
	readyPods := map[string]*DevPod{}
	for _, p := range in.Inherited {
		readyPods[p.Alias] = &DevPod{ID: p.PodID, Alias: p.Alias, Checkouts: p.Checkouts, ReadOnly: p.Access == readAccess}
	}
	kinds := map[string]string{}
	sessionSteps := map[string]*Step{}
	var owned Aliases
	for i := range in.Definition.Steps {
		s := &in.Definition.Steps[i]
		kinds[s.ID] = s.Service
		sessionSteps[s.ID] = s
		if s.Service == DevPodService {
			owned = append(owned, s.ID)
		}
	}
	podsFor := func(ids Aliases) []WorkspacePod {
		out := make([]WorkspacePod, 0, len(ids))
		for _, id := range ids {
			if p := readyPods[id]; p != nil {
				out = append(out, p.workspace())
			}
		}
		return out
	}
	podOf := func(id string) *DevPod {
		if in.Scoped {
			return nil
		}
		if len(bindings[id]) == 1 {
			return readyPods[bindings[id][0]]
		}
		return in.DevPod
	}
	podID := func(id string) string {
		if len(bindings[id]) == 1 {
			return readyPods[bindings[id][0]].ID
		}
		if p := podOf(id); p != nil {
			return p.ID
		}
		return ""
	}
	selector := workflow.NewSelector(ctx)
	var failure error
	pending := 0
	logger := workflow.GetLogger(ctx)

	// nameOf is the name under which the current run of a step stores its artifacts.
	nameOf := func(id string) string {
		if passStep[id] {
			return PassName(id, passes[id])
		}
		return id
	}
	// finish records the items a step produced and hands them to the merge and batch steps
	// that depend on it.
	finish := func(id string, items []Item) {
		outputs[id] = items
		if id == final {
			res.Final = append(res.Final, items...)
		}
		for _, n := range nodes {
			if !contains(n.step.DependsOn, id) {
				continue
			}
			if err := n.add(id, items, workflow.Now(ctx)); err != nil && failure == nil {
				failure = err
			}
		}
	}
	// deliver records the artifacts a step wrote as its output. The step is the source of its
	// items. Their round is the pass of a step after a merge or batch; otherwise it is the
	// round the step reported, or 1.
	deliver := func(id string, produced []Item) {
		if len(produced) == 0 {
			if failure == nil {
				failure = fmt.Errorf("step %q returned no output", id)
			}
			return
		}
		// The result names a step by its ID; for a step with passes it holds the newest pass.
		items := make([]Item, 0, len(produced))
		for i, item := range produced {
			key := id
			if i > 0 {
				key = fmt.Sprintf("%s.%d", id, i+1)
			}
			res.Artifacts[key] = item.Artifact
			round := max(item.Round, 1)
			if passStep[id] {
				round = passes[id]
			} else if kept[id] > 0 {
				// A step that ran again after a rejection delivers the round of that run.
				round = kept[id] + 1
			}
			items = append(items, Item{Source: id, Artifact: item.Artifact, Round: round})
		}
		finish(id, items)
	}
	// busy reports whether a step of the list is running or waits for a person.
	busy := func(steps []string) bool {
		for _, id := range steps {
			if _, finished := outputs[id]; started[id] && !finished {
				return true
			}
		}
		return false
	}

	if err := workflow.SetQueryHandler(ctx, NodesQuery, func() (map[string]any, error) {
		states := map[string]any{}
		for _, n := range nodes {
			states[n.step.ID] = n.state()
		}
		return states, nil
	}); err != nil {
		return res, err
	}
	if err := workflow.SetQueryHandler(ctx, PendingQuery, func() (PendingState, error) {
		state := PendingState{TraceID: in.TraceID, Workflow: in.Definition.Name, Gates: []PendingGate{}, Sessions: []PendingSession{}, Teams: []PendingTeam{}}
		for _, g := range gates {
			state.Gates = append(state.Gates, g)
		}
		sort.Slice(state.Gates, func(i, j int) bool { return state.Gates[i].Step < state.Gates[j].Step })
		for step := range sessions {
			state.Sessions = append(state.Sessions, sessions[step])
		}
		sort.Slice(state.Sessions, func(i, j int) bool { return state.Sessions[i].Step < state.Sessions[j].Step })
		for _, team := range teams {
			state.Teams = append(state.Teams, team)
		}
		sort.Slice(state.Teams, func(i, j int) bool { return state.Teams[i].Step < state.Teams[j].Step })
		return state, nil
	}); err != nil {
		return res, err
	}

	if err := workflow.SetQueryHandler(ctx, RoundsQuery, func() (map[string]int, error) {
		return roundsOf(kept), nil
	}); err != nil {
		return res, err
	}

	ownCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		TaskQueue:           TaskQueue,
		StartToCloseTimeout: limits.ActivityTimeout,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: limits.ActivityMaxAttempts},
	})
	loadAgentSettings := func(ref string) (AgentExecutionSettings, error) {
		if !in.ResolveAgentSettings || ref == "" {
			return AgentExecutionSettings{}, nil
		}
		var settings AgentExecutionSettings
		err := workflow.ExecuteActivity(ownCtx, ResolveAgentSettingsActivity, ResolveAgentSettingsRequest{Agent: ref}).Get(ctx, &settings)
		return settings, err
	}

	// ask opens a decision for a person about the first of the publish requests an agent of
	// the step made in the dev pod, and delivers the step's output once all are decided. A
	// rejected request is not published; the run goes on either way.
	var ask func(s *Step, g int, p *DevPod, produced []Item, requests []PublishRequest)
	ask = func(s *Step, g int, p *DevPod, produced []Item, requests []PublishRequest) {
		if len(requests) == 0 {
			deliver(s.ID, produced)
			return
		}
		r := requests[0]
		key := fmt.Sprintf("%s.publish-%d", s.ID, r.N)
		artifact := ArtifactID(in.Prefix, fmt.Sprintf("%s.publish-%d", nameOf(s.ID), r.N))
		if r.Target != nil {
			p = r.Target
			digest := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%d/%s/%s/%d/%s/%s/%s/%s", in.TraceID, in.ExecutionID, nameOf(s.ID), g, p.Alias, r.Checkout, r.N, r.Kind, r.Revision, r.Repository, r.WorkBranch)))
			key = fmt.Sprintf("%s.publish-%x", s.ID, digest[:16])
			artifact = ArtifactID(in.Prefix, key)
		}
		shown := make([]Item, 0, len(produced))
		for _, item := range produced {
			shown = append(shown, Item{Source: s.ID, Artifact: item.Artifact, Round: max(item.Round, kept[s.ID]+1)})
		}
		pending++
		gates[key] = PendingGate{
			Step: key, Question: PublishQuestion(&r, p), Inputs: shown, Round: 1, Pass: passes[s.ID],
			Artifact: artifact,
			Publish: &PublishInfo{
				Step: s.ID, Pod: p.ID, PodAlias: p.Alias, Revision: r.Revision, Checkout: r.Checkout, N: r.N, Kind: r.Kind, Title: r.Title, Body: r.Body,
				Repository: p.Repository, Branch: p.WorkBranch,
			},
		}
		publishNext[key] = func() { ask(s, g, p, produced, requests[1:]) }
	}
	// complete ends a run of a step with what it produced. A blocked step ends the run. A
	// step whose agents worked in a dev pod first has its publish requests decided.
	blocked := false
	complete := func(s *Step, g int, reason string, produced []Item) {
		if reason != "" {
			for _, item := range produced {
				res.Artifacts[s.ID] = item.Artifact
			}
			if !blocked {
				blocked, res.Blocked, res.BlockedStep = true, reason, s.ID
			}
			return
		}
		p := podOf(s.ID)
		if (p == nil && len(bindings[s.ID]) == 0) || (s.Service != AgentService && s.Service != TeamService && s.Service != InteractiveService) {
			deliver(s.ID, produced)
			return
		}
		pending++
		request := PublishRequestsRequest{Run: in.TraceID}
		if in.Scoped {
			request.Pods = podsFor(bindings[s.ID])
		} else {
			request.Pod = p.ID
		}
		selector.AddFuture(workflow.ExecuteActivity(ownCtx, PublishRequestsActivity, request), func(f workflow.Future) {
			pending--
			if gen[s.ID] != g {
				started[s.ID] = false
				return
			}
			var requests []PublishRequest
			if err := f.Get(ctx, &requests); err != nil {
				if failure == nil {
					failure = fmt.Errorf("step %q failed: %w", s.ID, err)
				}
				return
			}
			ask(s, g, p, produced, requests)
		})
	}

	// A cancelled run ends even while it only waits for a person.
	selector.AddReceive(ctx.Done(), func(c workflow.ReceiveChannel, _ bool) {
		c.Receive(ctx, nil)
		if failure == nil {
			failure = ctx.Err()
		}
	})

	shutdowns := workflow.GetSignalChannel(ctx, ShutdownSignal)
	selector.AddReceive(shutdowns, func(c workflow.ReceiveChannel, _ bool) {
		var sd ShutdownRequest
		c.Receive(ctx, &sd)
		mode := sd.Mode
		if mode == "" {
			mode = ShutdownCooperative
		}
		logger.Info("shutdown signal received", "step", sd.Step, "mode", mode, "requested_by", sd.RequestedBy)
		if mode == ShutdownForced {
			if sd.Step != "" {
				coopStopped[sd.Step] = true
				if w := persistentWake[sd.Step]; w != nil {
					w.SendAsync(struct{}{})
				}
				if cancelFn := forceCancels[sd.Step]; cancelFn != nil {
					cancelFn()
				}
				if cancelFn := cancels[sd.Step]; cancelFn != nil {
					cancelFn()
				}
				if _, waiting := gates[sd.Step]; waiting {
					delete(gates, sd.Step)
					pending--
					if failure == nil {
						failure = workflow.ErrCanceled
					}
				}
				if _, waiting := sessions[sd.Step]; waiting {
					delete(sessions, sd.Step)
					pending--
					if failure == nil {
						failure = workflow.ErrCanceled
					}
				}
				return
			}
			for id, on := range started {
				if on {
					coopStopped[id] = true
				}
			}
			for _, w := range persistentWake {
				if w != nil {
					w.SendAsync(struct{}{})
				}
			}
			cancel()
			if failure == nil {
				failure = workflow.ErrCanceled
			}
			return
		}
		forwardShutdown := func(wfID string, signalChild ShutdownRequest) {
			workflow.Go(ctx, func(ctx workflow.Context) {
				if err := workflow.SignalExternalWorkflow(ctx, wfID, "", ShutdownSignal, signalChild).Get(ctx, nil); err != nil {
					logger.Warn("forwarding shutdown signal failed", "workflow_id", wfID, "error", err)
				}
			})
		}
		if sd.Step != "" {
			coopStopped[sd.Step] = true
			if w := persistentWake[sd.Step]; w != nil {
				w.SendAsync(struct{}{})
			}
			if wfID := teamWorkflowIDs[sd.Step]; wfID != "" {
				forwardShutdown(wfID, sd)
			}
			if wfID := childWorkflowIDs[sd.Step]; wfID != "" {
				forwardShutdown(wfID, ShutdownRequest{Mode: mode, RequestedBy: sd.RequestedBy, Reason: sd.Reason})
			}
			return
		}
		for id, on := range started {
			if on {
				coopStopped[id] = true
			}
		}
		for _, w := range persistentWake {
			if w != nil {
				w.SendAsync(struct{}{})
			}
		}
		for _, wfID := range teamWorkflowIDs {
			forwardShutdown(wfID, sd)
		}
		for _, wfID := range childWorkflowIDs {
			forwardShutdown(wfID, sd)
		}
	})

	rejectionLimit := func(s *Step) int {
		if s.MaxRejections != 0 {
			return s.MaxRejections
		}
		return limits.MaxRejections
	}
	rerun := func(again []string, target string, feedback Item, reviewed []Item) {
		// What a finished step stored is kept as <step>.round-<n> before it runs
		// again. A team keeps its own history in its channels and files.
		var keep []KeptStep
		moved := map[string]KeptStep{}
		for _, id := range again {
			items, finished := outputs[id]
			// A failed command stored evidence but delivered nothing downstream.
			if id == feedback.Source && kinds[id] == CommandService {
				items, finished = []Item{{Artifact: feedback.Artifact}}, true
				feedback.Round = kept[id] + 1
				feedback.Artifact = fmt.Sprintf("%s.round-%d", feedback.Artifact, feedback.Round)
			}
			if !finished || kinds[id] == TeamService {
				continue
			}
			step := KeptStep{Base: ArtifactID(in.Prefix, nameOf(id)), Round: kept[id] + 1}
			for _, item := range items {
				step.Keep = append(step.Keep, item.Artifact)
			}
			keep = append(keep, step)
			moved[id] = step
		}
		for _, id := range again {
			delete(extra, id)
		}
		if kinds[target] != TeamService {
			// The target's next run receives, after its normal inputs: the rejection,
			// its own previous output and any documents reviewed at a gate.
			items := []Item{feedback}
			if step, ok := moved[target]; ok {
				for _, item := range outputs[target] {
					if id, ok := roundID(item.Artifact, step.Base, step.Round); ok {
						items = append(items, Item{Source: target, Artifact: id, Round: step.Round, Kind: KindPrevious})
					}
				}
			}
			for _, item := range reviewed {
				if item.Source == target {
					continue
				}
				artifact := item.Artifact
				if step, ok := moved[item.Source]; ok {
					if id, ok := roundID(artifact, step.Base, step.Round); ok {
						artifact = id
					}
				}
				items = append(items, Item{Source: item.Source, Artifact: artifact, Round: feedback.Round, Kind: KindReviewed})
			}
			extra[target] = items
		}
		for id := range moved {
			kept[id]++
		}
		if len(keep) > 0 {
			for _, id := range again {
				holds[id]++
			}
			pending++
			request := KeepRoundsRequest{TraceID: in.TraceID, Steps: keep}
			selector.AddFuture(workflow.ExecuteActivity(ownCtx, KeepRoundsActivity, request), func(f workflow.Future) {
				pending--
				for _, id := range again {
					holds[id]--
				}
				if err := f.Get(ctx, nil); err != nil && failure == nil {
					failure = fmt.Errorf("keeping the results of round %d failed: %w", feedback.Round, err)
				}
			})
		}
		for _, id := range again {
			gen[id]++
			for key, open := range gates {
				if open.Publish != nil && open.Publish.Step == id {
					delete(gates, key)
					delete(publishNext, key)
					pending--
					started[id] = false
				}
			}
			if _, waiting := gates[id]; waiting {
				delete(gates, id)
				pending--
				started[id] = false
			}
			if _, open := sessions[id]; open && !completing[id] {
				delete(sessions, id)
				pending--
				started[id] = false
			}
			if cancelStep := cancels[id]; cancelStep != nil {
				cancelStep()
			}
			for key := range res.Artifacts {
				if key == id || strings.HasPrefix(key, id+"/") || strings.HasPrefix(key, id+".") {
					delete(res.Artifacts, key)
				}
			}
			if items, finished := outputs[id]; finished {
				if id == final {
					res.Final = res.Final[:len(res.Final)-len(items)]
				}
				delete(outputs, id)
				started[id] = false
			}
		}
		started[feedback.Source] = false
	}

	decisions := workflow.GetSignalChannel(ctx, DecisionSignal)
	selector.AddReceive(decisions, func(c workflow.ReceiveChannel, _ bool) {
		var d Decision
		c.Receive(ctx, &d)
		gate, ok := gates[d.Step]
		if !ok || (d.Decision != Approved && d.Decision != Rejected && d.Decision != Failed) || d.DecidedBy == "" {
			logger.Warn("ignoring decision without a waiting gate", "step", d.Step, "decision", d.Decision)
			return
		}
		if gate.Publish != nil && d.Decision == Failed {
			logger.Warn("ignoring fail decision on a publish request", "step", d.Step)
			return
		}
		if gate.OnReject != "" && d.Decision == Rejected && strings.TrimSpace(d.Comment) == "" {
			logger.Warn("ignoring rejection without a reason on a gate with on_reject", "step", d.Step)
			return
		}
		delete(gates, d.Step)
		record := DecisionRecord{
			TraceID: in.TraceID, Workflow: in.Definition.Name, Step: gate.Step, Question: gate.Question,
			Inputs: gate.Inputs, Decision: d.Decision, Comment: d.Comment, DecidedBy: d.DecidedBy, Artifact: gate.Artifact,
		}
		// A decision about a publish request is stored and sent to the connector service; the
		// step that asked then goes on with its next request or delivers its output.
		if gate.Publish != nil {
			next := publishNext[d.Step]
			delete(publishNext, d.Step)
			record.Publish = gate.Publish
			if gate.Publish.PodAlias != "" {
				record.DecidedAt = workflow.Now(ctx).UTC()
			}
			owner := gate.Publish.Step
			g := gen[owner]
			selector.AddFuture(workflow.ExecuteActivity(ownCtx, DecidePublishActivity, record), func(f workflow.Future) {
				pending--
				if gen[owner] != g {
					started[owner] = false
					return
				}
				var out StepResult
				if err := f.Get(ctx, &out); err != nil {
					if failure == nil {
						failure = fmt.Errorf("step %q failed: %w", owner, err)
					}
					return
				}
				res.Artifacts[d.Step] = out.Artifact
				if gate.Publish.PodAlias != "" {
					receipts[owner] = append(receipts[owner], receipt{gate.Publish.PodAlias, out.Artifact + ".receipt"})
				}
				next()
			})
			return
		}
		// A gate with on_reject sends a rejection back to its target and reopens; the record of
		// that round is kept beside the gate's artifact as <artifact>.<round>.
		sendBack := gate.OnReject != "" && d.Decision == Rejected && gate.Round <= gate.MaxRejections
		if gate.OnReject != "" {
			record.OnReject, record.Round = gate.OnReject, gate.Round
		}
		if sendBack {
			record.Artifact = fmt.Sprintf("%s.%d", gate.Artifact, gate.Round)
		}
		g := gen[gate.Step]
		selector.AddFuture(workflow.ExecuteActivity(ownCtx, RecordDecisionActivity, record), func(f workflow.Future) {
			pending--
			if gen[gate.Step] != g {
				started[gate.Step] = false
				return
			}
			var out StepResult
			if err := f.Get(ctx, &out); err != nil {
				if failure == nil {
					failure = fmt.Errorf("step %q failed: %w", gate.Step, err)
				}
				return
			}
			if d.Decision == Failed {
				if failure == nil {
					if strings.TrimSpace(d.Comment) != "" {
						failure = fmt.Errorf("step %q failed by %s: %s", gate.Step, d.DecidedBy, d.Comment)
					} else {
						failure = fmt.Errorf("step %q failed by %s", gate.Step, d.DecidedBy)
					}
				}
				return
			}
			if d.Decision == Rejected {
				if sendBack {
					rounds[gate.Step] = gate.Round
					target := gate.OnReject
					rejection := &TeamRejection{Gate: gate.Step, Round: gate.Round, DecidedBy: d.DecidedBy, Reason: d.Comment}
					// A team receives the rejection as a message, and every step after it runs
					// again. Any other target receives it as input, and only the steps between
					// it and the gate run again.
					var again []string
					if kinds[target] == TeamService {
						after := dependents(&in.Definition, target)
						for i := range in.Definition.Steps {
							if id := in.Definition.Steps[i].ID; after[id] {
								again = append(again, id)
							}
						}
						rejections[target] = rejection
					} else {
						again = append(between(&in.Definition, target, gate.Step), gate.Step)
						if kinds[target] == InteractiveService {
							rejections[target] = rejection
						}
					}
					rerun(again, target, Item{Source: gate.Step, Artifact: record.Artifact, Round: gate.Round, Kind: KindRejection}, gate.Inputs)
					return
				}
				if failure == nil && gate.OnReject != "" {
					failure = fmt.Errorf("step %q rejected %d times, last by %s: %s", gate.Step, gate.Round, d.DecidedBy, d.Comment)
				}
				if failure == nil {
					failure = fmt.Errorf("step %q rejected by %s: %s", gate.Step, d.DecidedBy, d.Comment)
				}
				return
			}
			deliver(gate.Step, out.items())
		})
	})

	// A completion ends a waiting interactive step with the chosen session file as its
	// artifact. When storing it fails the step keeps waiting, so the person can try again.
	completions := workflow.GetSignalChannel(ctx, CompleteSignal)
	selector.AddReceive(completions, func(c workflow.ReceiveChannel, _ bool) {
		var done Completion
		c.Receive(ctx, &done)
		session, ok := sessions[done.Step]
		if !ok || completing[done.Step] || !SessionFilePattern.MatchString(done.File) || done.CompletedBy == "" {
			logger.Warn("ignoring completion without a waiting session", "step", done.Step, "file", done.File)
			return
		}
		completing[session.Step] = true
		g := gen[session.Step]
		request := CompleteSessionRequest{
			TraceID: in.TraceID, Workflow: in.Definition.Name, Step: session.Step, Session: session.Session,
			File: done.File, CompletedBy: done.CompletedBy, Artifact: session.Artifact,
		}
		selector.AddFuture(workflow.ExecuteActivity(ownCtx, CompleteSessionActivity, request), func(f workflow.Future) {
			delete(completing, session.Step)
			if gen[session.Step] != g {
				if _, open := sessions[session.Step]; open {
					delete(sessions, session.Step)
					pending--
					started[session.Step] = false
				}
				return
			}
			var out StepResult
			if err := f.Get(ctx, &out); err != nil {
				logger.Warn("completing the session failed; the step keeps waiting", "step", session.Step, "file", done.File, "error", err)
				return
			}
			pending--
			delete(sessions, session.Step)
			complete(sessionSteps[session.Step], g, "", out.items())
		})
	})
	if in.ResolveAgentSettings {
		sessionFailures := workflow.GetSignalChannel(ctx, SessionFailureSignal)
		selector.AddReceive(sessionFailures, func(c workflow.ReceiveChannel, _ bool) {
			var failed SessionFailure
			c.Receive(ctx, &failed)
			if failed.Type != "SkillScriptNeedsDevPod" {
				logger.Warn("ignoring non-terminal session failure", "step", failed.Step, "type", failed.Type)
				return
			}
			if _, waiting := sessions[failed.Step]; !waiting {
				logger.Warn("ignoring failure without a waiting session", "step", failed.Step, "type", failed.Type)
				return
			}
			pending--
			delete(sessions, failed.Step)
			failure = fmt.Errorf("step %q failed: %s", failed.Step, failed.Error)
		})
	}

	for {
		res.Rounds = roundsOf(kept)
		if failure != nil {
			return res, failure
		}
		// A blocked step ends the run: no later step runs, and the steps in flight are cancelled.
		if blocked {
			return res, nil
		}
		for i := range in.Definition.Steps {
			s := &in.Definition.Steps[i]
			if s.IsNode() || started[s.ID] || holds[s.ID] > 0 || !ready(s, outputs) {
				continue
			}
			started[s.ID] = true
			delete(receipts, s.ID)
			pending++
			if passStep[s.ID] && !inPass[s.ID] {
				passes[s.ID]++
				inPass[s.ID] = true
			}
			// A step a rejection went back to also receives the rejection and what was rejected.
			stepInputs := append(inputs(s, in.Inputs, outputs), extra[s.ID]...)
			g := gen[s.ID]
			run := fmt.Sprintf("%s/%d", in.Run, g)
			// name is the step ID, or <step>.pass-<n> for a step after a merge or batch.
			name := nameOf(s.ID)
			output := ArtifactID(in.Prefix, name)
			var selected []WorkspacePod
			if in.Scoped {
				selected = podsFor(bindings[s.ID])
				if len(selected) != len(bindings[s.ID]) {
					return res, fmt.Errorf("step %q lost an assigned pod", s.ID)
				}
				switch s.Service {
				case AgentService, InteractiveService, TeamService, WorkflowService:
					stepInputs = workspaceInputs(in.TaskRef, stepInputs, kinds)
					if s.Service == AgentService {
						for _, dep := range s.DependsOn {
							for _, r := range receipts[dep] {
								if contains(bindings[s.ID], r.alias) {
									stepInputs = append(stepInputs, Item{Source: dep, Artifact: r.artifact, Round: 1})
								}
							}
						}
					}
				}
			}
			scope := func(settings AgentExecutionSettings) ([]WorkspacePod, string, error) {
				if !in.Scoped {
					return nil, "", nil
				}
				pods := scopedPods(selected, bindings[s.ID], CanMutate(settings.Tools, settings.Skills))
				ref := fmt.Sprintf("%s.workspace-%d", output, g+1)
				return pods, ref, recordScope(ownCtx, ref, in.manifest(s.ID, g, pods), in.TaskRef, stepInputs)
			}
			switch s.Service {
			case GateService:
				gate := PendingGate{
					Step: s.ID, Question: s.Question, Inputs: stepInputs, Artifact: output,
					OnReject: s.OnReject, Round: rounds[s.ID] + 1, Pass: passes[s.ID],
				}
				if s.OnReject != "" {
					gate.MaxRejections = rejectionLimit(s)
				}
				gates[s.ID] = gate
				continue
			case DevPodService:
				resolved, resolveErr := resolveDevPodStep(s, in.sourceInput(s.ID, "default"))
				if resolveErr != nil {
					pending--
					if failure == nil {
						failure = fmt.Errorf("step %q failed: %w", s.ID, resolveErr)
					}
					continue
				}
				create := CreateDevPodRequest{
					TraceID: in.TraceID, Step: s.ID, Repository: resolved.Repository, SourceBranch: resolved.SourceBranch,
					SourceCommit: resolved.SourceCommit, WorkBranch: resolved.WorkBranch,
					Name: s.Name, Protected: s.Protected, Rules: s.Rules,
					TimeoutSeconds: s.TimeoutSeconds, TimeoutMode: s.TimeoutMode,
					PRNumber: resolved.PRNumber, ReadOnly: s.ReadOnly,
					Artifact: output, Metadata: ArtifactID(RunPrefix(in.TraceID), MetadataFile),
				}
				if in.Scoped {
					create.Metadata = ""
					if in.Intake != nil && s.Repository == "{event.repository}" {
						var event intakeEventTemplateData
						if err := json.Unmarshal(in.Intake.Event, &event); err != nil {
							return res, fmt.Errorf("step %q: reading event source: %w", s.ID, err)
						}
						if event.ProviderInstance != "" {
							create.Expected = append(create.Expected, RecordedSource{Provider: event.Kind, Instance: event.ProviderInstance, RemoteID: event.RemoteID, SourceOverride: SourceOverride{SourceKey: SourceKey{Execution: in.executionPath(), PodAlias: s.ID, Checkout: "default"}, SourceCommit: resolved.SourceCommit}})
						}
					}
					if len(in.Sources) > 0 {
						create.Name = ""
					}
					for index := range in.Sources {
						src := &in.Sources[index]
						if src.Execution == in.executionPath() && src.PodAlias == s.ID {
							create.Expected = append(create.Expected, *src)
						}
					}
					create.ResourceKey = fmt.Sprintf("%s/%s/%s/%d", in.TraceID, in.executionPath(), s.ID, g+1)
					held[s.ID] = &DevPod{ResourceKey: create.ResourceKey}
					create.Checkouts, resolveErr = in.resolveCheckouts(s)
					if resolveErr != nil {
						return res, resolveErr
					}
				}
				// The answer comes once the clone and the setup command are done.
				timeout, timeoutErr := s.StartToCloseWithLimits(limits)
				if timeoutErr != nil {
					pending--
					if failure == nil {
						failure = fmt.Errorf("step %q failed: %w", s.ID, timeoutErr)
					}
					continue
				}
				createCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
					TaskQueue:           TaskQueue,
					StartToCloseTimeout: timeout,
					RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: max(s.MaxAttempts, 1)},
				})
				selector.AddFuture(workflow.ExecuteActivity(createCtx, CreateDevPodActivity, create), func(f workflow.Future) {
					pending--
					if gen[s.ID] != g {
						started[s.ID] = false
						return
					}
					var out DevPodResult
					if err := f.Get(ctx, &out); err != nil {
						if failure == nil {
							failure = fmt.Errorf("step %q failed: %w", s.ID, err)
						}
						return
					}
					if in.Scoped {
						out.Pod.Alias = s.ID
					}
					held[s.ID] = &out.Pod
					for _, alias := range owned {
						if other := readyPods[alias]; other != nil && other.ID == out.Pod.ID {
							failure = fmt.Errorf("pods %q and %q resolved to the same physical pod", alias, s.ID)
							return
						}
					}
					readyPods[s.ID] = &out.Pod
					deliver(s.ID, []Item{{Artifact: out.Artifact}})
				})
				continue
			case CommandService:
				timeout := s.CommandTimeoutWithLimits(limits)
				command := CommandRequest{
					TraceID: in.TraceID, Step: s.ID, Pod: podID(s.ID), Command: s.Command, Checkout: string(s.Checkout), OperationID: fmt.Sprintf("%s/%d", output, g+1),
					TimeoutSeconds: int(timeout / time.Second), AllowFailure: s.AllowFailure, Artifact: output,
				}
				if s.RunInput {
					command.RunInput = in.Inputs[0].Artifact
				}
				commandCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
					TaskQueue:           TaskQueue,
					StartToCloseTimeout: timeout + limits.ActivityTimeoutBuffer,
					RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: max(s.MaxAttempts, 1)},
				})
				selector.AddFuture(workflow.ExecuteActivity(commandCtx, RunCommandActivity, command), func(f workflow.Future) {
					pending--
					if gen[s.ID] != g {
						started[s.ID] = false
						return
					}
					var out StepResult
					if err := f.Get(ctx, &out); err != nil {
						var appErr *temporal.ApplicationError
						if failure == nil && s.OnReject != "" && rounds[s.ID] < rejectionLimit(s) && errors.As(err, &appErr) && appErr.Type() == "CommandFailed" {
							rounds[s.ID]++
							rerun([]string{s.OnReject, s.ID}, s.OnReject, Item{Source: s.ID, Artifact: output, Kind: KindRejection}, nil)
							return
						}
						if failure == nil {
							failure = fmt.Errorf("step %q failed: %w", s.ID, err)
						}
						return
					}
					deliver(s.ID, out.items())
				})
				continue
			case DevPodStopService:
				stop := StopDevPodRequest{TraceID: in.TraceID, Pod: podID(s.ID), Artifact: output}
				if in.Scoped {
					target := held[bindings[s.ID][0]]
					if target == nil || target.Reused {
						return res, fmt.Errorf("step %q cannot stop a borrowed pod", s.ID)
					}
					stop.ResourceKey = target.ResourceKey
				}
				selector.AddFuture(workflow.ExecuteActivity(ownCtx, StopDevPodActivity, stop), func(f workflow.Future) {
					pending--
					if gen[s.ID] != g {
						started[s.ID] = false
						return
					}
					var out StepResult
					if err := f.Get(ctx, &out); err != nil {
						if failure == nil {
							failure = fmt.Errorf("step %q failed: %w", s.ID, err)
						}
						return
					}
					if in.Scoped {
						delete(held, bindings[s.ID][0])
					}
					deliver(s.ID, out.items())
				})
				continue
			case InteractiveService:
				agentSettings := make(map[string]AgentExecutionSettings, len(s.SessionAgents()))
				for _, ref := range s.SessionAgents() {
					settings, err := loadAgentSettings(ref)
					if err != nil {
						pending--
						failure = fmt.Errorf("step %q failed to load agent %q: %w", s.ID, ref, err)
						break
					}
					agentSettings[ref] = settings
				}
				if failure != nil {
					continue
				}
				session := PendingSession{
					Step: s.ID, Agent: s.Agent, Agents: s.SessionAgents(), Inputs: stepInputs,
					Artifact: output, Session: SessionPath(in.Prefix, name), Pass: passes[s.ID], DevPod: podID(s.ID),
					AgentSettings: agentSettings,
				}
				primary := agentSettings[s.Agent]
				session.Skills = primary.Skills
				if in.Scoped {
					session.ExecutionID = in.ExecutionID
					session.DevPod = ""
					var err error
					session.Pods, session.ManifestRef, err = scope(primary)
					if err != nil {
						return res, err
					}
				}
				session.TimeoutSeconds = primary.TimeoutSeconds
				session.SkillScriptTimeoutSeconds = primary.SkillScriptTimeoutSeconds
				open := OpenSessionRequest{TraceID: in.TraceID, Session: session.Session, Inputs: stepInputs, DevPod: session.DevPod, Rejection: rejections[s.ID]}
				delete(rejections, s.ID)
				selector.AddFuture(workflow.ExecuteActivity(ownCtx, OpenSessionActivity, open), func(f workflow.Future) {
					if gen[session.Step] != g {
						pending--
						started[session.Step] = false
						return
					}
					if err := f.Get(ctx, nil); err != nil {
						pending--
						if failure == nil {
							failure = fmt.Errorf("step %q failed: %w", session.Step, err)
						}
						return
					}
					sessions[session.Step] = session
				})
				continue
			case RouteService:
				stepCtx, cancelStep := workflow.WithCancel(ctx)
				cancels[s.ID] = cancelStep
				selector.AddFuture(startRoute(stepCtx, ownCtx, in, name, stepInputs, run, podOf(s.ID), selected), func(f workflow.Future) {
					pending--
					delete(cancels, s.ID)
					cancelStep()
					if gen[s.ID] != g {
						started[s.ID] = false
						return
					}
					var child Result
					if err := f.Get(ctx, &child); err != nil {
						if failure == nil {
							failure = fmt.Errorf("step %q failed: %w", s.ID, err)
						}
						return
					}
					if child.WorkspaceRef != "" {
						children[s.ID] = []string{child.WorkspaceRef}
					}
					for id, artifact := range child.Artifacts {
						res.Artifacts[s.ID+"/"+id] = artifact
					}
					if child.Blocked != "" {
						complete(s, g, child.Blocked, nil)
						return
					}
					// Nothing depends on a route step; the empty output marks it as finished.
					outputs[s.ID] = []Item{}
				})
				continue
			case WorkflowService:
				stepCtx, cancelStep := workflow.WithCancel(ctx)
				cancels[s.ID] = cancelStep
				childID := workflow.GetInfo(ctx).WorkflowExecution.ID + "/" + name
				childWorkflowIDs[s.ID] = childID
				nested := startNested(stepCtx, ownCtx, &nestedRun{
					TraceID: in.TraceID, Name: s.Workflow, Inputs: stepInputs,
					Prefix: output, Depth: in.Depth + 1, Run: run, DevPod: podOf(s.ID), Inherited: selected, Scoped: in.Scoped, TaskRef: in.TaskRef, Sources: in.Sources,
					WorkflowID: childID,
					Intake:     in.Intake, ResolveAgentSettings: in.ResolveAgentSettings,
					Limits: in.Limits,
				})
				selector.AddFuture(nested, func(f workflow.Future) {
					pending--
					delete(cancels, s.ID)
					delete(childWorkflowIDs, s.ID)
					cancelStep()
					if gen[s.ID] != g {
						started[s.ID] = false
						return
					}
					var child NestedResult
					if err := f.Get(ctx, &child); err != nil {
						if failure == nil {
							failure = fmt.Errorf("step %q failed: %w", s.ID, err)
						}
						return
					}
					if child.WorkspaceRef != "" {
						children[s.ID] = []string{child.WorkspaceRef}
					}
					for id, artifact := range child.Artifacts {
						res.Artifacts[s.ID+"/"+id] = artifact
					}
					// The output is every item of the nested run's final step.
					complete(s, g, child.Blocked, child.Output)
				})
				continue
			case TeamService:
				team := PendingTeam{Step: s.ID, Team: TeamPath(in.Prefix, name), Pass: passes[s.ID], WorkflowVersion: DefinitionVersion(&in.Definition)}
				teams[s.ID] = team
				teamIn := TeamInput{
					ExecutionID: in.ExecutionID, Generation: g + 1,
					TraceID: in.TraceID, Workflow: WorkflowRef(in.Definition.Name, DefinitionVersion(&in.Definition)), Step: *s, Inputs: stepInputs, Prefix: in.Prefix,
					Artifact: output, Team: team.Team, Depth: in.Depth, Run: run, Rejection: rejections[s.ID], DevPod: podOf(s.ID), Inherited: selected, Scoped: in.Scoped, TaskRef: in.TaskRef, Sources: in.Sources,
					Intake: in.Intake, ResolveAgentSettings: in.ResolveAgentSettings,
					Limits: in.Limits,
				}
				delete(rejections, s.ID)
				stepCtx, cancelStep := workflow.WithCancel(ctx)
				cancels[s.ID] = cancelStep
				teamWFID := workflow.GetInfo(ctx).WorkflowExecution.ID + "/" + name
				teamWorkflowIDs[s.ID] = teamWFID
				childCtx := workflow.WithChildOptions(stepCtx, workflow.ChildWorkflowOptions{
					WorkflowID: teamWFID,
					TaskQueue:  TaskQueue,
					Memo:       map[string]any{"workflow": in.Definition.Name, "trace_id": in.TraceID, "team": team.Team},
					// A team that runs again waits until its cancelled earlier run has closed.
					WaitForCancellation: true,
				})
				selector.AddFuture(workflow.ExecuteChildWorkflow(childCtx, TeamWorkflowName, teamIn), func(f workflow.Future) {
					pending--
					delete(teams, team.Step)
					delete(cancels, team.Step)
					delete(teamWorkflowIDs, team.Step)
					cancelStep()
					if gen[team.Step] != g {
						started[team.Step] = false
						return
					}
					var out StepResult
					if err := f.Get(ctx, &out); err != nil {
						if failure == nil {
							failure = fmt.Errorf("step %q failed: %w", team.Step, err)
						}
						return
					}
					children[s.ID] = out.WorkspaceRefs
					complete(s, g, out.Blocked, out.items())
				})
				continue
			}
			settings, err := loadAgentSettings(s.Agent)
			if err != nil {
				pending--
				failure = fmt.Errorf("step %q failed to load agent %q: %w", s.ID, s.Agent, err)
				continue
			}
			req := StepRequest{
				TraceID:                   in.TraceID,
				ExecutionID:               in.ExecutionID,
				ParentExecutionID:         in.ParentExecutionID,
				Workflow:                  WorkflowRef(in.Definition.Name, DefinitionVersion(&in.Definition)),
				StepID:                    s.ID,
				Agent:                     s.Agent,
				Function:                  s.Function,
				Params:                    s.Params,
				Files:                     s.Files,
				Inputs:                    stepInputs,
				OutputArtifact:            output,
				DevPod:                    podID(s.ID),
				Skills:                    settings.Skills,
				SkillScriptTimeoutSeconds: settings.SkillScriptTimeoutSeconds,
			}
			if in.Scoped && s.Service == AgentService {
				req.DevPod = ""
				req.Pods, req.ManifestRef, err = scope(settings)
				if err != nil {
					return res, err
				}
			}
			if in.Intake != nil {
				var target struct {
					TraceID     string `json:"trace_id"`
					ExecutionID string `json:"execution_id"`
				}
				if strings.TrimSpace(string(in.Intake.Event)) != "" {
					if unmarshalErr := json.Unmarshal(in.Intake.Event, &target); unmarshalErr != nil {
						logger.Warn("decoding intake event target fields failed", "step", s.ID, "error", unmarshalErr)
					}
				}
				req.ProducerTraceID, req.TargetTraceID, req.TargetExecutionID, req.BindingRevision = in.TraceID, target.TraceID, target.ExecutionID, in.Intake.BindingRevision
			}
			timeout, timeoutErr := s.StartToCloseWithLimits(limits)
			if timeoutErr != nil {
				pending--
				if failure == nil {
					failure = fmt.Errorf("step %q failed: %w", s.ID, timeoutErr)
				}
				continue
			}
			if s.Service == AgentService {
				if settings.TimeoutSeconds <= 0 {
					pending--
					failure = temporal.NewNonRetryableApplicationError(
						fmt.Sprintf("step %q failed: agent %q has no positive timeout_seconds", s.ID, s.Agent), "InvalidAgent", nil,
					)
					continue
				}
				req.TimeoutSeconds = settings.TimeoutSeconds
				// Give the agent service the exact timeout_seconds and keep Temporal's activity
				// timeout longer by the configured buffer so the agent aborts and reports the timeout cleanly.
				timeout = time.Duration(settings.TimeoutSeconds)*time.Second + limits.ActivityTimeoutBuffer
			}
			attempts := s.MaxAttempts
			if attempts == 0 {
				attempts = 1 // no retries unless the step sets max_attempts
			}
			stepCtx, cancelStep := workflow.WithCancel(ctx)
			forceCancels[s.ID] = cancelStep
			actx := workflow.WithActivityOptions(stepCtx, workflow.ActivityOptions{
				TaskQueue:           s.Service,
				StartToCloseTimeout: timeout,
				HeartbeatTimeout:    limits.HeartbeatTimeout,
				RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: attempts},
			})
			activity := s.Activity
			if activity == "" {
				activity = DefaultActivity
			}
			id := s.ID
			var fut workflow.Future
			if s.Service == AgentService && settings.PingIntervalSeconds > 0 {
				req.ShutdownMarker = RunPrefix(in.TraceID) + "/shutdown.json"
				wake := workflow.NewBufferedChannel(stepCtx, 8)
				persistentWake[id] = wake
				fut = startPersistentAgent(stepCtx, actx, activity, &req, &settings, func() bool { return coopStopped[id] }, wake)
			} else {
				fut = workflow.ExecuteActivity(actx, activity, req)
			}
			selector.AddFuture(fut, func(f workflow.Future) {
				pending--
				delete(forceCancels, id)
				delete(persistentWake, id)
				cancelStep()
				if gen[id] != g {
					started[id] = false
					return
				}
				var out StepResult
				if err := f.Get(ctx, &out); err != nil {
					if failure == nil {
						failure = fmt.Errorf("step %q failed: %w", id, err)
					}
					return
				}
				complete(s, g, out.Blocked, out.items())
			})
		}
		// A merge or batch forwards its next message once the steps after it are idle. Those
		// steps then run again as a new pass.
		released := false
		for _, n := range nodes {
			now := workflow.Now(ctx)
			if n.step.Service == MergeService && n.expired(now) {
				failure = n.timeoutError()
				break
			}
			if busy(n.segment) {
				continue
			}
			items, ok := n.release(now)
			if !ok {
				continue
			}
			released = true
			for _, id := range n.segment {
				started[id], inPass[id] = false, false
				delete(outputs, id)
				delete(rounds, id)
				delete(rejections, id)
				delete(kept, id)
				delete(extra, id)
			}
			finish(n.step.ID, items)
			if failure != nil {
				break
			}
		}
		if failure != nil {
			continue
		}
		// Each node has one timer for its input timeout. It is replaced when the expiry changes.
		timers := 0
		for _, n := range nodes {
			want := n.deadline()
			if !want.After(workflow.Now(ctx)) {
				// No timeout runs, or it is due and the node waits for the steps after it.
				want = time.Time{}
			}
			if !want.Equal(n.armed) {
				if n.cancel != nil {
					n.cancel()
					n.cancel = nil
				}
				n.armed = want
				n.seq++
				if !want.IsZero() {
					timerCtx, cancelTimer := workflow.WithCancel(ctx)
					n.cancel = cancelTimer
					seq := n.seq
					selector.AddFuture(workflow.NewTimer(timerCtx, want.Sub(workflow.Now(ctx))), func(workflow.Future) {
						if n.seq == seq {
							n.armed, n.cancel = time.Time{}, nil
						}
					})
				}
			}
			if !n.armed.IsZero() {
				timers++
			}
		}
		if released {
			continue
		}
		// The run is complete when no step is running, no release is waiting, and no timer is pending.
		if pending == 0 && timers == 0 {
			var refs []string
			for i := range in.Definition.Steps {
				refs = append(refs, children[in.Definition.Steps[i].ID]...)
			}
			if (in.Scoped && len(owned) > 0) || len(refs) > 0 {
				pods := podsFor(owned)
				if len(pods) != len(owned) {
					return res, errors.New("cannot finalize an incomplete workspace manifest")
				}
				for i := range pods {
					pods[i].Execution = in.executionPath()
				}
				record := WorkspaceRecord{Ref: in.Prefix + "/workspaces.json", Manifest: *in.manifest("", 0, pods), Children: refs}
				if err := workflow.ExecuteActivity(ownCtx, "RecordWorkspaces", record).Get(ctx, nil); err != nil {
					return res, err
				}
				res.WorkspaceRef = record.Ref
			}
			return res, nil
		}
		selector.Select(ctx)
	}
}

// startRoute resolves the workflow named in the route step's input artifact
// and runs it as a child workflow under the same trace. The child's steps
// store their artifacts under "<prefix>/<name>", where name is the route step
// or its pass. The routed workflow receives the item that named the route.
func startRoute(ctx, ownCtx workflow.Context, in *Input, name string, stepInputs []Item, run string, pod *DevPod, selected []WorkspacePod) workflow.Future {
	future, setter := workflow.NewFuture(ctx)
	workflow.Go(ctx, func(ctx workflow.Context) {
		var routed RouteResult
		if err := workflow.ExecuteActivity(ownCtx, ResolveRouteActivity, RouteRequest{Inputs: stepInputs}).Get(ctx, &routed); err != nil {
			setter.Set(nil, err)
			return
		}
		if _, err := workspaceBindings(&routed.Definition, selected, nil); err != nil {
			setter.Set(nil, err)
			return
		}
		childCtx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
			WorkflowID: workflow.GetInfo(ctx).WorkflowExecution.ID + "/" + name,
			TaskQueue:  TaskQueue,
			Memo:       map[string]any{"workflow": routed.Definition.Name, "workflow_version": DefinitionVersion(&routed.Definition), "trace_id": in.TraceID, "artifact_prefix": ArtifactID(in.Prefix, name)},
			// A route that runs again waits until its cancelled earlier run has closed.
			WaitForCancellation: true,
		})
		var child Result
		err := workflow.ExecuteChildWorkflow(childCtx, WorkflowName, Input{
			TraceID:    in.TraceID,
			Definition: routed.Definition,
			Inputs:     routed.Inputs,
			Prefix:     ArtifactID(in.Prefix, name),
			Depth:      in.Depth + 1,
			Run:        run,
			DevPod:     pod, Inherited: selected, Scoped: in.Scoped, TaskRef: in.TaskRef, Sources: in.Sources,
			Intake:               in.Intake,
			ResolveAgentSettings: in.ResolveAgentSettings,
			Limits:               in.Limits,
		}).Get(ctx, &child)
		setter.Set(child, err)
	})
	return future
}

// roundsOf returns how often every step that ran again after a rejection has run, or nil
// when none did.
func roundsOf(kept map[string]int) map[string]int {
	if len(kept) == 0 {
		return nil
	}
	rounds := make(map[string]int, len(kept))
	for id, n := range kept {
		rounds[id] = n + 1
	}
	return rounds
}

// ready reports whether every dependency of the step has finished its current run.
func ready(s *Step, outputs map[string][]Item) bool {
	for _, d := range s.DependsOn {
		if _, ok := outputs[d]; !ok {
			return false
		}
	}
	return true
}

// inputs returns the items a step receives: the items of its dependencies in depends_on
// order, those of a merge or batch added flat, or the run's inputs for a step without
// dependencies.
func inputs(s *Step, runInputs []Item, outputs map[string][]Item) []Item {
	list := []Item{}
	if len(s.DependsOn) == 0 {
		return append(list, runInputs...)
	}
	for _, d := range s.DependsOn {
		list = append(list, outputs[d]...)
	}
	return list
}

// DevPodOverride overrides a workflow's devpod step target for a single run.
// SourceCommit may be a 7-64 character hex commit hash or "HEAD" (resolved on clone).
type DevPodOverride struct {
	Repository   string `json:"repository,omitempty"`
	SourceBranch string `json:"source_branch,omitempty"`
	SourceCommit string `json:"source_commit,omitempty"`
}

// Empty reports whether no override field is set.
func (o *DevPodOverride) Empty() bool {
	return o == nil || (strings.TrimSpace(o.Repository) == "" && strings.TrimSpace(o.SourceBranch) == "" && strings.TrimSpace(o.SourceCommit) == "")
}

type resolvedDevPodStep struct {
	Repository   string
	SourceBranch string
	SourceCommit string
	WorkBranch   string
	PRNumber     int
}

type intakeEventTemplateData struct {
	Kind             string `json:"kind"`
	ProviderInstance string `json:"provider_instance"`
	RemoteID         string `json:"remote_id"`
	InstanceID       string `json:"instance_id"`
	Repository       string `json:"repository"`
	SourceBranch     string `json:"source_branch"`
	HeadBranch       string `json:"head_branch"`
	BaseBranch       string `json:"base_branch"`
	HeadSHA          string `json:"head_sha"`
	DefaultBranch    string `json:"default_branch"`
	PRNumber         int    `json:"pr_number"`
	Number           int    `json:"number"`
}

func resolveDevPodStep(s *Step, in *Input) (resolvedDevPodStep, error) {
	traceID := ""
	if in != nil {
		traceID = in.TraceID
	}
	out := resolvedDevPodStep{
		Repository:   s.Repository,
		SourceBranch: s.SourceBranch,
		SourceCommit: s.SourceCommit,
		WorkBranch:   WorkBranchName(s.WorkBranch, traceID),
	}
	var vars intakeEventTemplateData
	hasEvent := false
	if in != nil && in.Intake != nil && len(in.Intake.Event) > 0 {
		if json.Unmarshal(in.Intake.Event, &vars) == nil {
			hasEvent = true
		}
	}
	prNum := vars.PRNumber
	if prNum == 0 {
		prNum = vars.Number
	}
	prNumStr := ""
	if prNum > 0 {
		prNumStr = strconv.Itoa(prNum)
	}
	sourceBranchVal := vars.SourceBranch
	if sourceBranchVal == "" {
		sourceBranchVal = vars.HeadBranch
	}
	if sourceBranchVal == "" {
		sourceBranchVal = vars.DefaultBranch
	}
	replacements := []string{
		"{event.repository}", vars.Repository,
		"{event.source_branch}", sourceBranchVal,
		"{event.head_branch}", vars.HeadBranch,
		"{event.base_branch}", vars.BaseBranch,
		"{event.pr_number}", prNumStr,
		"{event.head_sha}", vars.HeadSHA,
	}
	expand := func(raw, fieldName string, required bool) (string, error) {
		if !strings.Contains(raw, "{event.") {
			return raw, nil
		}
		if !hasEvent {
			return "", fmt.Errorf("devpod step references %s template %q, which requires an intake event", fieldName, raw)
		}
		val := strings.NewReplacer(replacements...).Replace(raw)
		if strings.Contains(val, "{event.") {
			return "", fmt.Errorf("devpod step references unsupported template in %s: %q", fieldName, raw)
		}
		if required && strings.TrimSpace(val) == "" {
			return "", fmt.Errorf("intake event does not provide a value for %s (%q)", fieldName, raw)
		}
		return val, nil
	}
	var err error
	ov := (*DevPodOverride)(nil)
	if in != nil && in.DevPodOverride != nil {
		ov = in.DevPodOverride
	}
	if ov != nil && strings.TrimSpace(ov.Repository) != "" {
		out.Repository = strings.TrimSpace(ov.Repository)
	} else if out.Repository, err = expand(out.Repository, "repository", out.Repository != ""); err != nil {
		return out, err
	}
	if ov != nil && strings.TrimSpace(ov.SourceBranch) != "" {
		out.SourceBranch = strings.TrimSpace(ov.SourceBranch)
	} else if out.SourceBranch, err = expand(out.SourceBranch, "source_branch", out.Repository != ""); err != nil {
		return out, err
	}
	if ov != nil && strings.TrimSpace(ov.SourceCommit) != "" {
		c := strings.TrimSpace(ov.SourceCommit)
		if strings.EqualFold(c, "HEAD") {
			out.SourceCommit = ""
		} else {
			out.SourceCommit = strings.ToLower(c)
		}
	} else if out.SourceCommit, err = expand(out.SourceCommit, "source_commit", s.SourceCommit != ""); err != nil {
		return out, err
	}
	if s.SourceCommit == "{event.head_sha}" && hasEvent && vars.ProviderInstance != "" && ov == nil {
		if vars.Repository != vars.InstanceID || vars.RemoteID == "" || vars.Kind == "" || !commitHashPattern.MatchString(out.SourceCommit) || (len(out.SourceCommit) != 40 && len(out.SourceCommit) != 64) {
			return out, errors.New("provider event must identify the registered repository and full source commit")
		}
	}
	if strings.EqualFold(strings.TrimSpace(out.SourceCommit), "HEAD") {
		out.SourceCommit = ""
	}
	if out.WorkBranch, err = expand(out.WorkBranch, "work_branch", !s.ReadOnly && out.Repository != ""); err != nil {
		return out, err
	}
	if !s.ReadOnly && out.Repository != "" && strings.TrimSpace(out.WorkBranch) == "" {
		out.WorkBranch = WorkBranchName("agent/"+TraceIDPlaceholder, traceID)
	}
	if s.ReadOnly && out.Repository != "" && strings.TrimSpace(out.WorkBranch) == "" {
		out.WorkBranch = out.SourceBranch
	}
	if prNum > 0 && (ov == nil || strings.TrimSpace(ov.SourceBranch) == "") && (strings.Contains(s.SourceBranch, "{event.head_branch}") || strings.Contains(s.SourceBranch, "{event.source_branch}") || strings.Contains(s.SourceBranch, "{event.pr_number}")) {
		out.PRNumber = prNum
	}
	return out, nil
}

// startPersistentAgent runs a standalone persistent agent step in a loop governed by its
// ping interval/mode until cooperative shutdown is signalled (exiting cleanly into downstream
// workflow nodes) or ctx is cancelled by a forced stop.
func startPersistentAgent(ctx, actx workflow.Context, activityName string, req *StepRequest, settings *AgentExecutionSettings, coopStopped func() bool, wake workflow.ReceiveChannel) workflow.Future {
	initial := *req
	fut, setter := workflow.NewFuture(ctx)
	workflow.Go(ctx, func(ctx workflow.Context) {
		interval := time.Duration(settings.PingIntervalSeconds) * time.Second
		pingText := strings.TrimSpace(settings.PingPrompt)
		if pingText == "" {
			pingText = "Scheduled ping check-in."
		}
		turnStart := workflow.Now(ctx)
		var out StepResult
		err := workflow.ExecuteActivity(actx, activityName, initial).Get(ctx, &out)
		for err == nil && out.Blocked == "" && !coopStopped() {
			if ctx.Err() != nil {
				err = ctx.Err()
				break
			}
			waitDur := interval
			if settings.PingMode == pingModeFixed {
				elapsed := workflow.Now(ctx).Sub(turnStart)
				if elapsed < interval {
					waitDur = interval - elapsed
				} else {
					waitDur = 0
				}
			}
			if waitDur > 0 {
				tCtx, tCancel := workflow.WithCancel(ctx)
				sel := workflow.NewSelector(ctx)
				sel.AddFuture(workflow.NewTimer(tCtx, waitDur), func(workflow.Future) {})
				sel.AddReceive(wake, func(c workflow.ReceiveChannel, _ bool) {
					var sig any
					for c.ReceiveAsync(&sig) {
					}
				})
				sel.AddReceive(ctx.Done(), func(c workflow.ReceiveChannel, _ bool) {
					c.Receive(ctx, nil)
				})
				sel.Select(ctx)
				tCancel()
			}
			if ctx.Err() != nil {
				err = ctx.Err()
				break
			}
			if coopStopped() {
				break
			}
			pingReq := initial
			pingReq.Ping = pingText
			turnStart = workflow.Now(ctx)
			err = workflow.ExecuteActivity(actx, activityName, pingReq).Get(ctx, &out)
		}
		setter.Set(out, err)
	})
	return fut
}
