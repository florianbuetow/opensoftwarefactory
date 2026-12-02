package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.yaml.in/yaml/v3"
)

func TestChannelSpecJSONYAMLRoundTripAndGroupValidation(t *testing.T) {
	def := Definition{
		Name: "group-chat",
		Steps: []Step{
			{
				ID:           "squad",
				Service:      TeamService,
				Agent:        "lead@v1",
				Agents:       []string{"coder@v1", "reviewer@v1"},
				Human:        true,
				EntryChannel: "war-room",
				Channels: []ChannelSpec{
					ChannelSpecFromTuple([]string{"lead", "coder"}),
					{ID: "war-room", Members: []string{"lead", "coder", "reviewer", HumanMember}, Senders: []string{"lead", HumanMember}},
				},
			},
		},
	}
	if err := Validate(&def); err != nil {
		t.Fatalf("Validate group team = %v", err)
	}
	rawJSON, err := json.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawJSON), `["lead","coder"]`) || !strings.Contains(string(rawJSON), `"id":"war-room"`) {
		t.Fatalf("unexpected JSON representation: %s", rawJSON)
	}
	var fromJSON Definition
	if unmarshalErr := json.Unmarshal(rawJSON, &fromJSON); unmarshalErr != nil {
		t.Fatal(unmarshalErr)
	}
	rawYAML, err := yaml.Marshal(fromJSON)
	if err != nil {
		t.Fatal(err)
	}
	var fromYAML Definition
	if yamlErr := yaml.Unmarshal(rawYAML, &fromYAML); yamlErr != nil {
		t.Fatal(yamlErr)
	}
	if err := Validate(&fromYAML); err != nil {
		t.Fatalf("YAML roundtrip invalid: %v", err)
	}

	// Non-devpod step cannot set stop_on_exit.
	bad := Definition{
		Name:  "bad-stop",
		Steps: []Step{{ID: "work", Service: AgentService, Agent: "lead@v1", StopOnExit: true}},
	}
	if err := Validate(&bad); err == nil || !strings.Contains(err.Error(), "stop_on_exit") {
		t.Fatalf("expected stop_on_exit validation failure, got %v", err)
	}
}

