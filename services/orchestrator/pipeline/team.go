package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
	"go.yaml.in/yaml/v3"
)

// Services of nested work.
const (
	// WorkflowService marks a step that runs the workflow named by its workflow field as a
	// child run under the same trace.
	WorkflowService = "workflow"
	// TeamService marks a step in which a lead agent and other members work together by
	// sending each other messages until the lead finishes the team.
	TeamService = "team"
)

// OperationalLimits are captured in workflow inputs so a run retains the
// service settings that applied when it started.
type OperationalLimits struct {
	MaxTurns              int           `json:"max_turns"`
	MaxDepth              int           `json:"max_depth"`
	MaxRejections         int           `json:"max_rejections"`
	TurnTimeout           time.Duration `json:"turn_timeout"`
	MaxNudges             int           `json:"max_nudges"`
	DefaultCapacity       int           `json:"default_capacity"`
	DefaultInputTimeout   int           `json:"default_input_timeout"`
	DefaultCommandTimeout time.Duration `json:"default_command_timeout"`
	MaxCommandTimeout     time.Duration `json:"max_command_timeout"`
	MaxGroupLabel         int           `json:"max_group_label"`
	DefaultStepTimeout    time.Duration `json:"default_step_timeout"`
	ActivityTimeout       time.Duration `json:"activity_timeout"`
	ActivityTimeoutBuffer time.Duration `json:"activity_timeout_buffer"`
	HeartbeatTimeout      time.Duration `json:"heartbeat_timeout"`
	ActivityMaxAttempts   int32         `json:"activity_max_attempts"`
	TeamTurnMaxAttempts   int32         `json:"team_turn_max_attempts"`
}

type historicalOperationalLimits struct {
	DefaultMaxTurns       *int   `yaml:"default_max_turns"`
	MaxDepth              *int   `yaml:"max_depth"`
	DefaultMaxRejections  *int   `yaml:"default_max_rejections"`
	DefaultTurnTimeout    *int   `yaml:"default_turn_timeout"`
	MaxNudges             *int   `yaml:"max_nudges"`
	DefaultCapacity       *int   `yaml:"default_capacity"`
	DefaultInputTimeout   *int   `yaml:"default_input_timeout"`
	DefaultCommandTimeout *int   `yaml:"default_command_timeout"`
	MaxCommandTimeout     *int   `yaml:"max_command_timeout"`
	MaxGroupLabel         *int   `yaml:"max_group_label"`
	DefaultStepTimeout    *int   `yaml:"default_step_timeout"`
	ActivityTimeout       *int   `yaml:"activity_timeout"`
	ActivityMaxAttempts   *int32 `yaml:"activity_max_attempts"`
	ActivityTimeoutBuffer *int   `yaml:"activity_timeout_buffer"`
	HeartbeatTimeout      *int   `yaml:"heartbeat_timeout"`
	TeamTurnMaxAttempts   *int32 `yaml:"team_turn_max_attempts"`
}

// ParseOperationalLimitsYAML reads the pipeline section used by tools outside the service
// process. Every getter rejects a missing key before returning the immutable snapshot.
func ParseOperationalLimitsYAML(data []byte) (OperationalLimits, error) {
	var stored historicalOperationalLimits
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&stored); err != nil {
		return OperationalLimits{}, err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return OperationalLimits{}, errors.New("pipeline configuration must contain one YAML document")
	}
	positive := func(key string, value *int) (int, error) {
		if value == nil {
			return 0, fmt.Errorf("pipeline.%s is required", key)
		}
		if *value <= 0 {
			return 0, fmt.Errorf("pipeline.%s must be greater than zero", key)
		}
		return *value, nil
	}
	positiveInt32 := func(key string, value *int32) (int32, error) {
		if value == nil {
			return 0, fmt.Errorf("pipeline.%s is required", key)
		}
		if *value <= 0 {
			return 0, fmt.Errorf("pipeline.%s must be greater than zero", key)
		}
		return *value, nil
	}
	seconds := func(key string, value *int) (time.Duration, error) {
		v, err := positive(key, value)
		if err != nil {
			return 0, err
		}
		return time.Duration(v) * time.Second, nil
	}
	var limits OperationalLimits
	var err error
	if limits.MaxTurns, err = positive("default_max_turns", stored.DefaultMaxTurns); err != nil {
		return OperationalLimits{}, err
	}
	if limits.MaxDepth, err = positive("max_depth", stored.MaxDepth); err != nil {
		return OperationalLimits{}, err
	}
	if limits.MaxRejections, err = positive("default_max_rejections", stored.DefaultMaxRejections); err != nil {
		return OperationalLimits{}, err
	}
	if limits.TurnTimeout, err = seconds("default_turn_timeout", stored.DefaultTurnTimeout); err != nil {
		return OperationalLimits{}, err
	}
	if limits.MaxNudges, err = positive("max_nudges", stored.MaxNudges); err != nil {
		return OperationalLimits{}, err
	}
	if limits.DefaultCapacity, err = positive("default_capacity", stored.DefaultCapacity); err != nil {
		return OperationalLimits{}, err
	}
	if limits.DefaultInputTimeout, err = positive("default_input_timeout", stored.DefaultInputTimeout); err != nil {
		return OperationalLimits{}, err
	}
	if limits.DefaultCommandTimeout, err = seconds("default_command_timeout", stored.DefaultCommandTimeout); err != nil {
		return OperationalLimits{}, err
	}
	if limits.MaxCommandTimeout, err = seconds("max_command_timeout", stored.MaxCommandTimeout); err != nil {
		return OperationalLimits{}, err
	}
	if limits.MaxGroupLabel, err = positive("max_group_label", stored.MaxGroupLabel); err != nil {
		return OperationalLimits{}, err
	}
	if limits.DefaultStepTimeout, err = seconds("default_step_timeout", stored.DefaultStepTimeout); err != nil {
		return OperationalLimits{}, err
	}
	if limits.ActivityTimeout, err = seconds("activity_timeout", stored.ActivityTimeout); err != nil {
		return OperationalLimits{}, err
	}
	if limits.ActivityMaxAttempts, err = positiveInt32("activity_max_attempts", stored.ActivityMaxAttempts); err != nil {
		return OperationalLimits{}, err
	}
	if limits.ActivityTimeoutBuffer, err = seconds("activity_timeout_buffer", stored.ActivityTimeoutBuffer); err != nil {
		return OperationalLimits{}, err
	}
	if limits.HeartbeatTimeout, err = seconds("heartbeat_timeout", stored.HeartbeatTimeout); err != nil {
		return OperationalLimits{}, err
	}
	if limits.TeamTurnMaxAttempts, err = positiveInt32("team_turn_max_attempts", stored.TeamTurnMaxAttempts); err != nil {
		return OperationalLimits{}, err
	}
	if err := limits.Validate(); err != nil {
		return OperationalLimits{}, err
	}
	return limits, nil
}

func operationalLimitsForWorkflow(limits *OperationalLimits) (OperationalLimits, error) {
	if limits == nil {
		return OperationalLimits{}, errors.New("operational limits are required")
	}
	if err := limits.Validate(); err != nil {
		return OperationalLimits{}, err
	}
	return *limits, nil
}

// Validate rejects an incomplete operational snapshot. Each error names the YAML key that
// supplies the value, so a bad deployment fails with the setting an operator must repair.
func (l *OperationalLimits) Validate() error {
	values := []struct {
		key   string
		value int64
	}{
		{"pipeline.default_max_turns", int64(l.MaxTurns)},
		{"pipeline.max_depth", int64(l.MaxDepth)},
		{"pipeline.default_max_rejections", int64(l.MaxRejections)},
		{"pipeline.default_turn_timeout", int64(l.TurnTimeout)},
		{"pipeline.max_nudges", int64(l.MaxNudges)},
		{"pipeline.default_capacity", int64(l.DefaultCapacity)},
		{"pipeline.default_input_timeout", int64(l.DefaultInputTimeout)},
		{"pipeline.default_command_timeout", int64(l.DefaultCommandTimeout)},
		{"pipeline.max_command_timeout", int64(l.MaxCommandTimeout)},
		{"pipeline.max_group_label", int64(l.MaxGroupLabel)},
		{"pipeline.default_step_timeout", int64(l.DefaultStepTimeout)},
		{"pipeline.activity_timeout", int64(l.ActivityTimeout)},
		{"pipeline.activity_max_attempts", int64(l.ActivityMaxAttempts)},
		{"pipeline.activity_timeout_buffer", int64(l.ActivityTimeoutBuffer)},
		{"pipeline.heartbeat_timeout", int64(l.HeartbeatTimeout)},
		{"pipeline.team_turn_max_attempts", int64(l.TeamTurnMaxAttempts)},
	}
	for _, setting := range values {
		if setting.value <= 0 {
			return fmt.Errorf("%s is required and must be greater than zero", setting.key)
		}
	}
	if l.DefaultCommandTimeout > l.MaxCommandTimeout {
		return errors.New("pipeline.default_command_timeout must not exceed pipeline.max_command_timeout")
	}
	return nil
}

// TeamWorkflowName is the registered Temporal workflow type of the team loop.
const TeamWorkflowName = "Team"

// ActiveMembersQuery reports the names of all in-flight turns in a team workflow.
const ActiveMembersQuery = "active_members"

// TeamTurnActivity is the agent service's activity that runs one turn of a team member.
const TeamTurnActivity = "TeamTurn"

// Activity names of the orchestrator's own activities for teams and nested workflows.
const (
	OpenTeamActivity        = "OpenTeam"
	TeamStateActivity       = "TeamState"
	PrepareTeamTurnActivity = "PrepareTeamTurn"
	TeamTaskActivity        = "TeamTask"
	PostTeamMessageActivity = "PostTeamMessage"
	WriteTeamOutputActivity = "WriteTeamOutput"
	ResolveWorkflowActivity = "ResolveWorkflow"
)

// WorkflowSender is the reserved member name under which the orchestrator posts the task
// and gate rejections to the lead.
const WorkflowSender = "workflow"

// NudgeText is posted to the lead when nobody is working and the team is not finished.
const NudgeText = "No member is working and you have not finished. Check the workspace files and your channels, " +
	"then either send instructions with send_message or end the work with finish_team(team, member, files, summary)."

// Member kinds.
const (
	AgentMember    = "agent"
	WorkflowMember = "workflow"
)

// TeamMember is one member of a team as stored in team.json.
type TeamMember struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Ref         string `json:"ref"`
	Description string `json:"description"`
}

// OneWay is the optional third entry of a channel in a team step: only the first member sends.
const OneWay = "one-way"

// TeamChannel is a stored chat between two or more members. Senders lists the members allowed
// to post on the channel; when empty (and From is empty), every member may send. From is kept
// for two-member one-way compatibility.
type TeamChannel struct {
	ID      string   `json:"id"`
	From    string   `json:"from,omitempty"`
	Senders []string `json:"senders,omitempty"`
	Members []string `json:"members"`
}

const pingModeFixed = "fixed"

// sends reports whether the member may send on the channel.
func (c *TeamChannel) sends(member string) bool {
	if !contains(c.Members, member) {
		return false
	}
	if len(c.Senders) > 0 {
		return contains(c.Senders, member)
	}
	return c.From == "" || c.From == member
}

// TeamManifest is stored as <team>/team.json.
type TeamManifest struct {
	Lead         string `json:"lead"`
	EntryChannel string `json:"entry_channel,omitempty"`
	TraceID      string `json:"trace_id"`
	StepID       string `json:"step_id"`
	// Run marks the run of the team step that last opened the team; Round counts those runs.
	Run      string        `json:"run"`
	Members  []TeamMember  `json:"members"`
	Channels []TeamChannel `json:"channels"`
	Round    int           `json:"round"`
	Human    bool          `json:"human,omitempty"`
}

// TeamMessage is one message of a queue; Seq counts from 1 per queue.
type TeamMessage struct {
	Text string `json:"text"`
	Sent string `json:"sent"`
	Seq  uint64 `json:"seq"`
}

// TeamQueue is stored as <team>/channels/<channel-id>/<sender>.json: the messages one member
// of a channel sent to the other. A channel is its two queues; each queue is written only on
// behalf of its sender, the orchestrator writing those of "workflow" and of workflow members.
// A queue that does not exist yet is empty.
type TeamQueue struct {
	Channel  string        `json:"channel"`
	From     string        `json:"from"`
	To       string        `json:"to"`
	Messages []TeamMessage `json:"messages"`
}

// sentLayout is RFC 3339 in UTC with a fixed number of fractional digits, so the sent times
// of the two queues of a channel also order as text.
const sentLayout = "2006-01-02T15:04:05.000000Z07:00"

// other returns the member on the other end of a channel.
func (c *TeamChannel) other(member string) string {
	for _, name := range c.Members {
		if name != member {
			return name
		}
	}
	return member
}

// TeamFinished is stored as <team>/finished.json by the finish_team tool.
type TeamFinished struct {
	Summary string   `json:"summary"`
	Files   []string `json:"files"`
}

// TeamOutputFile names one result file of a team and the blob that holds it.
type TeamOutputFile struct {
	Name     string `json:"name"`
	Artifact string `json:"artifact"`
}

// TeamOutput is the output artifact of a team step.
type TeamOutput struct {
	Summary string           `json:"summary"`
	Team    string           `json:"team"`
	Files   []TeamOutputFile `json:"files"`
}

// PendingTeam describes a team step that is running. Team is the blob prefix of the team.
// Pass is the pass of a team that runs after a merge or batch.
type PendingTeam struct {
	Step            string `json:"step"`
	Team            string `json:"team"`
	WorkflowVersion int    `json:"workflow_version"`
	Pass            int    `json:"pass,omitempty"`
}

// TeamRejection is the gate rejection a team receives when it runs again.
type TeamRejection struct {
	Gate      string `json:"gate"`
	DecidedBy string `json:"decided_by"`
	Reason    string `json:"reason"`
	Round     int    `json:"round"`
}

// TeamInput starts the team loop of one team step.
type TeamInput struct {
	Sources     []RecordedSource `json:"sources,omitempty"`
	Inherited   []WorkspacePod   `json:"inherited,omitempty"`
	TaskRef     string           `json:"task_ref,omitempty"`
	ExecutionID string           `json:"execution_id,omitempty"`
	TraceID     string           `json:"trace_id"`
	Workflow    string           `json:"workflow"`
	Inputs      []Item           `json:"inputs"`
	Prefix      string           `json:"prefix"`
	Artifact    string           `json:"artifact"`
	Team        string           `json:"team"`
	// Run changes whenever the team step runs again, so OpenTeam can tell that from a retry.
	Run       string         `json:"run,omitempty"`
	Rejection *TeamRejection `json:"rejection,omitempty"`
	// DevPod is the run's dev pod, nil when the team works without one.
	DevPod               *DevPod           `json:"dev_pod,omitempty"`
	Intake               *IntakeInput      `json:"intake,omitempty"`
	Step                 Step              `json:"step"`
	Generation           int               `json:"generation,omitempty"`
	Depth                int               `json:"depth,omitempty"`
	Scoped               bool              `json:"scoped,omitempty"`
	ResolveAgentSettings bool              `json:"resolve_agent_settings,omitempty"`
	Limits               OperationalLimits `json:"limits,omitempty"`
}

// TeamTurnRequest is the input of the agent service's TeamTurn activity. DevPod is the ID of
// the run's dev pod, empty when the run has none.
type TeamTurnRequest struct {
	Pods        []WorkspacePod `json:"pods,omitempty"`
	ManifestRef string         `json:"manifest_ref,omitempty"`
	ExecutionID string         `json:"execution_id,omitempty"`

	Skills                    map[string]string    `json:"skills,omitempty"`
	TraceID                   string               `json:"trace_id"`
	Workflow                  string               `json:"workflow"`
	StepID                    string               `json:"step_id"`
	Team                      string               `json:"team"`
	Member                    string               `json:"member"`
	Agent                     string               `json:"agent"`
	DevPod                    string               `json:"dev_pod,omitempty"`
	Ping                      string               `json:"ping,omitempty"`
	ShutdownMarker            string               `json:"shutdown_marker,omitempty"`
	Messages                  []TeamTurnMessage    `json:"messages,omitempty"`
	Comms                     []TeamChannelSummary `json:"comms,omitempty"`
	TimeoutSeconds            int                  `json:"timeout_seconds,omitempty"`
	SkillScriptTimeoutSeconds int                  `json:"skill_script_timeout_seconds,omitempty"`
	PullEnabled               bool                 `json:"pull_enabled,omitempty"`
}

// turnOutcome is what the team loop reads from a finished turn: the reason when the member
// ended its work with report_blocked.
type turnOutcome struct {
	WorkspaceRef string `json:"workspace_ref,omitempty"`
	Blocked      string `json:"blocked,omitempty"`
	Warning      string `json:"warning,omitempty"`
}

// TeamPath names the blob prefix of a team step: "teams/", the run prefix without its
// leading "runs/", and the step ID.
func TeamPath(prefix, step string) string {
	return "teams/" + strings.TrimPrefix(prefix, "runs/") + "/" + step
}