func TestPullMessagesModeAvoidsSpinAndClearsPendingOnlyOnPull(t *testing.T) {
	ctx := context.Background()
	store := newSyncStore()
	comms := NewMemComms()
	a := &Activities{Store: store, Comms: comms}

	step := Step{
		ID:       "chat",
		Service:  TeamService,
		Agent:    "lead@v1",
		Agents:   []string{"coder@v1"},
		Human:    true,
		Channels: []ChannelSpec{{ID: "room", Members: []string{"lead", "coder", HumanMember}}},
	}
	if _, err := a.OpenTeam(ctx, &OpenTeamRequest{
		TraceID: "t-pull",
		Team:    "teams/t-pull/chat",
		Step:    step,
		Inputs:  []Item{},
		Run:     "t-pull/0",
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.postMessage(ctx, "t-pull", "teams/t-pull/chat", &TeamChannel{ID: "room", Members: []string{"lead", "coder", HumanMember}}, "coder", "hello team", false, 0); err != nil {
		t.Fatal(err)
	}

	// First TeamState sees lead and human have unnotified/unread activity while coder (sender) already matches latest seq -> Unread has lead.
	st1, err := a.TeamState(ctx, TeamStateRequest{Team: "teams/t-pull/chat", PullMembers: map[string]bool{"coder": true}})
	if err != nil {
		t.Fatal(err)
	}
	if len(st1.Unread) != 1 || st1.Unread[0] != "lead" {
		t.Fatalf("st1.Unread = %v, want [lead]", st1.Unread)
	}
	// Now lead sends back so pull-enabled coder wakes once without spinning.
	if msgErr := a.postMessage(ctx, "t-pull", "teams/t-pull/chat", &TeamChannel{ID: "room", Members: []string{"lead", "coder", HumanMember}}, "lead", "ack from lead", false, 0); msgErr != nil {
		t.Fatal(msgErr)
	}
	stCoder, err := a.TeamState(ctx, TeamStateRequest{Team: "teams/t-pull/chat", PullMembers: map[string]bool{"coder": true}})
	if err != nil {
		t.Fatal(err)
	}
	foundCoder := false
	for _, u := range stCoder.Unread {
		if u == "coder" {
			foundCoder = true
		}
	}
	if !foundCoder {
		t.Fatalf("stCoder.Unread = %v, want coder", stCoder.Unread)
	}

	// PrepareTeamTurn for pull-enabled coder marks notified_seq without pulling messages.
	prep, err := a.PrepareTeamTurn(ctx, &PrepareTeamTurnRequest{
		TraceID: "t-pull", StepID: "chat", Team: "teams/t-pull/chat",
		Member: "coder", Agent: "coder@v1", PullEnabled: true,
	})
	if err != nil || !prep.HasWork || len(prep.Request.Comms) != 1 || len(prep.Request.Messages) != 0 {
		t.Fatalf("PrepareTeamTurn(pull) = %+v, err=%v", prep, err)
	}

	// Second TeamState MUST NOT wake coder again (notified_seq == LatestSeq) -> prevents spin loop!
	st2, err := a.TeamState(ctx, TeamStateRequest{Team: "teams/t-pull/chat", PullMembers: map[string]bool{"coder": true}})
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range st2.Unread {
		if u == "coder" {
			t.Fatalf("pull member coder must not spin before new message arrives; Unread=%v", st2.Unread)
		}
	}

	// Coder's JetStream durable consumer still has 1 unpulled message until pull_messages runs.
	msgs, rem, err := comms.Pull(ctx, "t-pull", "teams/t-pull/chat", "coder", "room", 10)
	if err != nil || len(msgs) != 1 || rem != 0 {
		t.Fatalf("comms.Pull = (%d, %d, %v), want (1, 0, nil)", len(msgs), rem, err)
	}

	// Human durable consumer has 2 unread messages (from coder & lead) until Human acks.
	pendingHuman, err := comms.ChannelPending(ctx, "t-pull", "teams/t-pull/chat", HumanMember, []TeamChannel{{ID: "room", Members: []string{"lead", "coder", HumanMember}}})
	if err != nil || len(pendingHuman) != 1 || pendingHuman[0].Unread != 2 {
		t.Fatalf("pendingHuman = %+v, err=%v", pendingHuman, err)
	}
}

func TestPersistentAgentCooperativeVsForcedShutdownWithCleanupNode(t *testing.T) {
	def := Definition{
		Name: "persistent-cleanup",
		Steps: []Step{
			{ID: "monitor", Service: AgentService, Agent: "monitor@v1"},
			{ID: "cleanup", Service: AgentService, Agent: "cleaner@v1", DependsOn: []string{"monitor"}},
		},
	}

	t.Run("cooperative shutdown runs downstream cleanup", func(t *testing.T) {
		var s testsuite.WorkflowTestSuite
		env := s.NewTestWorkflowEnvironment()
		registerExecutionLifecycle(env)
		store := newSyncStore()
		var monitorCalls atomic.Int32
		var cleanupRan atomic.Bool
		env.RegisterActivityWithOptions(func(_ context.Context, req ResolveAgentSettingsRequest) (AgentExecutionSettings, error) {
			if req.Agent == "monitor@v1" {
				return AgentExecutionSettings{
					TimeoutSeconds:      120,
					PingIntervalSeconds: 2,
					PingMode:            "after_activity",
					PingPrompt:          "Check again",
				}, nil
			}
			return AgentExecutionSettings{TimeoutSeconds: 120}, nil
		}, activity.RegisterOptions{Name: ResolveAgentSettingsActivity})
		env.RegisterActivityWithOptions(func(ctx context.Context, req StepRequest) (StepResult, error) {
			if req.StepID == "monitor" {
				n := monitorCalls.Add(1)
				if n == 1 {
					env.SignalWorkflow(ShutdownSignal, ShutdownRequest{Mode: ShutdownCooperative, RequestedBy: HumanMember})
				}
				_ = store.Put(ctx, req.OutputArtifact, []byte("monitored"), Meta{})
				return StepResult{Artifact: req.OutputArtifact}, nil
			}
			cleanupRan.Store(true)
			_ = store.Put(ctx, req.OutputArtifact, []byte("cleaned"), Meta{})
			return StepResult{Artifact: req.OutputArtifact}, nil
		}, activity.RegisterOptions{Name: DefaultActivity})

		env.ExecuteWorkflow(Pipeline, testInput(&Input{
			TraceID: "coop-trace", Definition: def, Inputs: runInput("runs/coop-trace/input"),
			ResolveAgentSettings: true,
		}))
		if err := env.GetWorkflowError(); err != nil {
			t.Fatalf("cooperative workflow failed: %v", err)
		}
		if monitorCalls.Load() != 1 || !cleanupRan.Load() {
			t.Fatalf("monitorCalls=%d cleanupRan=%v, want monitor=1 and cleanup=true", monitorCalls.Load(), cleanupRan.Load())
		}
	})

	t.Run("forced shutdown skips downstream cleanup", func(t *testing.T) {
		var s testsuite.WorkflowTestSuite
		env := s.NewTestWorkflowEnvironment()
		registerExecutionLifecycle(env)
		var cleanupRan atomic.Bool
		env.RegisterActivityWithOptions(func(_ context.Context, req ResolveAgentSettingsRequest) (AgentExecutionSettings, error) {
			if req.Agent == "monitor@v1" {
				return AgentExecutionSettings{
					TimeoutSeconds:      120,
					PingIntervalSeconds: 30,
					PingMode:            "after_activity",
				}, nil
			}
			return AgentExecutionSettings{TimeoutSeconds: 120}, nil
		}, activity.RegisterOptions{Name: ResolveAgentSettingsActivity})
		env.RegisterActivityWithOptions(func(ctx context.Context, req StepRequest) (StepResult, error) {
			if req.StepID == "cleanup" {
				cleanupRan.Store(true)
			}
			return StepResult{Artifact: req.OutputArtifact}, nil
		}, activity.RegisterOptions{Name: DefaultActivity})
		env.RegisterDelayedCallback(func() {
			env.SignalWorkflow(ShutdownSignal, ShutdownRequest{Mode: ShutdownForced, RequestedBy: HumanMember})
		}, time.Second)

		env.ExecuteWorkflow(Pipeline, testInput(&Input{
			TraceID: "force-trace", Definition: def, Inputs: runInput("runs/force-trace/input"),
			ResolveAgentSettings: true,
		}))
		if err := env.GetWorkflowError(); err == nil || !temporal.IsCanceledError(err) {
			t.Fatalf("forced shutdown error = %v, want CanceledError", err)
		}
		if cleanupRan.Load() {
			t.Fatal("cleanup must not run on forced shutdown")
		}
	})
}

func TestTeamCooperativeShutdownTriggersDownstreamCleanupAndPodStopOnExit(t *testing.T) {
	def := Definition{
		Name: "team-stop-cleanup",
		Steps: []Step{
			{ID: "pod", Service: DevPodService, StopOnExit: true},
			{
				ID: "squad", Service: TeamService, Agent: "lead@v1", Human: true, DependsOn: []string{"pod"},
				Channels: []ChannelSpec{{ID: "room", Members: []string{"lead", HumanMember}}},
			},
			{ID: "cleanup", Service: "cleanup", Activity: "Cleanup", DependsOn: []string{"squad"}},
		},
	}
	var mu sync.Mutex
	var events []string
	var leadTurns atomic.Int32
	env, store, _ := teamEnv(t, []Definition{def}, func(ctx context.Context, f *fakeMembers, req *TeamTurnRequest) error {
		n := leadTurns.Add(1)
		if n == 1 {
			_, _ = f.a.Comms.Publish(ctx, req.TraceID, req.Team, "room", "lead", "waiting for human", false, 0)
			return nil
		}
		f.finish(ctx, req.Team, "Wrapped up on cooperative stop", "notes.txt")
		return nil
	})
	env.RegisterActivityWithOptions(func(ctx context.Context, _ CreateDevPodRequest) (DevPodResult, error) {
		_ = store.Put(ctx, "runs/t-exit/pod", []byte(`{"id":"pod-exit-1"}`), Meta{})
		return DevPodResult{Pod: DevPod{ID: "pod-exit-1"}, Artifact: "runs/t-exit/pod"}, nil
	}, activity.RegisterOptions{Name: CreateDevPodActivity})
	env.RegisterActivityWithOptions(func(context.Context, PublishRequestsRequest) ([]PublishRequest, error) {
		return nil, nil
	}, activity.RegisterOptions{Name: PublishRequestsActivity})
	env.RegisterActivityWithOptions(func(_ context.Context, req StopDevPodRequest) (StepResult, error) {
		mu.Lock()
		events = append(events, "stop:"+req.Pod)
		mu.Unlock()
		return StepResult{Artifact: req.Artifact}, nil
	}, activity.RegisterOptions{Name: StopDevPodActivity})
	env.RegisterActivityWithOptions(func(ctx context.Context, req StepRequest) (StepResult, error) {
		mu.Lock()
		events = append(events, "cleanup")
		mu.Unlock()
		return StepResult{Artifact: req.OutputArtifact}, nil
	}, activity.RegisterOptions{Name: "Cleanup"})

	_ = store.Put(context.Background(), "runs/t-exit/input", []byte("start"), Meta{})
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(ShutdownSignal, ShutdownRequest{Mode: ShutdownCooperative, RequestedBy: HumanMember})
	}, time.Second)

	env.ExecuteWorkflow(Pipeline, testInput(&Input{
		TraceID: "t-exit", Definition: def, Inputs: runInput("runs/t-exit/input"),
		ResolveAgentSettings: true,
	}))
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("Team cooperative shutdown failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(events, ",")
	if !strings.Contains(joined, "cleanup") || !strings.Contains(joined, "stop:pod-exit-1") {
		t.Fatalf("events = %v, expected both cleanup and stop:pod-exit-1", events)
	}
}