// MemberName is the name of a team member: the last path segment of an agent reference
// without its version, or the workflow name without its version.
func MemberName(ref string) string {
	name := ref
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	if i := strings.IndexByte(name, '@'); i >= 0 {
		name = name[:i]
	}
	return name
}

// ChannelID joins the two member names in alphabetical order with "--".
func ChannelID(a, b string) string {
	if b < a {
		a, b = b, a
	}
	return a + "--" + b
}

// LeadChannelID is the channel in which the orchestrator posts the task and gate rejections
// to the lead.
func LeadChannelID(lead string) string {
	return lead + "--" + WorkflowSender
}

// TeamMembers returns the members of a team step: the lead agent first, then the other
// agents, then the workflows, and finally human when enabled. Descriptions are filled in when
// the team is opened.
func (s *Step) TeamMembers() []TeamMember {
	members := []TeamMember{{Name: MemberName(s.Agent), Kind: AgentMember, Ref: s.Agent}}
	for _, agent := range s.Agents {
		members = append(members, TeamMember{Name: MemberName(agent), Kind: AgentMember, Ref: agent})
	}
	for _, name := range s.Workflows {
		members = append(members, TeamMember{Name: MemberName(name), Kind: WorkflowMember, Ref: name})
	}
	if s.Human {
		members = append(members, TeamMember{Name: HumanMember, Kind: HumanMember, Ref: HumanMember, Description: "Human participant in the team conversation."})
	}
	return members
}

// TeamChannels returns the channels between the members of a team step. With no channels
// configured the lead has a channel to every other member.
func (s *Step) TeamChannels() []TeamChannel {
	specs := s.Channels
	if len(specs) == 0 {
		members := s.TeamMembers()
		specs = make([]ChannelSpec, 0, max(len(members)-1, 0))
		for _, m := range members[1:] {
			specs = append(specs, ChannelSpec{Members: []string{members[0].Name, m.Name}})
		}
	}
	channels := make([]TeamChannel, 0, len(specs))
	for _, spec := range specs {
		if len(spec.Members) < 2 {
			continue
		}
		var channel TeamChannel
		if spec.ID == "" && len(spec.Members) == 2 {
			a, b := spec.Members[0], spec.Members[1]
			if b < a {
				a, b = b, a
			}
			channel = TeamChannel{ID: ChannelID(a, b), Members: []string{a, b}}
		} else {
			channel = TeamChannel{ID: spec.ID, Members: append([]string(nil), spec.Members...)}
		}
		if len(spec.Senders) > 0 {
			channel.Senders = append([]string(nil), spec.Senders...)
			if len(channel.Members) == 2 && len(channel.Senders) == 1 {
				channel.From = channel.Senders[0]
			}
		}
		channels = append(channels, channel)
	}
	sort.Slice(channels, func(i, j int) bool { return channels[i].ID < channels[j].ID })
	return channels
}

// FinalSteps returns the IDs of the steps no other step depends on, in definition order.
func FinalSteps(d *Definition) []string {
	needed := map[string]bool{}
	for i := range d.Steps {
		for _, dep := range d.Steps[i].DependsOn {
			needed[dep] = true
		}
	}
	var final []string
	for i := range d.Steps {
		if id := d.Steps[i].ID; !needed[id] {
			final = append(final, id)
		}
	}
	return final
}

// dependents returns the step and every step that depends on it, directly or through others.
func dependents(d *Definition, step string) map[string]bool {
	set := map[string]bool{step: true}
	for changed := true; changed; {
		changed = false
		for i := range d.Steps {
			s := &d.Steps[i]
			if set[s.ID] {
				continue
			}
			for _, dep := range s.DependsOn {
				if set[dep] {
					set[s.ID], changed = true, true
					break
				}
			}
		}
	}
	return set
}

// nestedRun describes a workflow that runs as a child of a workflow step or for a team member.
// Name is the workflow reference, such as build@v2. Inputs is what its steps without
// dependencies receive.
type nestedRun struct {
	Sources   []RecordedSource `json:"sources,omitempty"`
	Inherited []WorkspacePod   `json:"inherited,omitempty"`
	TaskRef   string           `json:"task_ref,omitempty"`

	TraceID    string
	Name       string
	Prefix     string
	Run        string
	WorkflowID string
	// DevPod is the dev pod the nested run works in, nil when it has none.
	DevPod               *DevPod
	Intake               *IntakeInput
	Inputs               []Item
	Depth                int
	Scoped               bool `json:"scoped,omitempty"`
	ResolveAgentSettings bool
	Limits               OperationalLimits
}

// NestedResult is the result of a nested workflow: the artifacts of its steps and the
// items of its single final step, which are the output of the nesting step. Blocked holds
// the reason when an agent of the nested run ended its work with report_blocked.
type NestedResult struct {
	WorkspaceRef string            `json:"workspace_ref,omitempty"`
	Artifacts    map[string]string `json:"artifacts"`
	Blocked      string            `json:"blocked,omitempty"`
	Output       []Item            `json:"output"`
}

// startNested resolves the referenced workflow version against the stored configuration and
// runs it as a child workflow under the same trace. The child's steps store their artifacts under the
// run's prefix.
func startNested(ctx, ownCtx workflow.Context, run *nestedRun) workflow.Future {
	future, setter := workflow.NewFuture(ctx)
	workflow.Go(ctx, func(ctx workflow.Context) {
		limits, limitsErr := operationalLimitsForWorkflow(&run.Limits)
		if limitsErr != nil {
			setter.Set(nil, temporal.NewNonRetryableApplicationError(limitsErr.Error(), "InvalidOperationalLimits", nil))
			return
		}
		if run.Depth > limits.MaxDepth {
			setter.Set(nil, temporal.NewNonRetryableApplicationError(
				fmt.Sprintf("workflow %q is nested deeper than %d levels", run.Name, limits.MaxDepth), "NestingTooDeep", nil,
			))
			return
		}
		var resolved ResolveWorkflowResult
		if err := workflow.ExecuteActivity(ownCtx, ResolveWorkflowActivity, ResolveWorkflowRequest{Name: run.Name}).Get(ctx, &resolved); err != nil {
			setter.Set(nil, err)
			return
		}
		if _, err := workspaceBindings(&resolved.Definition, run.Inherited, nil); err != nil {
			setter.Set(nil, err)
			return
		}
		childCtx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
			WorkflowID: run.WorkflowID,
			TaskQueue:  TaskQueue,
			// A step that runs again waits until its cancelled earlier run has closed.
			WaitForCancellation: true,
			Memo:                map[string]any{"workflow": resolved.Definition.Name, "workflow_version": DefinitionVersion(&resolved.Definition), "trace_id": run.TraceID, "artifact_prefix": run.Prefix},
		})
		var child Result
		if err := workflow.ExecuteChildWorkflow(childCtx, WorkflowName, Input{
			TraceID:    run.TraceID,
			Definition: resolved.Definition,
			Inputs:     run.Inputs,
			Prefix:     run.Prefix,
			Depth:      run.Depth,
			Run:        run.Run,
			DevPod:     run.DevPod, Inherited: run.Inherited, TaskRef: run.TaskRef, Sources: run.Sources, Scoped: run.Scoped,
			Intake:               run.Intake,
			ResolveAgentSettings: run.ResolveAgentSettings,
			Limits:               run.Limits,
		}).Get(ctx, &child); err != nil {
			setter.Set(nil, err)
			return
		}
		if child.Blocked != "" {
			setter.Set(NestedResult{Artifacts: child.Artifacts, Blocked: child.Blocked}, nil)
			return
		}
		if len(child.Final) == 0 {
			setter.Set(nil, temporal.NewNonRetryableApplicationError(
				fmt.Sprintf("final step %q of workflow %q produced no artifact", resolved.Final, run.Name), "NoOutput", nil,
			))
			return
		}
		setter.Set(NestedResult{WorkspaceRef: child.WorkspaceRef, Artifacts: child.Artifacts, Output: child.Final}, nil)
	})
	return future
}

// Team runs the loop of one team step: it opens the team, then starts a turn for every
// member with unread messages until the lead has finished the team and no turn is running.
// Agent members take their turn in the agent service; a workflow member's turn runs the
// named workflow as a child run with the unread text as input and posts its output as reply.
func Team(ctx workflow.Context, in *TeamInput) (StepResult, error) {
	limits, err := operationalLimitsForWorkflow(&in.Limits)
	if err != nil {
		return StepResult{}, temporal.NewNonRetryableApplicationError(err.Error(), "InvalidOperationalLimits", nil)
	}
	ownCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		TaskQueue:           TaskQueue,
		StartToCloseTimeout: limits.ActivityTimeout,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: limits.ActivityMaxAttempts},
	})
	var stepCap time.Duration
	if in.Step.Timeout != "" {
		d, err := in.Step.StartToCloseWithLimits(&limits)
		if err != nil {
			return StepResult{}, temporal.NewNonRetryableApplicationError(err.Error(), "InvalidDefinition", nil)
		}
		stepCap = d
	}
	maxTurns := in.Step.MaxTurns
	if maxTurns <= 0 {
		maxTurns = limits.MaxTurns
	}
	members := map[string]TeamMember{}
	for _, m := range in.Step.TeamMembers() {
		members[m.Name] = m
	}
	lead := MemberName(in.Step.Agent)

	running := map[string]bool{}
	if err := workflow.SetQueryHandler(ctx, ActiveMembersQuery, func() ([]string, error) {
		return workflow.DeterministicKeys(running), nil
	}); err != nil {
		return StepResult{}, err
	}

	open := OpenTeamRequest{TraceID: in.TraceID, Team: in.Team, Step: in.Step, Inputs: in.Inputs, Run: in.Run, Rejection: in.Rejection}
	var opened OpenTeamResult
	if err := workflow.ExecuteActivity(ownCtx, OpenTeamActivity, open).Get(ctx, &opened); err != nil {
		return StepResult{}, err
	}

	ctx, cancelTurns := workflow.WithCancel(ctx)
	defer cancelTurns()
	selector := workflow.NewSelector(ctx)
	msgCh := workflow.GetSignalChannel(ctx, TeamMessageSignal)
	selector.AddReceive(msgCh, func(c workflow.ReceiveChannel, _ bool) {
		var sig any
		for c.ReceiveAsync(&sig) {
		}
	})
	coopShutdown := false
	coopWrapSent := false
	forceShutdown := false
	agentSettings := map[string]AgentExecutionSettings{}
	if in.ResolveAgentSettings {
		for _, m := range in.Step.TeamMembers() {
			if m.Kind != AgentMember {
				continue
			}
			if _, loaded := agentSettings[m.Ref]; !loaded {
				var settings AgentExecutionSettings
				if err := workflow.ExecuteActivity(ownCtx, ResolveAgentSettingsActivity, ResolveAgentSettingsRequest{Agent: m.Ref}).Get(ctx, &settings); err != nil {
					return StepResult{}, fmt.Errorf("team member %q failed to load agent %q: %w", m.Name, m.Ref, err)
				}
				agentSettings[m.Ref] = settings
			}
		}
	}
	pullMembers := map[string]bool{}
	duePing := map[string]bool{}
	pingTimers := map[string]workflow.CancelFunc{}
	pingSeq := map[string]uint64{}
	var cancelAllPings func()
	cancelPing := func(name string) {
		pingSeq[name]++
		if cancel, ok := pingTimers[name]; ok {
			cancel()
			delete(pingTimers, name)
		}
	}
	cancelAllPings = func() {
		for name := range pingTimers {
			cancelPing(name)
		}
	}
	shutdownCh := workflow.GetSignalChannel(ctx, ShutdownSignal)
	selector.AddReceive(shutdownCh, func(c workflow.ReceiveChannel, _ bool) {
		var sd ShutdownRequest
		c.Receive(ctx, &sd)
		mode := sd.Mode
		if mode == "" {
			mode = ShutdownCooperative
		}
		cancelAllPings()
		duePing = map[string]bool{}
		if mode == ShutdownForced {
			forceShutdown = true
			cancelTurns()
			return
		}
		coopShutdown = true
	})
	var schedulePing func(name string, settings AgentExecutionSettings)
	schedulePing = func(name string, settings AgentExecutionSettings) {
		if settings.PingIntervalSeconds <= 0 {
			return
		}
		cancelPing(name)
		pingSeq[name]++
		seq := pingSeq[name]
		tCtx, cancel := workflow.WithCancel(ctx)
		pingTimers[name] = cancel
		timer := workflow.NewTimer(tCtx, time.Duration(settings.PingIntervalSeconds)*time.Second)
		selector.AddFuture(timer, func(f workflow.Future) {
			if pingSeq[name] != seq {
				return
			}
			delete(pingTimers, name)
			if f.Get(tCtx, nil) != nil {
				return
			}
			duePing[name] = true
			if settings.PingMode == pingModeFixed {
				schedulePing(name, settings)
			}
		})
	}
	for _, m := range in.Step.TeamMembers() {
		if m.Kind != AgentMember {
			continue
		}
		settings := agentSettings[m.Ref]
		if settings.HasPullMessages() {
			pullMembers[m.Name] = true
		}
		if settings.PingIntervalSeconds > 0 {
			schedulePing(m.Name, settings)
		}
	}
	var workspaceRefs []string
	runs := map[string]int{}
	turns := 0
	nudges := 0
	var failure error
	blocked := ""
	lastWarning := ""
	pod := ""
	if in.DevPod != nil {
		pod = in.DevPod.ID
	}
	grants := map[string][]WorkspacePod{}
	refs := map[string]string{}
	if in.Scoped {
		for _, m := range in.Step.TeamMembers() {
			if m.Kind != AgentMember {
				continue
			}
			settings := agentSettings[m.Ref]
			grants[m.Name] = in.memberPods(m.Name, CanMutate(settings.Tools, settings.Skills))
			ref := fmt.Sprintf("%s.workspace-%d-%s", in.Artifact, in.Generation, m.Name)
			refs[m.Name] = ref
			manifest := WorkspaceManifest{SchemaVersion: 1, Creator: "orchestrator", TraceID: in.TraceID, Execution: in.ExecutionID, Step: in.Step.ID, Member: m.Name, Generation: in.Generation, Pods: grants[m.Name]}
			if err := recordScope(ownCtx, ref, &manifest, in.TaskRef, in.Inputs); err != nil {
				return StepResult{}, err
			}
		}
	}
	for {
		if forceShutdown {
			cancelAllPings()
			return StepResult{}, workflow.ErrCanceled
		}
		var state TeamStateResult
		if err := workflow.ExecuteActivity(ownCtx, TeamStateActivity, TeamStateRequest{Team: in.Team, PullMembers: pullMembers}).Get(ctx, &state); err != nil {
			cancelAllPings()
			return StepResult{}, err
		}
		switch {
		case state.Finished || (coopShutdown && coopWrapSent && len(running) == 0):
			cancelAllPings()
			if len(running) == 0 {
				var out StepResult
				write := WriteTeamOutputRequest{TraceID: in.TraceID, Step: in.Step.ID, Team: in.Team, Artifact: in.Artifact, Cooperative: coopShutdown}
				err := workflow.ExecuteActivity(ownCtx, WriteTeamOutputActivity, write).Get(ctx, &out)
				sort.Strings(workspaceRefs)
				out.WorkspaceRefs = workspaceRefs
				return out, err
			}
		case coopShutdown:
			if len(running) == 0 && !coopWrapSent {
				coopWrapSent = true
				member, known := members[lead]
				if known && member.Kind == AgentMember {
					turns++
					running[lead] = true
					settings := agentSettings[member.Ref]
					memberTimeout := limits.TurnTimeout
					reqTimeout := settings.TimeoutSeconds
					if in.ResolveAgentSettings && settings.TimeoutSeconds > 0 {
						memberTimeout = time.Duration(settings.TimeoutSeconds)*time.Second + limits.ActivityTimeoutBuffer
					}
					if stepCap > 0 && stepCap < memberTimeout {
						memberTimeout = stepCap
						if secs := int(stepCap / time.Second); secs > 0 && (reqTimeout <= 0 || secs < reqTimeout) {
							reqTimeout = secs
						}
					}
					memberCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
						TaskQueue:           AgentService,
						StartToCloseTimeout: memberTimeout,
						HeartbeatTimeout:    limits.HeartbeatTimeout,
						RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: limits.TeamTurnMaxAttempts},
					})
					turn := startAgentTurn(ctx, ownCtx, memberCtx, &PrepareTeamTurnRequest{
						TraceID: in.TraceID, Workflow: in.Workflow, StepID: in.Step.ID, Team: in.Team, Member: lead, Agent: member.Ref, Pods: grants[lead], ManifestRef: refs[lead], ExecutionID: in.ExecutionID,
						Skills: settings.Skills, DevPod: pod, TimeoutSeconds: reqTimeout,
						SkillScriptTimeoutSeconds: settings.SkillScriptTimeoutSeconds,
						PullEnabled:               settings.HasPullMessages(),
						Ping:                      "Cooperative shutdown requested: wrap up work cleanly and call finish_team (or summarize your final status).",
						ShutdownMarker:            RunPrefix(in.TraceID) + "/shutdown.json",
					})
					selector.AddFuture(turn, func(f workflow.Future) {
						delete(running, lead)
						var out turnOutcome
						if err := f.Get(ctx, &out); err != nil && failure == nil {
							failure = fmt.Errorf("turn of team member %q failed: %w", lead, err)
						}
						if out.Blocked != "" && blocked == "" {
							blocked = out.Blocked
						}
					})
				} else {
					var out StepResult
					write := WriteTeamOutputRequest{TraceID: in.TraceID, Step: in.Step.ID, Team: in.Team, Artifact: in.Artifact, Cooperative: true}
					err := workflow.ExecuteActivity(ownCtx, WriteTeamOutputActivity, write).Get(ctx, &out)
					sort.Strings(workspaceRefs)
					out.WorkspaceRefs = workspaceRefs
					return out, err
				}
			}
		default:
			toRun := append([]string(nil), state.Unread...)
			seenRun := make(map[string]bool, len(toRun))
			for _, name := range toRun {
				seenRun[name] = true
			}
			for name, due := range duePing {
				if due && !seenRun[name] {
					toRun = append(toRun, name)
					seenRun[name] = true
				}
			}
			sort.Strings(toRun)
			for _, name := range toRun {
				member, known := members[name]
				if !known || member.Kind == HumanMember || running[name] {
					continue
				}
				if turns >= maxTurns {
					cancelAllPings()
					return StepResult{}, temporal.NewNonRetryableApplicationError(fmt.Sprintf(
						"team %q used its budget of %d turns without the lead agent %q finishing the team",
						in.Step.ID, maxTurns, lead,
					), "TeamTurnBudget", nil)
				}
				turns++
				running[name] = true
				var turn workflow.Future
				if member.Kind == WorkflowMember {
					runs[name]++
					turn = startMemberRun(ctx, ownCtx, in, member, opened.Round, runs[name])
				} else {
					settings := agentSettings[member.Ref]
					pingText := ""
					if duePing[name] {
						pingText = strings.TrimSpace(settings.PingPrompt)
						if pingText == "" {
							pingText = "Scheduled ping check-in."
						}
						delete(duePing, name)
					}
					if settings.PingIntervalSeconds > 0 && settings.PingMode != pingModeFixed {
						cancelPing(name)
					}
					memberTimeout := limits.TurnTimeout
					reqTimeout := settings.TimeoutSeconds
					if in.ResolveAgentSettings {
						if settings.TimeoutSeconds <= 0 {
							cancelAllPings()
							return StepResult{}, temporal.NewNonRetryableApplicationError(
								fmt.Sprintf("team member %q failed: agent %q has no positive timeout_seconds", name, member.Ref), "InvalidAgent", nil,
							)
						}
						memberTimeout = time.Duration(settings.TimeoutSeconds)*time.Second + limits.ActivityTimeoutBuffer
					}
					if stepCap > 0 && stepCap < memberTimeout {
						memberTimeout = stepCap
						if secs := int(stepCap / time.Second); secs > 0 && (reqTimeout <= 0 || secs < reqTimeout) {
							reqTimeout = secs
						}
					}
					memberCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
						TaskQueue:           AgentService,
						StartToCloseTimeout: memberTimeout,
						HeartbeatTimeout:    limits.HeartbeatTimeout,
						RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: limits.TeamTurnMaxAttempts},
					})
					turn = startAgentTurn(ctx, ownCtx, memberCtx, &PrepareTeamTurnRequest{
						TraceID: in.TraceID, Workflow: in.Workflow, StepID: in.Step.ID, Team: in.Team, Member: name, Agent: member.Ref, Pods: grants[name], ManifestRef: refs[name], ExecutionID: in.ExecutionID,
						Skills: settings.Skills, DevPod: pod, TimeoutSeconds: reqTimeout,
						SkillScriptTimeoutSeconds: settings.SkillScriptTimeoutSeconds,
						PullEnabled:               settings.HasPullMessages(),
						Ping:                      pingText,
						ShutdownMarker:            RunPrefix(in.TraceID) + "/shutdown.json",
					})
				}
				selector.AddFuture(turn, func(f workflow.Future) {
					delete(running, name)
					var out turnOutcome
					if err := f.Get(ctx, &out); err != nil && failure == nil {
						failure = fmt.Errorf("turn of team member %q failed: %w", name, err)
					}
					if out.Blocked != "" && blocked == "" {
						blocked = out.Blocked
					}
					if out.Warning != "" {
						lastWarning = fmt.Sprintf("member %q (%s): %s", name, member.Ref, out.Warning)
					}
					if out.WorkspaceRef != "" {
						workspaceRefs = append(workspaceRefs, out.WorkspaceRef)
					}
					if member.Kind == AgentMember && !coopShutdown {
						settings := agentSettings[member.Ref]
						if settings.PingIntervalSeconds > 0 && settings.PingMode != pingModeFixed {
							schedulePing(name, settings)
						}
					}
				})
			}
			if state.HumanWaiting {
				nudges = 0
			} else if len(running) == 0 && len(pingTimers) == 0 && len(duePing) == 0 {
				// Nobody is working and no ping timer/human wait is active: nudge lead up to limit.
				if nudges < limits.MaxNudges {
					nudges++
					nudge := PostTeamMessageRequest{TraceID: in.TraceID, Team: in.Team, Channel: LeadChannelID(lead), From: WorkflowSender, Text: NudgeText, Repeat: true}
					if err := workflow.ExecuteActivity(ownCtx, PostTeamMessageActivity, nudge).Get(ctx, nil); err != nil {
						cancelAllPings()
						return StepResult{}, err
					}
					continue
				}
				cancelAllPings()
				msg := fmt.Sprintf(
					"team %q stalled: no member has unread messages and the lead agent %q has not finished the team after %d nudges",
					in.Step.ID, lead, nudges,
				)
				if lastWarning != "" {
					msg += fmt.Sprintf("; last turn warning: %s", lastWarning)
				}
				return StepResult{}, temporal.NewNonRetryableApplicationError(msg, "TeamStalled", nil)
			}
		}
		selector.Select(ctx)
		if forceShutdown {
			cancelAllPings()
			return StepResult{}, workflow.ErrCanceled
		}
		if failure != nil {
			cancelAllPings()
			return StepResult{}, failure
		}
		// A member that reported itself blocked ends the team; the other turns are abandoned.
		if blocked != "" {
			cancelAllPings()
			return StepResult{Blocked: blocked}, nil
		}
	}
}

func startAgentTurn(ctx, ownCtx, memberCtx workflow.Context, prepReq *PrepareTeamTurnRequest) workflow.Future {
	req := *prepReq
	future, setter := workflow.NewFuture(ctx)
	workflow.Go(ctx, func(ctx workflow.Context) {
		var prepared PrepareTeamTurnResult
		if err := workflow.ExecuteActivity(ownCtx, PrepareTeamTurnActivity, req).Get(ctx, &prepared); err != nil {
			setter.Set(nil, err)
			return
		}
		if !prepared.HasWork {
			setter.Set(turnOutcome{}, nil)
			return
		}
		var out turnOutcome
		err := workflow.ExecuteActivity(memberCtx, TeamTurnActivity, prepared.Request).Get(ctx, &out)
		setter.Set(out, err)
	})
	return future
}

// startMemberRun takes the unread messages of one channel of a workflow member, runs the
// member's workflow with their text as input, and posts the output as the member's reply.
func startMemberRun(ctx, ownCtx workflow.Context, in *TeamInput, member TeamMember, round, n int) workflow.Future {
	future, setter := workflow.NewFuture(ctx)
	workflow.Go(ctx, func(ctx workflow.Context) {
		// The team step's own artifact is the object <prefix>/<step>, so the runs of its
		// workflow members live beside it under <prefix>/<step>.<member>.r<round>.<n>; the round
		// keeps the runs of a later round from replacing those of an earlier one.
		prefix := fmt.Sprintf("%s.%s.r%d.%d", in.Artifact, member.Name, round, n)
		var task TeamTaskResult
		take := TeamTaskRequest{TraceID: in.TraceID, Team: in.Team, Member: member.Name, Artifact: ArtifactID(prefix, InputSource)}
		if err := workflow.ExecuteActivity(ownCtx, TeamTaskActivity, take).Get(ctx, &task); err != nil {
			setter.Set(nil, err)
			return
		}
		if task.Channel == "" {
			setter.Set(turnOutcome{}, nil)
			return
		}
		var nested NestedResult
		if err := startNested(ctx, ownCtx, &nestedRun{
			TraceID: in.TraceID, Name: member.Ref, Prefix: prefix, Depth: in.Depth + 1,
			Inputs:     []Item{{Source: InputSource, Artifact: task.Artifact, Round: 1}},
			WorkflowID: fmt.Sprintf("%s/%s.r%d.%d", workflow.GetInfo(ctx).WorkflowExecution.ID, member.Name, round, n),
			Run:        fmt.Sprintf("%s/r%d.%d", in.Run, round, n),
			DevPod:     in.DevPod, Inherited: in.memberPods(member.Name, true), TaskRef: in.TaskRef, Sources: in.Sources, Scoped: in.Scoped,
			Intake:               in.Intake,
			ResolveAgentSettings: in.ResolveAgentSettings,
			Limits:               in.Limits,
		}).Get(ctx, &nested); err != nil {
			setter.Set(nil, err)
			return
		}
		if nested.Blocked != "" {
			setter.Set(turnOutcome{Blocked: nested.Blocked}, nil)
			return
		}
		reply := PostTeamMessageRequest{
			TraceID: in.TraceID, Team: in.Team, Channel: task.Channel, From: member.Name,
			Member: member.Name, Ref: member.Ref, Read: task.Seq,
		}
		for _, item := range nested.Output {
			reply.Artifacts = append(reply.Artifacts, item.Artifact)
		}
		setter.Set(turnOutcome{WorkspaceRef: nested.WorkspaceRef}, workflow.ExecuteActivity(ownCtx, PostTeamMessageActivity, reply).Get(ctx, nil))
	})
	return future
}

// teamCreator is recorded as the creator of the team blobs the orchestrator writes.
const teamCreator = "orchestrator"

// ResolveWorkflowRequest names a configured workflow by reference, such as build@v2. A bare
// name means the newest version.
type ResolveWorkflowRequest struct {
	Name string `json:"name"`
}

// ResolveWorkflowResult is the configured workflow and its single final step.
type ResolveWorkflowResult struct {
	Final      string     `json:"final"`
	Definition Definition `json:"definition"`
}

// ResolveWorkflow returns the referenced workflow version for a workflow step or a workflow
// team member. The workflow needs exactly one final step, whose artifact is the output.
func (a *Activities) ResolveWorkflow(_ context.Context, req ResolveWorkflowRequest) (ResolveWorkflowResult, error) {
	definitions, err := a.LoadDefinitions()
	if err != nil {
		return ResolveWorkflowResult{}, err
	}
	d, ok := FindDefinition(definitions, req.Name)
	if !ok {
		return ResolveWorkflowResult{}, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("workflow %q is not a configured workflow", req.Name), "UnknownWorkflow", nil,
		)
	}
	final := FinalSteps(&d)
	if len(final) != 1 {
		return ResolveWorkflowResult{}, temporal.NewNonRetryableApplicationError(fmt.Sprintf(
			"nested workflow %q needs exactly one final step, but has %d (%s)", d.Name, len(final), strings.Join(final, ", "),
		),
			"InvalidNestedWorkflow", nil)
	}
	return ResolveWorkflowResult{Definition: d, Final: final[0]}, nil
}

// OpenTeamRequest names the team of a team step, the artifacts it starts with, and, when
// the team runs again, the gate rejection it has to incorporate.
type OpenTeamRequest struct {
	TraceID   string         `json:"trace_id"`
	Team      string         `json:"team"`
	Inputs    []Item         `json:"inputs"`
	Run       string         `json:"run,omitempty"`
	Rejection *TeamRejection `json:"rejection,omitempty"`
	Step      Step           `json:"step"`
}

// OpenTeamResult tells which run of the team this is: 1 for the first, growing with every
// time the team step runs again.
type OpenTeamResult struct {
	Round int `json:"round"`
}

// OpenTeam writes the input files, the task message to the lead in the workflow's queue, and
// last team.json, whose presence marks the team as opened. When the team exists and the
// request carries another run marker than team.json, the team step runs again: OpenTeam
// refreshes the input files, posts the gate rejection or the changed inputs to the lead,
// and removes finished.json, so the team works again. With the same marker it is a retry
// and changes nothing.
func (a *Activities) teamComms() (TeamComms, error) {
	if a.Comms == nil {
		return nil, temporal.NewNonRetryableApplicationError("team comms is not configured", "TeamCommsNotConfigured", nil)
	}
	return a.Comms, nil
}

// OpenTeam prepares a team's workspace files, JetStream channels, and initial task message.
func (a *Activities) OpenTeam(ctx context.Context, req *OpenTeamRequest) (OpenTeamResult, error) {
	comms, err := a.teamComms()
	if err != nil {
		return OpenTeamResult{}, err
	}
	meta := Meta{Creator: teamCreator, TraceID: req.TraceID}
	lead := MemberName(req.Step.Agent)
	leadChannel := TeamChannel{ID: LeadChannelID(lead), Members: []string{lead, WorkflowSender}}
	var manifest TeamManifest
	exists, err := a.getJSON(ctx, req.Team+"/team.json", &manifest)
	if err != nil {
		return OpenTeamResult{}, err
	}
	if exists && manifest.Run == req.Run {
		if ensureErr := comms.EnsureTeam(ctx, req.TraceID, req.Team, manifest.Channels); ensureErr != nil {
			return OpenTeamResult{}, ensureErr
		}
		return OpenTeamResult{Round: max(manifest.Round, 1)}, nil
	}

	var inputs strings.Builder
	for i, item := range req.Inputs {
		data, readErr := a.Store.Get(ctx, item.Artifact)
		if readErr != nil {
			return OpenTeamResult{}, fmt.Errorf("reading artifact %q: %w", item.Artifact, readErr)
		}
		name := inputFile(req.Inputs, i, data)
		id := req.Team + "/files/" + name
		if err = a.Store.Put(ctx, id, data, meta); err != nil {
			return OpenTeamResult{}, fmt.Errorf("writing team file %q: %w", id, err)
		}
		fmt.Fprintf(&inputs, "\n--- workspace file %s ---\n%s\n", name, strings.TrimSpace(string(data)))
	}

	if exists {
		if ensureErr := comms.EnsureTeam(ctx, req.TraceID, req.Team, manifest.Channels); ensureErr != nil {
			return OpenTeamResult{}, ensureErr
		}
		round := max(manifest.Round, 1) + 1
		var text string
		if req.Rejection != nil {
			// Markdown with blank lines between the parts, so the chat view keeps them apart.
			text = fmt.Sprintf("Review round %d: the review gate %q rejected the team's result.\n\n**Rejected by:** %s\n\n**Reason:**\n\n%s\n\n"+
				"Incorporate this with your team, then finish the team again.",
				req.Rejection.Round, titleCase(req.Rejection.Gate), req.Rejection.DecidedBy, strings.TrimSpace(req.Rejection.Reason))
		} else {
			text = fmt.Sprintf("Run %d: the inputs of your team changed because earlier work was revised after a review. "+
				"The current inputs follow and replace the workspace input files. Revise the result with your team, "+
				"then finish the team again.\n%s", round, inputs.String())
		}
		if msgErr := a.postMessage(ctx, req.TraceID, req.Team, &leadChannel, WorkflowSender, text, false, 0); msgErr != nil {
			return OpenTeamResult{}, msgErr
		}
		remover, ok := a.Store.(interface {
			Delete(ctx context.Context, id string) error
		})
		if !ok {
			return OpenTeamResult{}, temporal.NewNonRetryableApplicationError("the artifact store cannot delete objects", "StoreCannotDelete", nil)
		}
		if err = remover.Delete(ctx, req.Team+"/finished.json"); err != nil && !errors.Is(err, ErrNotFound) {
			return OpenTeamResult{}, fmt.Errorf("removing %s/finished.json: %w", req.Team, err)
		}
		manifest.Run, manifest.Round = req.Run, round
		return OpenTeamResult{Round: round}, a.putJSON(ctx, req.Team+"/team.json", manifest, meta)
	}

	task := "This is the task for your team. Work on it with your team and finish the team when the result is ready.\n" + inputs.String()
	var definitions []Definition
	if a.LoadDefinitions != nil {
		if definitions, err = a.LoadDefinitions(); err != nil {
			return OpenTeamResult{}, err
		}
	}
	members := req.Step.TeamMembers()
	for i, m := range members {
		switch {
		case m.Kind == WorkflowMember:
			if d, ok := FindDefinition(definitions, m.Ref); ok {
				members[i].Description = d.Description
			}
		case m.Kind == HumanMember:
		case a.DescribeAgent != nil:
			members[i].Description = a.DescribeAgent(ctx, m.Ref)
		}
	}
	channels := append(req.Step.TeamChannels(), leadChannel)
	if ensureErr := comms.EnsureTeam(ctx, req.TraceID, req.Team, channels); ensureErr != nil {
		return OpenTeamResult{}, ensureErr
	}
	initialChannel := leadChannel
	if req.Step.EntryChannel != "" {
		for _, ch := range channels {
			if ch.ID == req.Step.EntryChannel {
				initialChannel = ch
				break
			}
		}
	}
	if postErr := a.postMessage(ctx, req.TraceID, req.Team, &initialChannel, WorkflowSender, task, false, 0); postErr != nil {
		return OpenTeamResult{}, postErr
	}
	manifest = TeamManifest{
		Lead: lead, Members: members, Human: req.Step.Human, EntryChannel: req.Step.EntryChannel,
		Channels: channels, TraceID: req.TraceID, StepID: req.Step.ID, Run: req.Run, Round: 1,
	}
	return OpenTeamResult{Round: 1}, a.putJSON(ctx, req.Team+"/team.json", manifest, meta)
}

// TeamStateRequest names a team and which agent members manage their own pulls via pull_messages.
type TeamStateRequest struct {
	PullMembers map[string]bool `json:"pull_members,omitempty"`
	Team        string          `json:"team"`
}

// TeamStateResult lists the members with unread messages, whether a human reply is pending,
// and whether the lead has finished the team.
type TeamStateResult struct {
	Unread       []string `json:"unread"`
	HumanWaiting bool     `json:"human_waiting,omitempty"`
	Finished     bool     `json:"finished"`
}

// TeamState checks pending channel messages per member and whether finished.json has been written.
func (a *Activities) TeamState(ctx context.Context, req TeamStateRequest) (TeamStateResult, error) {
	res := TeamStateResult{Unread: []string{}}
	comms, err := a.teamComms()
	if err != nil {
		return res, err
	}
	var manifest TeamManifest
	if _, jsonErr := a.getJSON(ctx, req.Team+"/team.json", &manifest); jsonErr != nil {
		return res, jsonErr
	}
	found, err := a.getJSON(ctx, req.Team+"/finished.json", &TeamFinished{})
	if err != nil {
		return res, err
	}
	res.Finished = found
	for _, m := range manifest.Members {
		summaries, pendErr := comms.ChannelPending(ctx, manifest.TraceID, req.Team, m.Name, manifest.Channels)
		if pendErr != nil {
			return res, pendErr
		}
		if m.Kind == HumanMember {
			if len(summaries) > 0 {
				res.HumanWaiting = true
				continue
			}
			// Keep waiting patiently if another member sent the last message on a human channel.
			for _, ch := range manifest.Channels {
				if !contains(ch.Members, HumanMember) {
					continue
				}
				msgs, _, listErr := comms.ListMessages(ctx, manifest.TraceID, req.Team, ch.ID, 0, 0)
				if listErr != nil {
					return res, listErr
				}
				if n := len(msgs); n > 0 && msgs[n-1].From != HumanMember {
					res.HumanWaiting = true
					break
				}
			}
			continue
		}
		if len(summaries) == 0 {
			continue
		}
		if m.Kind == AgentMember && req.PullMembers[m.Name] {
			notified, notErr := comms.NotifiedSeqs(ctx, manifest.TraceID, req.Team, m.Name)
			if notErr != nil {
				return res, notErr
			}
			hasNew := false
			for _, s := range summaries {
				if s.LatestSeq > notified[s.Channel] {
					hasNew = true
					break
				}
			}
			if !hasNew {
				continue
			}
		}
		res.Unread = append(res.Unread, m.Name)
	}
	sort.Strings(res.Unread)
	return res, nil
}

// PrepareTeamTurnRequest constructs the prompt inputs for one agent member turn.
type PrepareTeamTurnRequest struct {
	Skills                    map[string]string `json:"skills,omitempty"`
	ManifestRef               string            `json:"manifest_ref,omitempty"`
	ExecutionID               string            `json:"execution_id,omitempty"`
	TraceID                   string            `json:"trace_id"`
	Workflow                  string            `json:"workflow"`
	StepID                    string            `json:"step_id"`
	Team                      string            `json:"team"`
	Member                    string            `json:"member"`
	Agent                     string            `json:"agent"`
	DevPod                    string            `json:"dev_pod,omitempty"`
	Ping                      string            `json:"ping,omitempty"`
	ShutdownMarker            string            `json:"shutdown_marker,omitempty"`
	Pods                      []WorkspacePod    `json:"pods,omitempty"`
	TimeoutSeconds            int               `json:"timeout_seconds,omitempty"`
	SkillScriptTimeoutSeconds int               `json:"skill_script_timeout_seconds,omitempty"`
	PullEnabled               bool              `json:"pull_enabled,omitempty"`
}

// PrepareTeamTurnResult holds the hydrated TeamTurnRequest and reports whether there is work.
type PrepareTeamTurnResult struct {
	Request TeamTurnRequest `json:"request"`
	HasWork bool            `json:"has_work"`
}

// PrepareTeamTurn either auto-pulls unread messages (legacy/non-pull agents) or records
// notified_seq and passes compact channel summaries (pull_messages agents).
func (a *Activities) PrepareTeamTurn(ctx context.Context, req *PrepareTeamTurnRequest) (PrepareTeamTurnResult, error) {
	comms, err := a.teamComms()
	if err != nil {
		return PrepareTeamTurnResult{}, err
	}
	var manifest TeamManifest
	if _, jsonErr := a.getJSON(ctx, req.Team+"/team.json", &manifest); jsonErr != nil {
		return PrepareTeamTurnResult{}, jsonErr
	}
	turnReq := TeamTurnRequest{
		TraceID: req.TraceID, Workflow: req.Workflow, StepID: req.StepID, Team: req.Team, Member: req.Member, Agent: req.Agent,
		Skills: req.Skills, DevPod: req.DevPod, Pods: req.Pods, ManifestRef: req.ManifestRef, ExecutionID: req.ExecutionID, TimeoutSeconds: req.TimeoutSeconds,
		SkillScriptTimeoutSeconds: req.SkillScriptTimeoutSeconds,
		PullEnabled:               req.PullEnabled,
		Ping:                      req.Ping,
		ShutdownMarker:            req.ShutdownMarker,
	}
	var memberChannels []TeamChannel
	for _, ch := range manifest.Channels {
		if contains(ch.Members, req.Member) {
			memberChannels = append(memberChannels, ch)
		}
	}
	summaries, err := comms.ChannelPending(ctx, req.TraceID, req.Team, req.Member, memberChannels)
	if err != nil {
		return PrepareTeamTurnResult{}, err
	}
	if req.PullEnabled {
		turnReq.Comms = summaries
		seqs := make(map[string]uint64, len(summaries))
		for _, s := range summaries {
			seqs[s.Channel] = s.LatestSeq
		}
		if markErr := comms.MarkNotified(ctx, req.TraceID, req.Team, req.Member, seqs); markErr != nil {
			return PrepareTeamTurnResult{}, markErr
		}
		return PrepareTeamTurnResult{HasWork: len(summaries) > 0 || req.Ping != "", Request: turnReq}, nil
	}
	var msgs []TeamTurnMessage
	for _, ch := range memberChannels {
		pulled, _, pullErr := comms.Pull(ctx, req.TraceID, req.Team, req.Member, ch.ID, 0)
		if pullErr != nil {
			return PrepareTeamTurnResult{}, pullErr
		}
		for _, m := range pulled {
			msgs = append(msgs, TeamTurnMessage{Seq: m.Seq, Channel: ch.ID, From: m.From, Text: m.Text, Sent: m.Sent})
		}
	}
	sort.SliceStable(msgs, func(i, j int) bool {
		if msgs[i].Sent != msgs[j].Sent {
			return msgs[i].Sent < msgs[j].Sent
		}
		return msgs[i].Seq < msgs[j].Seq
	})
	turnReq.Messages = msgs
	return PrepareTeamTurnResult{HasWork: len(msgs) > 0 || req.Ping != "", Request: turnReq}, nil
}

// TeamTaskRequest asks for the next task of a workflow member; its text is stored as Artifact.
type TeamTaskRequest struct {
	TraceID  string `json:"trace_id"`
	Team     string `json:"team"`
	Member   string `json:"member"`
	Artifact string `json:"artifact"`
}

// TeamTaskResult names the channel the task came from and the seq of its last message.
// Channel is empty when the member has no unread messages.
type TeamTaskResult struct {
	Channel  string `json:"channel"`
	Artifact string `json:"artifact"`
	Seq      uint64 `json:"seq"`
}

// TeamTask stores the unread messages of the first channel of a workflow member that has
// any as the input artifact of the member's next run.
func (a *Activities) TeamTask(ctx context.Context, req TeamTaskRequest) (TeamTaskResult, error) {
	comms, err := a.teamComms()
	if err != nil {
		return TeamTaskResult{}, err
	}
	var manifest TeamManifest
	if _, err := a.getJSON(ctx, req.Team+"/team.json", &manifest); err != nil {
		return TeamTaskResult{}, err
	}
	for _, c := range manifest.Channels {
		if !contains(c.Members, req.Member) {
			continue
		}
		pulledSeq, _, curErr := comms.ConsumerCursor(ctx, req.TraceID, req.Team, req.Member, c.ID)
		if curErr != nil {
			return TeamTaskResult{}, curErr
		}
		allMsgs, _, listErr := comms.ListMessages(ctx, req.TraceID, req.Team, c.ID, pulledSeq, 0)
		if listErr != nil {
			return TeamTaskResult{}, listErr
		}
		var texts []string
		var lastSeq uint64
		for _, m := range allMsgs {
			if m.From != req.Member {
				texts = append(texts, m.Text)
			}
			if m.Seq > lastSeq {
				lastSeq = m.Seq
			}
		}
		if len(texts) == 0 {
			continue
		}
		data := []byte(strings.Join(texts, "\n\n"))
		if err := a.Store.Put(ctx, req.Artifact, data, Meta{Creator: teamCreator, TraceID: req.TraceID}); err != nil {
			return TeamTaskResult{}, fmt.Errorf("writing artifact %q: %w", req.Artifact, err)
		}
		return TeamTaskResult{Channel: c.ID, Seq: lastSeq, Artifact: req.Artifact}, nil
	}
	return TeamTaskResult{}, nil
}

// PostTeamMessageRequest posts Text, or the content of Artifacts with a blank line between
// them, into a channel. With Member set it then advances that workflow member's ack cursor
// of the channel to Read.
type PostTeamMessageRequest struct {
	TraceID   string   `json:"trace_id"`
	Team      string   `json:"team"`
	Channel   string   `json:"channel"`
	From      string   `json:"from"`
	Text      string   `json:"text,omitempty"`
	Member    string   `json:"member,omitempty"`
	Ref       string   `json:"ref,omitempty"`
	Artifacts []string `json:"artifacts,omitempty"`
	Read      uint64   `json:"read,omitempty"`
	// Repeat posts the message even when it equals the channel's last one.
	Repeat bool `json:"repeat,omitempty"`
}

// PostTeamMessage publishes a message on behalf of "workflow" or a workflow member.
func (a *Activities) PostTeamMessage(ctx context.Context, req *PostTeamMessageRequest) error {
	comms, err := a.teamComms()
	if err != nil {
		return err
	}
	text := req.Text
	if len(req.Artifacts) > 0 {
		parts := make([]string, 0, len(req.Artifacts))
		for _, id := range req.Artifacts {
			data, getErr := a.Store.Get(ctx, id)
			if getErr != nil {
				return fmt.Errorf("reading artifact %q: %w", id, getErr)
			}
			parts = append(parts, string(data))
		}
		text = strings.Join(parts, "\n\n")
	}
	var manifest TeamManifest
	if _, err := a.getJSON(ctx, req.Team+"/team.json", &manifest); err != nil {
		return err
	}
	var channel TeamChannel
	for _, c := range manifest.Channels {
		if c.ID == req.Channel && contains(c.Members, req.From) {
			channel = c
		}
	}
	owned := req.From == WorkflowSender
	for _, m := range manifest.Members {
		owned = owned || (m.Name == req.From && m.Kind == WorkflowMember)
	}
	if channel.ID == "" || !owned {
		return temporal.NewNonRetryableApplicationError(fmt.Sprintf(
			"the orchestrator does not write the queue of %q in channel %q of team %q", req.From, req.Channel, req.Team,
		), "InvalidTeamMessage", nil)
	}
	// On a one-way channel towards a workflow member, the member's output is not sent back.
	if channel.sends(req.From) {
		if postErr := a.postMessage(ctx, req.TraceID, req.Team, &channel, req.From, text, req.Repeat, req.Read); postErr != nil {
			return postErr
		}
	}
	if req.Member == "" {
		return nil
	}
	if _, ackErr := comms.Ack(ctx, req.TraceID, req.Team, req.Member, req.Channel, req.Read); ackErr != nil {
		return ackErr
	}
	return nil
}

// WriteTeamOutputRequest names the finished team and the artifact of its step.
type WriteTeamOutputRequest struct {
	TraceID     string `json:"trace_id"`
	Step        string `json:"step"`
	Team        string `json:"team"`
	Artifact    string `json:"artifact"`
	Cooperative bool   `json:"cooperative,omitempty"`
}

// WriteTeamOutput stores the team step's output artifact and snapshots all channel transcripts to Blobstore.
func (a *Activities) WriteTeamOutput(ctx context.Context, req WriteTeamOutputRequest) (StepResult, error) {
	var finished TeamFinished
	found, err := a.getJSON(ctx, req.Team+"/finished.json", &finished)
	if err != nil {
		return StepResult{}, err
	}
	if !found {
		if !req.Cooperative {
			return StepResult{}, temporal.NewNonRetryableApplicationError(
				fmt.Sprintf("team %q has no finished.json", req.Team), "TeamNotFinished", nil,
			)
		}
		finished = TeamFinished{Summary: "Team stopped cooperatively."}
	}
	if comms, commsErr := a.teamComms(); commsErr == nil {
		var manifest TeamManifest
		if ok, manifestErr := a.getJSON(ctx, req.Team+"/team.json", &manifest); manifestErr == nil && ok {
			meta := Meta{Creator: teamCreator, TraceID: req.TraceID}
			for _, ch := range manifest.Channels {
				msgs, _, listErr := comms.ListMessages(ctx, req.TraceID, req.Team, ch.ID, 0, 0)
				if listErr != nil {
					return StepResult{}, listErr
				}
				snapshot := struct {
					Channel  string             `json:"channel"`
					Members  []string           `json:"members"`
					Messages []TeamCommsMessage `json:"messages"`
				}{Channel: ch.ID, Members: ch.Members, Messages: msgs}
				if putErr := a.putJSON(ctx, req.Team+"/channels/"+ch.ID+".json", snapshot, meta); putErr != nil {
					return StepResult{}, putErr
				}
			}
		}
	}
	out := TeamOutput{Summary: finished.Summary, Team: req.Team, Files: []TeamOutputFile{}}
	for _, name := range finished.Files {
		out.Files = append(out.Files, TeamOutputFile{Name: name, Artifact: req.Team + "/files/" + name})
	}
	err = a.putJSON(ctx, req.Artifact, out, Meta{Creator: teamCreator, TraceID: req.TraceID})
	if err != nil {
		return StepResult{}, err
	}
	return StepResult{Artifact: req.Artifact}, nil
}

// postMessage publishes one message to the channel via TeamComms.
func (a *Activities) postMessage(ctx context.Context, traceID, team string, channel *TeamChannel, from, text string, repeat bool, afterSeq uint64) error {
	comms, err := a.teamComms()
	if err != nil {
		return err
	}
	_, err = comms.Publish(ctx, traceID, team, channel.ID, from, text, repeat, afterSeq)
	return err
}

// getJSON reads a JSON blob into v and reports whether it exists.
func (a *Activities) getJSON(ctx context.Context, id string, v any) (bool, error) {
	data, err := a.Store.Get(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading %q: %w", id, err)
	}
	if err = json.Unmarshal(data, v); err != nil {
		return true, temporal.NewNonRetryableApplicationError(fmt.Sprintf("%q is not valid JSON", id), "InvalidTeamBlob", err)
	}
	return true, nil
}

func (a *Activities) putJSON(ctx context.Context, id string, v any, meta Meta) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err = a.Store.Put(ctx, id, data, meta); err != nil {
		return fmt.Errorf("writing %q: %w", id, err)
	}
	return nil
}

func contains(list []string, value string) bool {
	for _, v := range list {
		if v == value {
			return true
		}
	}
	return false
}

// titleCase shows a step ID as a title: dashes become spaces and every word starts with a
// capital ("api-review" becomes "Api Review", "API-review" becomes "API Review").
func titleCase(id string) string {
	words := strings.Split(id, "-")
	for i, w := range words {
		if w != "" {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

func (in *TeamInput) memberPods(name string, write bool) []WorkspacePod {
	ids := in.Step.MemberPods[name]
	if in.Step.MemberPods == nil {
		for _, p := range in.Inherited {
			ids = append(ids, p.Alias)
		}
	}
	return scopedPods(in.Inherited, ids, write)
}
