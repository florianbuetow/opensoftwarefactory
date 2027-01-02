package pipeline

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

// podRun is the trace ID used in the dev pod tests.
const (
	podRun    = "0b7e3c1e-1111-4a4a-9b9b-123456789abc"
	podBranch = "agent/payment-date-" + podRun
)

// Values the tests of this package share.
const (
	// testPod is the ID of the dev pod the fake connector service creates.
	testPod = "pod-1"
	// testStartCommit is the default commit hash returned by the fake connector service.
	testStartCommit = "abc123"
	// testSourceBranch is the default source branch used across dev pod tests.
	testSourceBranch = "main"
	// testUser is the person who decides gates and completes sessions.
	testUser = "flo"
	// buildStep is the ID of the step most tests send rejections back to.
	buildStep = "build"
	// approveStep is the ID of the gate step of the gate tests.
	approveStep = "approve"
	// publishStep is the ID of the step that runs after a gate or a session.
	publishStep = "publish"
	// chatStep is the ID of the interactive step of the session tests.
	chatStep = "chat"
	// sessionRun and sessionArtifact are the run of the session test and the artifact of its
	// interactive step.
	sessionRun      = "t11"
	sessionArtifact = "runs/t11/chat"
	// smallFix is the name of the workflow the route tests start.
	smallFix = "small-fix"
	// leadMember, coderMember, and echoMember are the members of the test team, and
	// coderLeadChannel is the channel between its coder and its lead.
	leadMember       = "lead"
	coderMember      = "coder"
	echoMember       = "echo"
	coderLeadChannel = "coder--lead"
	// legacyWorkflow is the name of the workflow stored without a version, and oldStep the
	// step of the first version of a workflow that has two.
	legacyWorkflow = "legacy"
	oldStep        = "old"
)

// listStore is a syncStore that can also list the objects of a run, as the blobstore can.
type listStore struct{ *syncStore }

func (s listStore) TraceObjects(context.Context, string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.m))
	for id := range s.m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

func (s listStore) text(id string) string {
	data, _ := s.Get(context.Background(), id)
	return string(data)
}

// fakeConnectors stands in for the connector service. calls lists what the orchestrator
// asked for, in order.
type fakeConnectors struct {
	byPod      map[string][]PublishRequest
	createErr  error
	exec       map[string]PodExecResult
	execOnce   *PodExecResult
	execErr    error
	operations []string
	calls      []string
	created    []CreatePod
	requests   []PublishRequest
	decisions  []PublishDecision
	mu         sync.Mutex
}

func (f *fakeConnectors) note(format string, args ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

func (f *fakeConnectors) called(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, call := range f.calls {
		if strings.HasPrefix(call, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeConnectors) CreatePod(_ context.Context, req *CreatePod) (CreatedPod, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note("create %s", req.Repository)
	if f.createErr != nil {
		return CreatedPod{}, f.createErr
	}
	f.created = append(f.created, *req)
	startCommit := ""
	if req.Repository != "" {
		startCommit = testStartCommit
		if req.SourceCommit != "" {
			startCommit = req.SourceCommit
		}
	}
	if req.ResourceKey != "" {
		result := CreatedPod{ID: "pod-" + req.Repository, Checkouts: append([]Checkout{}, req.Checkouts...)}
		if req.Repository != "" {
			result.StartCommit = strings.Repeat("a", 40)
			result.Checkouts = []Checkout{{Alias: "default", Repository: req.Repository, SourceBranch: req.SourceBranch, WorkBranch: req.WorkBranch, ReadOnly: req.ReadOnly}}
		}
		for i := range result.Checkouts {
			c := &result.Checkouts[i]
			c.StartCommit = strings.Repeat("a", 40)
			c.Path = "/workspace"
			if len(req.Checkouts) > 0 {
				c.Path += "/" + c.Alias
			}
			c.Provider, c.Instance, c.RemoteID = "plain", "https://git.example", c.Repository
		}
		return result, nil
	}
	return CreatedPod{ID: testPod, Reused: req.Name != "", StartCommit: startCommit}, nil
}

func (f *fakeConnectors) Hold(_ context.Context, pod, run string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note("hold %s %s", pod, run)
	return nil
}

func (f *fakeConnectors) Release(_ context.Context, pod, run string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note("release %s %s", pod, run)
	return nil
}

func (f *fakeConnectors) Exec(_ context.Context, pod string, req PodExec) (PodExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note("exec %s %s %d", pod, req.Command, req.TimeoutSeconds)
	f.operations = append(f.operations, req.OperationID)
	if f.execOnce != nil {
		out := *f.execOnce
		f.execOnce = nil
		return out, nil
	}
	return f.exec[req.Command], f.execErr
}

func (f *fakeConnectors) DeletePod(_ context.Context, pod string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note("delete %s", pod)
	return nil
}

func (f *fakeConnectors) PublishRequests(_ context.Context, pod, run string) ([]PublishRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note("publish-requests %s %s", pod, run)
	if f.byPod != nil {
		return append([]PublishRequest{}, f.byPod[pod]...), nil
	}
	return append([]PublishRequest{}, f.requests...), nil
}

func (f *fakeConnectors) DecidePublish(_ context.Context, pod string, n int, d *PublishDecision) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note("decide %s %d %s", pod, n, d.Decision)
	f.decisions = append(f.decisions, *d)
	if f.byPod != nil {
		for i := range f.byPod[pod] {
			if f.byPod[pod][i].N == n {
				f.byPod[pod][i].State = d.Decision
			}
		}
		if d.Decision == Approved {
			d.Number = 42
			d.URL = "https://git.example/requests/42"
		}
	}
	for i := range f.requests {
		if f.requests[i].N == n {
			f.requests[i].State = d.Decision
		}
	}
	return nil
}

// agentStub stands in for the agent service. Every run of a step writes "<step> v<n>" as its
// output, with a run record, an attempt record, and prompt evidence beside it, as the agent
// service does.
type agentStub struct {
	store   Store
	blocked map[string]string
	calls   []StepRequest
	mu      sync.Mutex
}

func (a *agentStub) process(ctx context.Context, req *StepRequest) (StepResult, error) {
	a.mu.Lock()
	a.calls = append(a.calls, *req)
	n := 0
	for i := range a.calls {
		if a.calls[i].StepID == req.StepID {
			n++
		}
	}
	reason := a.blocked[req.StepID]
	a.mu.Unlock()
	meta := Meta{Creator: "agent", TraceID: req.TraceID}
	text := fmt.Sprintf("%s v%d", req.StepID, n)
	for id, content := range map[string]string{
		req.OutputArtifact:                                        text,
		req.OutputArtifact + ".run.json":                          "record of " + text,
		req.OutputArtifact + ".attempt-1.run.json":                "attempt of " + text,
		evidenceBase(req.OutputArtifact) + "/attempt-1/system.md": "prompt of " + text,
	} {
		if err := a.store.Put(ctx, id, []byte(content), meta); err != nil {
			return StepResult{}, err
		}
	}
	return StepResult{Artifact: req.OutputArtifact, Blocked: reason}, nil
}

// checks returns the inputs of every run of the step "check".
func checks(a *agentStub) [][]Item {
	runs := a.runsOf("check")
	out := make([][]Item, 0, len(runs))
	for i := range runs {
		out = append(out, runs[i].Inputs)
	}
	return out
}

// runsOf returns the requests of a step, in the order they ran.
func (a *agentStub) runsOf(step string) []StepRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []StepRequest
	for i := range a.calls {
		if a.calls[i].StepID == step {
			out = append(out, a.calls[i])
		}
	}
	return out
}

// podEnv registers the pipeline, the team loop, the orchestrator's activities with a fake
// connector service, and an agent stub as the service of every agent step. The run has
// metadata, so its end is recorded.
func podEnv(t *testing.T, definitions ...Definition) (*testsuite.TestWorkflowEnvironment, listStore, *fakeConnectors, *agentStub) {
	t.Helper()
	var s testsuite.WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()
	store := listStore{newSyncStore()}
	connectors := &fakeConnectors{exec: map[string]PodExecResult{}}
	agents := &agentStub{store: store, blocked: map[string]string{}}
	env.RegisterActivity(&Activities{
		Store: store, Comms: NewMemComms(), Connectors: connectors, LoadDefinitions: func() ([]Definition, error) { return definitions, nil },
		LoadAgentSettings: func(context.Context, string) (AgentExecutionSettings, error) {
			return AgentExecutionSettings{Skills: map[string]string{"git": "v3"}, TimeoutSeconds: 600, SkillScriptTimeoutSeconds: 300}, nil
		},
	})
	env.RegisterWorkflowWithOptions(Pipeline, workflow.RegisterOptions{Name: WorkflowName})
	env.RegisterWorkflowWithOptions(Team, workflow.RegisterOptions{Name: TeamWorkflowName})
	env.RegisterActivityWithOptions(agents.process, activity.RegisterOptions{Name: DefaultActivity})
	ctx := context.Background()
	_ = store.Put(ctx, "runs/"+podRun+"/input", []byte("task"), Meta{})
	_ = store.Put(ctx, "runs/"+podRun+"/metadata.json", []byte(`{"trace_id":"`+podRun+`"}`), Meta{})
	return env, store, connectors, agents
}

func agentStep(id string, deps ...string) Step {
	return Step{ID: id, Service: AgentService, Agent: id + "@v1", DependsOn: deps}
}

func podStep() Step {
	return Step{
		ID: "pod", Service: DevPodService, Repository: "claims-build", SourceBranch: "main", WorkBranch: "agent/payment-date-{trace_id}",
		Protected: []string{"tests/**", "verify.sh"},
		Rules:     []Rule{{Tool: "write_file", Path: "src/panel/**", Matches: "rejection ?reason", Message: "Blocked by CL-7: fix it."}},
	}
}

func runPod(env *testsuite.TestWorkflowEnvironment, def *Definition) {
	env.ExecuteWorkflow(Pipeline, testInput(&Input{TraceID: podRun, Definition: *def, Inputs: runInput("runs/" + podRun + "/input")}))
}

// metadataOf reads the status and error the run recorded in its metadata.
func metadataOf(t *testing.T, store listStore) (status, failure string, pod *DevPod) {
	t.Helper()
	var meta struct {
		DevPod *DevPod `json:"dev_pod"`
		Status string  `json:"status"`
		Error  string  `json:"error"`
	}
	if err := json.Unmarshal([]byte(store.text("runs/"+podRun+"/metadata.json")), &meta); err != nil {
		t.Fatal(err)
	}
	return meta.Status, meta.Error, meta.DevPod
}

func TestDevPodStepCreatesThePodAndHandsItToEveryLaterStep(t *testing.T) {
	env, store, connectors, agents := podEnv(t)
	connectors.exec["./verify.sh"] = PodExecResult{ExitCode: 0, Stdout: "ok\n"}
	def := Definition{Name: "build", Steps: []Step{
		agentStep("plan"),
		podStep(),
		agentStep("code", "pod", "plan"),
		{ID: "verify", Service: CommandService, Command: "./verify.sh", Timeout: "5m", DependsOn: []string{"code"}},
		{ID: "stop", Service: DevPodStopService, DependsOn: []string{"verify"}},
	}}
	runPod(env, &def)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if len(connectors.created) != 1 {
		t.Fatalf("created %+v", connectors.created)
	}
	// The body of POST /api/devpods: the branch placeholder is the full trace ID.
	body, _ := json.Marshal(connectors.created[0])
	want := `{"repository":"claims-build","source_branch":"main","work_branch":"` + podBranch + `","run":"` + podRun + `",` +
		`"protected":["tests/**","verify.sh"],"rules":[{"tool":"write_file","path":"src/panel/**","matches":"rejection ?reason","message":"Blocked by CL-7: fix it."}]}`
	if string(body) != want {
		t.Errorf("create request\n got %s\nwant %s", body, want)
	}
	// The pod is created, held, used, deleted, and released at the end, in this order.
	calls := strings.Join(connectors.calls, "; ")
	if calls != "create claims-build; hold pod-1 "+podRun+"; publish-requests pod-1 "+podRun+"; exec pod-1 ./verify.sh 300; delete pod-1; release pod-1 "+podRun {
		t.Errorf("calls %s", calls)
	}
	var out DevPodOutput
	if err := json.Unmarshal([]byte(store.text("runs/"+podRun+"/pod")), &out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out, DevPodOutput{Pod: testPod, Repository: "claims-build", SourceBranch: testSourceBranch, SourceCommit: testStartCommit, WorkBranch: podBranch, StartCommit: testStartCommit}) {
		t.Errorf("pod output %+v", out)
	}
	if !strings.Contains(store.text("runs/"+podRun+"/pod"), `"start_commit": "abc123"`) || !strings.Contains(store.text("runs/"+podRun+"/pod"), `"reused": false`) {
		t.Errorf("pod document %s", store.text("runs/"+podRun+"/pod"))
	}
	// A step after the devpod step works in the pod; a step before it does not.
	if got := agents.runsOf("code")[0]; got.DevPod != testPod || show(got.Inputs) != "pod=runs/"+podRun+"/pod#1 plan=runs/"+podRun+"/plan#1" {
		t.Errorf("code request %+v", got)
	}
	if got := agents.runsOf("plan")[0]; got.DevPod != "" {
		t.Errorf("plan request %+v", got)
	}
	request, _ := json.Marshal(agents.runsOf("code")[0])
	if !strings.Contains(string(request), `"dev_pod":"pod-1"`) {
		t.Errorf("Process request %s", request)
	}
	var command CommandOutput
	_ = json.Unmarshal([]byte(store.text("runs/"+podRun+"/verify")), &command)
	if command != (CommandOutput{Command: "./verify.sh", ExitCode: 0, Stdout: "ok\n"}) {
		t.Errorf("command output %+v", command)
	}
	if !strings.Contains(store.text("runs/"+podRun+"/stop"), `"stopped": true`) {
		t.Errorf("stop output %s", store.text("runs/"+podRun+"/stop"))
	}
	status, _, pod := metadataOf(t, store)
	if status != RunCompleted || pod == nil || !reflect.DeepEqual(*pod, DevPod{ID: testPod, Repository: "claims-build", SourceBranch: testSourceBranch, SourceCommit: testStartCommit, WorkBranch: podBranch}) {
		t.Errorf("metadata status %q pod %+v", status, pod)
	}
	var res Result
	_ = env.GetWorkflowResult(&res)
	if len(res.Artifacts) != 5 || res.Artifacts["verify"] != "runs/"+podRun+"/verify" {
		t.Errorf("artifacts %v", res.Artifacts)
	}
}

func TestCommandFeedback(t *testing.T) {
	def := &Definition{Name: "test/check", Steps: []Step{
		podStep(), agentStep(buildStep, "pod"),
		{ID: "check", Service: CommandService, Command: "./verify.sh", DependsOn: []string{buildStep}, OnReject: buildStep, MaxRejections: 1},
		agentStep("after", "check"),
	}}
	failed := PodExecResult{ExitCode: 3, Stdout: "failed test", Stderr: "boom"}
	base := "runs/" + podRun + "/"
	t.Run("repair", func(t *testing.T) {
		env, store, connectors, agents := podEnv(t)
		connectors.execOnce = &failed
		runPod(env, def)
		if err := env.GetWorkflowError(); err != nil {
			t.Fatal(err)
		}
		builds := agents.runsOf(buildStep)
		want := []Item{
			{Source: "check", Artifact: base + "check.round-1", Round: 1, Kind: KindRejection},
			{Source: buildStep, Artifact: base + "build.round-1", Round: 1, Kind: KindPrevious},
		}
		if len(builds) != 2 || !reflect.DeepEqual(builds[1].Inputs, append(builds[0].Inputs, want...)) {
			t.Fatalf("builds %+v", builds)
		}
		var evidence CommandOutput
		if err := json.Unmarshal([]byte(store.text(want[0].Artifact)), &evidence); err != nil ||
			evidence != (CommandOutput{Command: "./verify.sh", ExitCode: 3, Stdout: "failed test", Stderr: "boom"}) ||
			store.text(want[1].Artifact) != "build v1" {
			t.Fatalf("archived command %+v, error %v", evidence, err)
		}
		after := agents.runsOf("after")
		if len(after) != 1 || show(after[0].Inputs) != "check="+base+"check#2" ||
			!reflect.DeepEqual(connectors.operations, []string{base + "check/1", base + "check/2"}) {
			t.Fatalf("downstream %+v, operations %v", after, connectors.operations)
		}
	})
	t.Run("exhausted", func(t *testing.T) {
		env, store, connectors, agents := podEnv(t)
		connectors.exec["./verify.sh"] = failed
		runPod(env, def)
		err := env.GetWorkflowError()
		if err == nil || !strings.Contains(err.Error(), "exit code 3") || len(agents.runsOf(buildStep)) != 2 ||
			len(agents.runsOf("after")) != 0 || !store.has(base+"check.round-1") || !store.has(base+"check") {
			t.Fatalf("error %v, calls %v", err, connectors.calls)
		}
	})
	t.Run("connector failure", func(t *testing.T) {
		env, _, connectors, agents := podEnv(t)
		connectors.execErr = fmt.Errorf("pod unavailable")
		runPod(env, def)
		err := env.GetWorkflowError()
		if err == nil || !strings.Contains(err.Error(), "pod unavailable") || len(agents.runsOf(buildStep)) != 1 || len(agents.runsOf("after")) != 0 {
			t.Fatalf("error %v, calls %v", err, connectors.calls)
		}
	})
}

func TestCommandStepFailsTheRunOnANonZeroExitCodeUnlessItAllowsFailure(t *testing.T) {
	def := func(allow bool) *Definition {
		return &Definition{Name: "check", Steps: []Step{
			podStep(),
			{ID: "baseline", Service: CommandService, Command: "./verify.sh", AllowFailure: allow, DependsOn: []string{"pod"}},
			agentStep("code", "baseline"),
		}}
	}
	failing := PodExecResult{ExitCode: 3, Stdout: "1 test failed", Stderr: "boom"}

	env, store, connectors, agents := podEnv(t)
	connectors.exec["./verify.sh"] = failing
	limits := testOperationalLimits()
	limits.DefaultCommandTimeout = 17 * time.Second
	env.ExecuteWorkflow(Pipeline, &Input{TraceID: podRun, Definition: *def(false), Inputs: runInput("runs/" + podRun + "/input"), Limits: limits})
	err := env.GetWorkflowError()
	if err == nil || !strings.Contains(err.Error(), `step "baseline" failed`) || !strings.Contains(err.Error(), `command "./verify.sh" ended with exit code 3`) {
		t.Fatalf("error %v", err)
	}
	if len(agents.runsOf("code")) != 0 {
		t.Error("the step after a failed command ran")
	}
	// The output document is stored although the step failed, and the command uses the
	// non-default time limit captured in the workflow input.
	var out CommandOutput
	_ = json.Unmarshal([]byte(store.text("runs/"+podRun+"/baseline")), &out)
	if !reflect.DeepEqual(out, CommandOutput{Command: "./verify.sh", ExitCode: 3, Stdout: "1 test failed", Stderr: "boom"}) {
		t.Errorf("command output %+v", out)
	}
	if connectors.called("exec pod-1 ./verify.sh 17") != 1 || connectors.called("release pod-1 "+podRun) != 1 {
		t.Errorf("calls %v", connectors.calls)
	}
	if status, failure, _ := metadataOf(t, store); status != RunFailed || !strings.Contains(failure, "exit code 3") {
		t.Errorf("metadata %q %q", status, failure)
	}

	env, store, connectors, agents = podEnv(t)
	connectors.exec["./verify.sh"] = failing
	runPod(env, def(true))
	if err = env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if got := agents.runsOf("code"); len(got) != 1 || got[0].DevPod != testPod || show(got[0].Inputs) != "baseline=runs/"+podRun+"/baseline#1" {
		t.Errorf("code requests %+v", got)
	}
	if !strings.Contains(store.text("runs/"+podRun+"/baseline"), `"exit_code": 3`) || connectors.called("release") != 1 {
		t.Errorf("output %s calls %v", store.text("runs/"+podRun+"/baseline"), connectors.calls)
	}
}

func TestDevPodStepFailsTheRunWhenThePodCannotBeCreated(t *testing.T) {
	env, store, connectors, agents := podEnv(t)
	connectors.createErr = &ConnectorError{Status: http.StatusConflict, Message: "the work branch equals the default branch"}
	runPod(env, &Definition{Name: "build", Steps: []Step{podStep(), agentStep("code", "pod")}})
	err := env.GetWorkflowError()
	if err == nil || !strings.Contains(err.Error(), `step "pod" failed`) || !strings.Contains(err.Error(), "the work branch equals the default branch") {
		t.Fatalf("error %v", err)
	}
	// A refusal is final: the pod is asked for once, and there is nothing to hold or release.
	if strings.Join(connectors.calls, "; ") != "create claims-build" || len(agents.calls) != 0 {
		t.Errorf("calls %v, agent calls %d", connectors.calls, len(agents.calls))
	}
	if status, _, pod := metadataOf(t, store); status != RunFailed || pod != nil {
		t.Errorf("metadata %q %+v", status, pod)
	}
}

func TestCancelledRunReleasesThePod(t *testing.T) {
	env, store, connectors, _ := podEnv(t)
	def := Definition{Name: "build", Steps: []Step{
		podStep(), agentStep("code", "pod"),
		{ID: "review", Service: GateService, DependsOn: []string{"code"}},
	}}
	env.RegisterDelayedCallback(func() {
		if connectors.called("release") != 0 {
			t.Error("the pod was released while the run was open")
		}
		env.CancelWorkflow()
	}, time.Second)
	runPod(env, &def)
	if err := env.GetWorkflowError(); err == nil {
		t.Fatal("the cancelled run completed")
	}
	if connectors.called("hold pod-1 "+podRun) != 1 || connectors.called("release pod-1 "+podRun) != 1 {
		t.Errorf("calls %v", connectors.calls)
	}
	if status, _, _ := metadataOf(t, store); status != RunCancelled {
		t.Errorf("metadata status %q", status)
	}
}

func TestPodReachesSessionsTeamsAndNestedWorkflows(t *testing.T) {
	inner := Definition{Name: "inner", Steps: []Step{agentStep("deep")}}
	def := Definition{Name: "outer", Steps: []Step{
		podStep(),
		{ID: "talk", Service: InteractiveService, Agent: "helper@v1", DependsOn: []string{"pod"}},
		{ID: "crew", Service: TeamService, Agent: "lead@v1", DependsOn: []string{"pod"}},
		{ID: "sub", Service: WorkflowService, Workflow: "inner", DependsOn: []string{"pod"}},
	}}
	env, store, connectors, agents := podEnv(t, inner, def)
	a := &Activities{Store: store, Comms: NewMemComms()}
	members := &fakeMembers{a: a, turns: map[string]int{}}
	var turns []TeamTurnRequest
	env.RegisterActivityWithOptions(func(ctx context.Context, req TeamTurnRequest) (map[string]int, error) {
		turns = append(turns, req)
		members.take(ctx, req.Team, req.Member)
		members.finish(ctx, req.Team, "done", "code.py")
		return map[string]int{"model_calls": 1}, nil
	}, activity.RegisterOptions{Name: TeamTurnActivity})
	env.RegisterDelayedCallback(func() {
		state := pendingState(t, env)
		if len(state.Sessions) != 1 || state.Sessions[0].DevPod != testPod || state.Sessions[0].Skills["git"] != "v3" || state.Sessions[0].SkillScriptTimeoutSeconds != 300 {
			t.Errorf("sessions %+v", state.Sessions)
		}
		_ = store.Put(context.Background(), "user-sessions/"+podRun+"/talk/files/result.md", []byte("result"), Meta{})
		env.SignalWorkflow(CompleteSignal, Completion{Step: "talk", File: "result.md", CompletedBy: testUser})
	}, time.Second)
	runPod(env, &def)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	// The session names the pod for the agent service's chat.
	if got := store.text("user-sessions/" + podRun + "/talk/session.json"); !strings.Contains(got, `"dev_pod": "pod-1"`) || !strings.Contains(got, `"trace_id": "`+podRun+`"`) {
		t.Errorf("session.json %s", got)
	}
	if len(turns) == 0 || turns[0].DevPod != testPod || turns[0].Skills["git"] != "v3" || turns[0].SkillScriptTimeoutSeconds != 300 {
		t.Errorf("team turns %+v", turns)
	}
	if deep := agents.runsOf("deep"); len(deep) != 1 || deep[0].Skills["git"] != "v3" || deep[0].SkillScriptTimeoutSeconds != 300 {
		t.Errorf("nested process requests %+v", deep)
	}
	turn, _ := json.Marshal(turns[0])
	if !strings.Contains(string(turn), `"dev_pod":"pod-1"`) {
		t.Errorf("team turn request %s", turn)
	}
	if got := agents.runsOf("deep"); len(got) != 1 || got[0].DevPod != testPod || got[0].Workflow != "inner@v1" {
		t.Errorf("nested request %+v", got)
	}
	// Each of the three steps that worked in the pod asked for publish requests; the nested
	// run asked for its own agent step and releases nothing, since it did not create the pod.
	if connectors.called("publish-requests pod-1") != 3 || connectors.called("release") != 1 {
		t.Errorf("calls %v", connectors.calls)
	}
}

func TestBlockedStepEndsTheRunAsBlocked(t *testing.T) {
	const blocked = "the test service is down"
	env, store, connectors, agents := podEnv(t)
	agents.blocked["code"] = blocked
	def := Definition{Name: "build", Steps: []Step{
		podStep(), agentStep("code", "pod"),
		{ID: "verify", Service: CommandService, Command: "./verify.sh", DependsOn: []string{"code"}},
		agentStep("deliver", "verify"),
	}}
	runPod(env, &def)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("a blocked run is not a failed run: %v", err)
	}
	var res Result
	_ = env.GetWorkflowResult(&res)
	if res.Blocked != blocked || res.BlockedStep != "code" || res.Artifacts["code"] != "runs/"+podRun+"/code" {
		t.Errorf("result %+v", res)
	}
	if len(agents.runsOf("deliver")) != 0 || connectors.called("exec") != 0 || connectors.called("publish-requests") != 0 {
		t.Errorf("a step ran after the blocked one: %v", connectors.calls)
	}
	if connectors.called("release pod-1 "+podRun) != 1 {
		t.Errorf("a blocked run must release the pod: %v", connectors.calls)
	}
	if status, reason, _ := metadataOf(t, store); status != RunBlocked || reason != blocked {
		t.Errorf("metadata %q %q", status, reason)
	}
}

func TestBlockedNestedRunBlocksTheRunThatStartedIt(t *testing.T) {
	inner := Definition{Name: "inner", Steps: []Step{agentStep("deep")}}
	def := Definition{Name: "outer", Steps: []Step{
		{ID: "sub", Service: WorkflowService, Workflow: "inner"},
		agentStep("after", "sub"),
	}}
	const blocked = "no access"
	env, store, _, agents := podEnv(t, inner, def)
	agents.blocked["deep"] = blocked
	runPod(env, &def)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	var res Result
	_ = env.GetWorkflowResult(&res)
	if res.Blocked != blocked || res.BlockedStep != "sub" || len(agents.runsOf("after")) != 0 {
		t.Errorf("result %+v", res)
	}
	if status, reason, _ := metadataOf(t, store); status != RunBlocked || reason != blocked {
		t.Errorf("metadata %q %q", status, reason)
	}
}

func TestBlockedTeamMemberBlocksTheRun(t *testing.T) {
	def := Definition{Name: "outer", Steps: []Step{
		{ID: "crew", Service: TeamService, Agent: "lead@v1"},
		agentStep("after", "crew"),
	}}
	env, store, _, agents := podEnv(t)
	env.RegisterActivityWithOptions(func(context.Context, TeamTurnRequest) (map[string]any, error) {
		return map[string]any{"model_calls": 1, "blocked": "no credentials"}, nil
	}, activity.RegisterOptions{Name: TeamTurnActivity})
	runPod(env, &def)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	var res Result
	_ = env.GetWorkflowResult(&res)
	if res.Blocked != "no credentials" || res.BlockedStep != "crew" || len(agents.runsOf("after")) != 0 {
		t.Errorf("result %+v", res)
	}
	if status, reason, _ := metadataOf(t, store); status != RunBlocked || reason != "no credentials" {
		t.Errorf("metadata %q %q", status, reason)
	}
}

func TestPublishRequestsWaitForAPersonBeforeTheRunGoesOn(t *testing.T) {
	env, store, connectors, agents := podEnv(t)
	connectors.requests = []PublishRequest{
		{N: 1, Kind: PublishPush, State: PublishPending},
		{N: 2, Kind: PublishPullRequest, Title: "Add payment date", Body: "Shows the date.", State: PublishPending},
		{N: 3, Kind: PublishPush, State: "done"},
	}
	def := Definition{Name: "build", Steps: []Step{podStep(), agentStep("deliver", "pod"), agentStep("after", "deliver")}}
	env.RegisterDelayedCallback(func() {
		state := pendingState(t, env)
		if len(state.Gates) != 1 {
			t.Errorf("gates %+v", state.Gates)
			return
		}
		g := state.Gates[0]
		if g.Step != "deliver.publish-1" || g.Question != "Publish branch "+podBranch+" of claims-build?" ||
			g.Artifact != "runs/"+podRun+"/deliver.publish-1" || show(g.Inputs) != "deliver=runs/"+podRun+"/deliver#1" || g.OnReject != "" {
			t.Errorf("first decision %+v", g)
		}
		if g.Publish == nil || *g.Publish != (PublishInfo{Step: "deliver", Pod: testPod, N: 1, Kind: PublishPush, Repository: "claims-build", Branch: podBranch}) {
			t.Errorf("first request %+v", g.Publish)
		}
		if len(agents.runsOf("after")) != 0 {
			t.Error("the run went on before the publish request was decided")
		}
		env.SignalWorkflow(DecisionSignal, Decision{Step: "deliver.publish-1", Decision: Approved, Comment: "go", DecidedBy: testUser})
	}, time.Second)
	env.RegisterDelayedCallback(func() {
		state := pendingState(t, env)
		if len(state.Gates) != 1 || state.Gates[0].Step != "deliver.publish-2" ||
			state.Gates[0].Question != "Publish branch "+podBranch+" of claims-build and open the pull request 'Add payment date'?" ||
			state.Gates[0].Publish.Body != "Shows the date." {
			t.Errorf("second decision %+v", state.Gates)
		}
		// A rejected request is not published, and the run goes on.
		env.SignalWorkflow(DecisionSignal, Decision{Step: "deliver.publish-2", Decision: Rejected, DecidedBy: testUser})
	}, 2*time.Second)
	runPod(env, &def)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if len(connectors.decisions) != 2 || connectors.decisions[0] != (PublishDecision{Decision: Approved, Comment: "go", DecidedBy: testUser}) ||
		connectors.decisions[1] != (PublishDecision{Decision: Rejected, DecidedBy: testUser}) {
		t.Errorf("decisions %+v", connectors.decisions)
	}
	if connectors.called("decide pod-1 1 approved") != 1 || connectors.called("decide pod-1 2 rejected") != 1 || connectors.called("decide") != 2 {
		t.Errorf("calls %v", connectors.calls)
	}
	if got := agents.runsOf("after"); len(got) != 1 || show(got[0].Inputs) != "deliver=runs/"+podRun+"/deliver#1" {
		t.Errorf("after %+v", got)
	}
	var rec DecisionRecord
	if err := json.Unmarshal([]byte(store.text("runs/"+podRun+"/deliver.publish-1")), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Decision != Approved || rec.DecidedBy != testUser || rec.Step != "deliver.publish-1" || rec.Publish == nil || rec.Publish.N != 1 || !strings.HasPrefix(rec.Question, "Publish branch") {
		t.Errorf("record %+v", rec)
	}
	var res Result
	_ = env.GetWorkflowResult(&res)
	if res.Artifacts["deliver.publish-2"] != "runs/"+podRun+"/deliver.publish-2" {
		t.Errorf("artifacts %v", res.Artifacts)
	}
}

// backEdge is build -> check -> review, with the gate's rejections going back to build. The
// step beside is not on a path from build to the gate, and after runs once the gate approves.
func backEdge() *Definition {
	return &Definition{Name: "iterate", Steps: []Step{
		agentStep(buildStep),
		agentStep("check", buildStep),
		agentStep("beside", buildStep),
		{ID: "review", Service: GateService, Question: "Good enough?", DependsOn: []string{"check"}, OnReject: buildStep, MaxRejections: 2},
		agentStep("after", "review"),
	}}
}

func TestRejectionGoesBackToAnAgentStepAndTheStepsBetweenRunAgain(t *testing.T) {
	env, store, _, agents := podEnv(t)
	run := "runs/" + podRun
	env.RegisterDelayedCallback(func() {
		state := pendingState(t, env)
		if len(state.Gates) != 1 || state.Gates[0].Round != 1 || state.Gates[0].OnReject != buildStep || state.Gates[0].MaxRejections != 2 ||
			show(state.Gates[0].Inputs) != "check="+run+"/check#1" {
			t.Errorf("first round %+v", state.Gates)
		}
		// A rejection without a reason is ignored; the gate keeps waiting.
		env.SignalWorkflow(DecisionSignal, Decision{Step: "review", Decision: Rejected, DecidedBy: testUser})
		env.SignalWorkflow(DecisionSignal, Decision{Step: "review", Decision: Rejected, Comment: "the date is missing", DecidedBy: testUser})
	}, time.Second)
	env.RegisterDelayedCallback(func() {
		state := pendingState(t, env)
		if len(state.Gates) != 1 || state.Gates[0].Round != 2 || show(state.Gates[0].Inputs) != "check="+run+"/check#2" {
			t.Errorf("second round %+v", state.Gates)
		}
		value, err := env.QueryWorkflow(RoundsQuery)
		var rounds map[string]int
		if err != nil || value.Get(&rounds) != nil || len(rounds) != 2 || rounds["build"] != 2 || rounds["check"] != 2 {
			t.Errorf("rounds %v %v", rounds, err)
		}
		if len(agents.runsOf("after")) != 0 {
			t.Error("the step after the gate ran before the approval")
		}
		env.SignalWorkflow(DecisionSignal, Decision{Step: "review", Decision: Approved, DecidedBy: testUser})
	}, 2*time.Second)
	runPod(env, backEdge())
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	// Round 2 of the target: its normal inputs, then the decision record, its own previous
	// output, and the document the person was shown, all as they were in round 1.
	builds := agents.runsOf("build")
	if len(builds) != 2 || show(builds[0].Inputs) != "input="+run+"/input#1" {
		t.Fatalf("build runs %+v", builds)
	}
	want := "input=" + run + "/input#1 review=" + run + "/review.1#1 build=" + run + "/build.round-1#1 check=" + run + "/check.round-1#1"
	if got := show(builds[1].Inputs); got != want {
		t.Errorf("round 2 inputs\n got %s\nwant %s", got, want)
	}
	// The added items say what they are; the normal items carry no kind.
	added, _ := json.Marshal(builds[1].Inputs)
	if string(added) != `[{"source":"input","artifact":"`+run+`/input","round":1},`+
		`{"source":"review","artifact":"`+run+`/review.1","kind":"rejection","round":1},`+
		`{"source":"build","artifact":"`+run+`/build.round-1","kind":"previous","round":1},`+
		`{"source":"check","artifact":"`+run+`/check.round-1","kind":"reviewed","round":1}]` {
		t.Errorf("round 2 items %s", added)
	}
	if kinds, _ := json.Marshal(checks(agents)); strings.Contains(string(kinds), `"kind"`) {
		t.Errorf("a step between got an item with a kind: %s", kinds)
	}
	if builds[1].OutputArtifact != run+"/build" {
		t.Errorf("round 2 writes %s", builds[1].OutputArtifact)
	}
	var first DecisionRecord
	if err := json.Unmarshal([]byte(store.text(run+"/review.1")), &first); err != nil {
		t.Fatal(err)
	}
	if first.Decision != Rejected || first.Comment != "the date is missing" || first.Round != 1 || first.OnReject != buildStep {
		t.Errorf("first record %+v", first)
	}
	// The step between runs again on the new result; the step beside the path and the step
	// after the gate run once.
	checks := agents.runsOf("check")
	if len(checks) != 2 || show(checks[1].Inputs) != "build="+run+"/build#2" {
		t.Errorf("check runs %+v", checks)
	}
	if len(agents.runsOf("beside")) != 1 || len(agents.runsOf("after")) != 1 {
		t.Errorf("beside ran %d times, after %d times", len(agents.runsOf("beside")), len(agents.runsOf("after")))
	}
	// Nothing is overwritten: round 1 keeps its output, records, and evidence; the plain
	// names hold round 2 only.
	for id, content := range map[string]string{
		run + "/build.round-1":                               "build v1",
		run + "/build.round-1.run.json":                      "record of build v1",
		run + "/build.round-1.attempt-1.run.json":            "attempt of build v1",
		run + "/_evidence/build.round-1/attempt-1/system.md": "prompt of build v1",
		run + "/check.round-1":                               "check v1",
		run + "/check.round-1.run.json":                      "record of check v1",
		run + "/build":                                       "build v2",
		run + "/build.run.json":                              "record of build v2",
		run + "/_evidence/build/attempt-1/system.md":         "prompt of build v2",
		run + "/check":                                       "check v2",
		run + "/beside":                                      "beside v1",
	} {
		if got := store.text(id); got != content {
			t.Errorf("%s holds %q, want %q", id, got, content)
		}
	}
	if store.has(run+"/beside.round-1") || store.has(run+"/build.round-2") {
		t.Error("a step that did not run again was kept as a round")
	}
	var res Result
	_ = env.GetWorkflowResult(&res)
	if res.Rounds["build"] != 2 || res.Rounds["check"] != 2 || len(res.Rounds) != 2 || res.Artifacts["review"] != run+"/review" || res.Artifacts["build"] != run+"/build" {
		t.Errorf("result %+v", res)
	}
	var last DecisionRecord
	_ = json.Unmarshal([]byte(store.text(run+"/review")), &last)
	if last.Decision != Approved || last.Round != 2 {
		t.Errorf("last record %+v", last)
	}
}

func TestRejectionBeyondMaxRejectionsEndsTheRun(t *testing.T) {
	env, store, _, agents := podEnv(t)
	for round := 1; round <= 3; round++ {
		env.RegisterDelayedCallback(func() {
			env.SignalWorkflow(DecisionSignal, Decision{Step: "review", Decision: Rejected, Comment: fmt.Sprintf("no %d", round), DecidedBy: testUser})
		}, time.Duration(round)*time.Second)
	}
	runPod(env, backEdge())
	err := env.GetWorkflowError()
	if err == nil || !strings.Contains(err.Error(), `step "review" rejected 3 times, last by flo: no 3`) {
		t.Fatalf("error %v", err)
	}
	// Two rejections went back; the third ended the run and is the gate's own artifact.
	run := "runs/" + podRun
	if len(agents.runsOf("build")) != 3 || len(agents.runsOf("after")) != 0 {
		t.Errorf("build ran %d times", len(agents.runsOf("build")))
	}
	for _, id := range []string{run + "/review.1", run + "/review.2", run + "/review", run + "/build.round-1", run + "/build.round-2"} {
		if !store.has(id) {
			t.Errorf("%s is missing", id)
		}
	}
	if store.has(run+"/review.3") || store.has(run+"/build.round-3") {
		t.Error("the last rejection must not go back")
	}
	if got := show(agents.runsOf("build")[2].Inputs); got != "input="+run+"/input#1 review="+run+"/review.2#2 build="+run+"/build.round-2#2 check="+run+"/check.round-2#2" {
		t.Errorf("round 3 inputs %s", got)
	}
	if status, _, _ := metadataOf(t, store); status != RunFailed {
		t.Errorf("metadata status %q", status)
	}
}

func TestRejectionGoesBackToAnInteractiveStepAndReopensItsSession(t *testing.T) {
	env, store, _, agents := podEnv(t)
	const firstDraft = "first draft"
	run, session := "runs/"+podRun, "user-sessions/"+podRun+"/talk"
	ctx := context.Background()
	def := Definition{Name: "talks", Steps: []Step{
		{ID: "talk", Service: InteractiveService, Agent: "helper@v1"},
		agentStep("check", "talk"),
		{ID: "review", Service: GateService, DependsOn: []string{"talk", "check"}, OnReject: "talk"},
	}}
	env.RegisterDelayedCallback(func() {
		_ = store.Put(ctx, session+"/files/result.md", []byte(firstDraft), Meta{})
		env.SignalWorkflow(CompleteSignal, Completion{Step: "talk", File: "result.md", CompletedBy: testUser})
	}, time.Second)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(DecisionSignal, Decision{Step: "review", Decision: Rejected, Comment: "too short", DecidedBy: "ada"})
	}, 2*time.Second)
	env.RegisterDelayedCallback(func() {
		// The same session is open again, with the rejection and what was rejected in its files.
		state := pendingState(t, env)
		if len(state.Sessions) != 1 || state.Sessions[0].Session != session || len(state.Gates) != 0 {
			t.Errorf("after the rejection %+v", state)
			return
		}
		want := "input=" + run + "/input#1 review=" + run + "/review.1#1 talk=" + run + "/talk.round-1#1 check=" + run + "/check.round-1#1"
		if got := show(state.Sessions[0].Inputs); got != want {
			t.Errorf("session inputs\n got %s\nwant %s", got, want)
		}
		if got := store.text(session + "/files/rejection-1.md"); got != "# Rejection from \"review\" (round 1)\n\nRejected by: ada\n\ntoo short\n" {
			t.Errorf("rejection file %q", got)
		}
		if store.text(session+"/files/input-talk.md") != firstDraft || store.text(session+"/files/input-check.md") != "check v1" {
			t.Errorf("input files %q %q", store.text(session+"/files/input-talk.md"), store.text(session+"/files/input-check.md"))
		}
		if store.has(session+"/completed.json") || store.has(session+"/files/input-review.json") {
			t.Error("the session must be open, and the decision record is no input file")
		}
		if store.text(run+"/talk.round-1") != firstDraft {
			t.Errorf("kept output %q", store.text(run+"/talk.round-1"))
		}
		_ = store.Put(ctx, session+"/files/result.md", []byte("second draft"), Meta{})
		env.SignalWorkflow(CompleteSignal, Completion{Step: "talk", File: "result.md", CompletedBy: testUser})
	}, 3*time.Second)
	env.RegisterDelayedCallback(func() {
		state := pendingState(t, env)
		if len(state.Gates) != 1 || state.Gates[0].Round != 2 || show(state.Gates[0].Inputs) != "talk="+run+"/talk#2 check="+run+"/check#2" {
			t.Errorf("second review %+v", state.Gates)
		}
		env.SignalWorkflow(DecisionSignal, Decision{Step: "review", Decision: Approved, DecidedBy: "ada"})
	}, 4*time.Second)
	runPod(env, &def)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if store.text(run+"/talk") != "second draft" || store.text(run+"/talk.round-1") != firstDraft || len(agents.runsOf("check")) != 2 {
		t.Errorf("outputs %q %q, check ran %d times", store.text(run+"/talk"), store.text(run+"/talk.round-1"), len(agents.runsOf("check")))
	}
}

func TestRejectionGoesBackToAWorkflowStep(t *testing.T) {
	inner := Definition{Name: "inner", Steps: []Step{agentStep("deep")}}
	def := Definition{Name: "outer", Steps: []Step{
		{ID: "sub", Service: WorkflowService, Workflow: "inner"},
		{ID: "review", Service: GateService, DependsOn: []string{"sub"}, OnReject: "sub"},
	}}
	env, store, _, agents := podEnv(t, inner, def)
	run := "runs/" + podRun
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(DecisionSignal, Decision{Step: "review", Decision: Rejected, Comment: "again", DecidedBy: testUser})
	}, time.Second)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(DecisionSignal, Decision{Step: "review", Decision: Approved, DecidedBy: testUser})
	}, 2*time.Second)
	runPod(env, &def)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	// The nested run starts again with the rejection and its previous output as input; the
	// objects of its first run are kept under <step>.round-1.
	deep := agents.runsOf("deep")
	if len(deep) != 2 || show(deep[1].Inputs) != "input="+run+"/input#1 review="+run+"/review.1#1 sub="+run+"/sub.round-1/deep#1" {
		t.Fatalf("nested runs %+v", deep)
	}
	if store.text(run+"/sub.round-1/deep") != "deep v1" || store.text(run+"/sub.round-1/deep.run.json") != "record of deep v1" ||
		store.text(run+"/sub/deep") != "deep v2" || store.text(run+"/sub/deep.run.json") != "record of deep v2" {
		t.Errorf("kept %q %q, current %q", store.text(run+"/sub.round-1/deep"), store.text(run+"/sub.round-1/deep.run.json"), store.text(run+"/sub/deep"))
	}
}

func TestKeepRoundsKeepsOnlyTheObjectsOfTheStep(t *testing.T) {
	store := listStore{newSyncStore()}
	a := &Activities{Store: store}
	ctx := context.Background()
	for _, id := range []string{
		"runs/t/build", "runs/t/build.run.json", "runs/t/build.attempt-2.run.json", "runs/t/_evidence/build/attempt-2/policy.md",
		"runs/t/build.round-1", "runs/t/_evidence/build.round-1/attempt-1/system.md", "runs/t/builder", "runs/t/_evidence/builder/attempt-1/system.md",
	} {
		_ = store.Put(ctx, id, []byte(id), Meta{})
	}
	req := KeepRoundsRequest{TraceID: "t", Steps: []KeptStep{{Base: "runs/t/build", Round: 2, Keep: []string{"runs/t/build"}}}}
	// A retry finds the records already moved and changes nothing more.
	for i := 0; i < 2; i++ {
		if err := a.KeepRounds(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	for id, source := range map[string]string{
		"runs/t/build.round-2":                               "runs/t/build",
		"runs/t/build.round-2.run.json":                      "runs/t/build.run.json",
		"runs/t/build.round-2.attempt-2.run.json":            "runs/t/build.attempt-2.run.json",
		"runs/t/_evidence/build.round-2/attempt-2/policy.md": "runs/t/_evidence/build/attempt-2/policy.md",
		"runs/t/build":                                       "runs/t/build",
		"runs/t/build.round-1":                               "runs/t/build.round-1",
		"runs/t/builder":                                     "runs/t/builder",
		"runs/t/_evidence/builder/attempt-1/system.md":       "runs/t/_evidence/builder/attempt-1/system.md",
	} {
		if got := store.text(id); got != source {
			t.Errorf("%s holds %q", id, got)
		}
	}
	// The records leave the plain name, so the next run starts clean; the output stays.
	for _, id := range []string{"runs/t/build.run.json", "runs/t/build.attempt-2.run.json", "runs/t/_evidence/build/attempt-2/policy.md", "runs/t/build.round-2.round-1", "runs/t/builder.round-2"} {
		if store.has(id) {
			t.Errorf("%s must not exist", id)
		}
	}
}

func TestValidateDevPodStepsAndBackEdges(t *testing.T) {
	pod := podStep()
	command := Step{ID: "verify", Service: CommandService, Command: "./verify.sh", DependsOn: []string{"code"}}
	retry := command
	retry.OnReject = "code"
	stop := Step{ID: "stop", Service: DevPodStopService, DependsOn: []string{"verify"}}
	gate := func(target string, deps ...string) Step {
		return Step{ID: "review", Service: GateService, DependsOn: deps, OnReject: target}
	}
	change := func(s Step, edit func(*Step)) Step {
		edit(&s)
		return s
	}
	def := func(steps ...Step) *Definition { return &Definition{Name: "w", Steps: steps} }
	inner := Step{ID: "sub", Service: WorkflowService, Workflow: "inner"}
	talk := Step{ID: "talk", Service: InteractiveService, Agent: "helper@v1"}
	emptyPod := Step{ID: "pod", Service: DevPodService}
	for name, d := range map[string]*Definition{
		"pod":              def(pod, agentStep("code", "pod"), command, stop),
		"pinned full sha":  def(change(pod, func(s *Step) { s.SourceCommit = "0123456789abcdef0123456789abcdef01234567" }), agentStep("code", "pod"), command, stop),
		"pinned short sha": def(change(pod, func(s *Step) { s.SourceCommit = "AbCdEf1" }), agentStep("code", "pod"), command, stop),
		"empty pod":        def(emptyPod, agentStep("code", "pod"), command, stop),
		"named pod":        def(change(pod, func(s *Step) { s.Name = "payment-date"; s.WorkBranch = "agent/payment-date" }), agentStep("code", "pod")),
		"command retry":    def(pod, agentStep("code", "pod"), retry, stop),
		"command options":  def(pod, agentStep("code", "pod"), change(command, func(s *Step) { s.Timeout = "10m"; s.AllowFailure = true })),
		"back to agent":    def(pod, agentStep("code", "pod"), command, gate("code", "verify"), change(stop, func(s *Step) { s.DependsOn = []string{"review"} })),
		"back to workflow": def(inner, gate("sub", "sub")),
		"back to session":  def(talk, agentStep("code", "talk"), gate("talk", "code")),
		"max rejections":   def(agentStep("code"), change(gate("code", "code"), func(s *Step) { s.MaxRejections = 3 })),
		"node before both": def(work("a"), Step{ID: "collect", Service: MergeService, DependsOn: []string{"a"}}, agentStep("code", "collect"), gate("code", "code")),
	} {
		if err := Validate(d); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, tc := range map[string]struct {
		def  *Definition
		want string
	}{
		"two pods":              {def(pod, change(pod, func(s *Step) { s.ID = "second" }), agentStep("inspect", "pod", "second")), "explicit pods"},
		"bad repository":        {def(change(pod, func(s *Step) { s.Repository = "bad repo" })), "needs the repository"},
		"branches no repo":      {def(change(pod, func(s *Step) { s.Repository = "" })), "without a repository"},
		"source no repo":        {def(change(pod, func(s *Step) { s.Repository = ""; s.WorkBranch = "" })), "without a repository"},
		"commit no repo":        {def(change(emptyPod, func(s *Step) { s.SourceCommit = "0123456" })), "without a repository"},
		"work no repo":          {def(change(pod, func(s *Step) { s.Repository = ""; s.SourceBranch = "" })), "without a repository"},
		"no source branch":      {def(change(pod, func(s *Step) { s.SourceBranch = "" })), "needs a source_branch"},
		"commit without source": {def(change(pod, func(s *Step) { s.SourceBranch = ""; s.SourceCommit = "0123456" })), "needs a source_branch"},
		"commit too short":      {def(change(pod, func(s *Step) { s.SourceCommit = "012345" })), "7-64 character hexadecimal"},
		"commit too long":       {def(change(pod, func(s *Step) { s.SourceCommit = strings.Repeat("a", 65) })), "7-64 character hexadecimal"},
		"commit non hex":        {def(change(pod, func(s *Step) { s.SourceCommit = "HEAD~10" })), "7-64 character hexadecimal"},
		"commit branch name":    {def(change(pod, func(s *Step) { s.SourceCommit = "mainline" })), "7-64 character hexadecimal"},
		"commit on agent":       {def(change(agentStep("code"), func(s *Step) { s.SourceCommit = "0123456" })), "only a devpod step"},
		"commit on command":     {def(pod, agentStep("code", "pod"), change(command, func(s *Step) { s.SourceCommit = "0123456" })), "only a devpod step"},
		"no work branch":        {def(change(pod, func(s *Step) { s.WorkBranch = "" })), "needs a work_branch"},
		"bad placeholder":       {def(change(pod, func(s *Step) { s.WorkBranch = "agent/{run}" })), "needs a work_branch"},
		"work equals source":    {def(change(pod, func(s *Step) { s.WorkBranch = testSourceBranch })), "must differ from the source_branch"},
		"bad pod name":          {def(change(pod, func(s *Step) { s.Name = "my pod" })), "name"},
		"pod with agent":        {def(change(pod, func(s *Step) { s.Agent = "coder@v1" })), "takes only repository"},
		"empty protected":       {def(change(pod, func(s *Step) { s.Protected = []string{" "} })), "empty protected path"},
		"rule tool":             {def(change(pod, func(s *Step) { s.Rules = []Rule{{Tool: "read_file", Message: "no"}} })), "tool must be write_file, edit_file, or run_command"},
		"rule message":          {def(change(pod, func(s *Step) { s.Rules = []Rule{{Tool: "edit_file"}} })), "needs a message"},
		"rule expression":       {def(change(pod, func(s *Step) { s.Rules = []Rule{{Tool: "run_command", Matches: "(", Message: "no"}} })), "not a regular expression"},
		"pod after a merge":     {def(work("a"), Step{ID: "collect", Service: MergeService, DependsOn: []string{"a"}}, change(pod, func(s *Step) { s.DependsOn = []string{"collect"} })), `cannot come after the merge step "collect"`},
		"command no pod":        {def(agentStep("code"), command), "must depend on the devpod step"},
		"command beside pod":    {def(pod, agentStep("code"), command), "must depend on the devpod step"},
		"stop beside pod":       {def(pod, agentStep("code"), change(stop, func(s *Step) { s.DependsOn = []string{"code"} })), "must depend on the devpod step"},
		"command no command":    {def(pod, agentStep("code", "pod"), change(command, func(s *Step) { s.Command = " " })), "needs the command it runs"},
		"command too long":      {def(pod, agentStep("code", "pod"), change(command, func(s *Step) { s.Timeout = "11m" })), "must not be longer than"},
		"repository on agent":   {def(change(agentStep("code"), func(s *Step) { s.Repository = "claims-build" })), "only a devpod step"},
		"rules on agent":        {def(change(agentStep("code"), func(s *Step) { s.Rules = []Rule{{Tool: "edit_file", Message: "no"}} })), "only a devpod step"},
		"timeout_seconds agent": {def(change(agentStep("code"), func(s *Step) { s.TimeoutSeconds = 60 })), "only a devpod step"},
		"timeout_mode agent":    {def(change(agentStep("code"), func(s *Step) { s.TimeoutMode = "after_start" })), "only a devpod step"},
		"negative pod timeout":  {def(change(pod, func(s *Step) { s.TimeoutSeconds = -1 })), "timeout_seconds must be 1 or more"},
		"bad pod timeout mode":  {def(change(pod, func(s *Step) { s.TimeoutMode = "never" })), "timeout_mode"},
		"command on agent":      {def(change(agentStep("code"), func(s *Step) { s.Command = "ls" })), "only a command step"},
		"retry allowed failure": {def(pod, agentStep("code", "pod"), change(retry, func(s *Step) { s.AllowFailure = true })), "allow_failure"},
		"retry indirect":        {def(pod, agentStep("code", "pod"), agentStep("other", "code"), change(retry, func(s *Step) { s.DependsOn = []string{"other"} })), "direct agent"},
		"retry nonagent":        {def(pod, change(retry, func(s *Step) { s.OnReject = "pod"; s.DependsOn = []string{"pod"} })), "direct agent"},
		"retry fanout":          {def(pod, agentStep("code", "pod"), retry, agentStep("other", "code")), "also depends"},
		"allow on gate":         {def(Step{ID: "review", Service: GateService, AllowFailure: true}), "only a command step"},
		"limit without edge":    {def(agentStep("code"), Step{ID: "review", Service: GateService, DependsOn: []string{"code"}, MaxRejections: 2}), "only a gate step with on_reject"},
		"limit on agent":        {def(change(agentStep("code"), func(s *Step) { s.MaxRejections = 2 })), "only a gate step with on_reject"},
		"negative limit":        {def(agentStep("code"), change(gate("code", "code"), func(s *Step) { s.MaxRejections = -1 })), "max_rejections must be a positive whole number"},
		"back to unknown":       {def(agentStep("code"), gate("gone", "code")), "on_reject must name an agent, interactive, team, or workflow step"},
		"back to itself":        {def(agentStep("code"), gate("review", "code")), "on_reject must name an agent, interactive, team, or workflow step"},
		"back to no ancestor":   {def(agentStep("code"), agentStep("other"), gate("other", "code")), "on_reject must name an agent, interactive, team, or workflow step"},
		"back to plain step":    {def(work("code"), gate("code", "code")), "on_reject must name an agent, interactive, team, or workflow step"},
		"back to gate":          {def(Step{ID: "first", Service: GateService}, gate("first", "first")), "on_reject must name an agent, interactive, team, or workflow step"},
		"back to command":       {def(pod, agentStep("code", "pod"), command, gate("verify", "verify")), "on_reject must name an agent, interactive, team, or workflow step"},
		"back to pod":           {def(pod, agentStep("code", "pod"), gate("pod", "code")), "on_reject must name an agent, interactive, team, or workflow step"},
		"back to stop":          {def(pod, agentStep("code", "pod"), command, stop, gate("stop", "stop")), "on_reject must name an agent, interactive, team, or workflow step"},
		"back to merge": {
			def(work("a"), Step{ID: "collect", Service: MergeService, DependsOn: []string{"a"}}, agentStep("code", "collect"), gate("collect", "code")),
			"on_reject must name an agent, interactive, team, or workflow step",
		},
		"back to batch": {
			def(work("a"), Step{ID: "gather", Service: BatchService, Size: 1, DependsOn: []string{"a"}}, agentStep("code", "gather"), gate("gather", "code")),
			"on_reject must name an agent, interactive, team, or workflow step",
		},
		"pod between":  {def(agentStep("plan"), change(pod, func(s *Step) { s.DependsOn = []string{"plan"} }), agentStep("code", "pod"), gate("plan", "code")), `the devpod step "pod" lies between them`},
		"stop between": {def(pod, agentStep("code", "pod"), change(stop, func(s *Step) { s.DependsOn = []string{"code"} }), gate("code", "stop")), `the devpod-stop step "stop" lies between them`},
		"merge between": {
			def(agentStep("code"), Step{ID: "collect", Service: MergeService, DependsOn: []string{"code"}}, agentStep("sum", "collect"), gate("code", "sum")),
			`the merge step "collect" lies between them`,
		},
		"batch between": {
			def(agentStep("code"), Step{ID: "gather", Service: BatchService, Size: 1, DependsOn: []string{"code"}}, agentStep("sum", "gather"), gate("code", "sum")),
			`the batch step "gather" lies between them`,
		},
		"merge collects a step that runs again": {
			def(agentStep("code"), agentStep("check", "code"), gate("code", "check"), Step{ID: "collect", Service: MergeService, DependsOn: []string{"check"}}),
			`the merge step "collect" lies between them or collects a step that runs again`,
		},
	} {
		if err := ValidateWithLimits(tc.def, new(testOperationalLimits())); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v", name, err)
		}
	}
}

func TestWorkBranchName(t *testing.T) {
	for _, traceID := range []string{"019ab123-0001-7000-8000-000000000001", "019ab123-0001-7000-8000-000000000002"} {
		if got := WorkBranchName("agent/{trace_id}", traceID); got != "agent/"+traceID {
			t.Errorf("branch for %s = %s", traceID, got)
		}
	}
	if got := WorkBranchName("agent/payment-date-{trace_id}", podRun); got != podBranch {
		t.Errorf("full trace ID: %s", got)
	}
	if got := WorkBranchName("agent/{trace_id}/{trace_id}", "t1"); got != "agent/t1/t1" {
		t.Errorf("short trace ID: %s", got)
	}
}

func TestHTTPConnectorsSendTheRequestsOfTheContract(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+string(body)))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/devpods":
			_, _ = w.Write([]byte(`{"id":"pod-1","reused":true,"start_commit":"abc"}`))
		case strings.HasSuffix(r.URL.Path, "/exec"):
			_, _ = w.Write([]byte(`{"exit_code":2,"stdout":"out","stderr":"err"}`))
		case strings.HasSuffix(r.URL.Path, "/publish-requests"):
			_, _ = w.Write([]byte(`[{"n":1,"kind":"push","state":"pending"},{"n":2,"kind":"pull_request","title":"T","body":"B","state":"done","result":{"url":"x"}}]`))
		case r.URL.Path == "/api/devpods/gone":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"no such dev pod"}`))
		}
	}))
	defer srv.Close()
	c := HTTPConnectors{BaseURL: srv.URL, Client: srv.Client(), MaxBodyBytes: 1 << 20}
	ctx := context.Background()
	created, err := c.CreatePod(ctx, &CreatePod{Repository: "claims-build", SourceBranch: "main", WorkBranch: "agent/x", Name: "x", Run: "r1"})
	if err != nil || !reflect.DeepEqual(created, CreatedPod{ID: testPod, Reused: true, StartCommit: "abc"}) {
		t.Fatalf("create %+v %v", created, err)
	}
	if err = c.Hold(ctx, testPod, "r1"); err != nil {
		t.Fatal(err)
	}
	res, err := c.Exec(ctx, testPod, PodExec{Command: "./verify.sh", TimeoutSeconds: 300})
	if err != nil || res != (PodExecResult{ExitCode: 2, Stdout: "out", Stderr: "err"}) {
		t.Fatalf("exec %+v %v", res, err)
	}
	requests, err := c.PublishRequests(ctx, testPod, "r1")
	if err != nil || len(requests) != 2 || requests[1] != (PublishRequest{N: 2, Kind: PublishPullRequest, Title: "T", Body: "B", State: "done"}) {
		t.Fatalf("publish requests %+v %v", requests, err)
	}
	if err = c.DecidePublish(ctx, testPod, 2, &PublishDecision{Decision: Approved, Comment: "go", DecidedBy: testUser}); err != nil {
		t.Fatal(err)
	}
	if err = c.Release(ctx, testPod, "r1"); err != nil {
		t.Fatal(err)
	}
	if err = c.DeletePod(ctx, testPod); err != nil {
		t.Fatal(err)
	}
	var refused *ConnectorError
	if err = c.DeletePod(ctx, "gone"); err == nil || !strings.Contains(err.Error(), "no such dev pod") {
		t.Fatalf("missing pod: %v", err)
	} else if refused, _ = err.(*ConnectorError); refused == nil || refused.Status != http.StatusNotFound {
		t.Fatalf("missing pod error %#v", err)
	}
	want := []string{
		`POST /api/devpods {"repository":"claims-build","source_branch":"main","work_branch":"agent/x","name":"x","run":"r1"}`,
		`POST /api/devpods/pod-1/hold {"run":"r1"}`,
		`POST /api/devpods/pod-1/exec {"command":"./verify.sh","timeout_seconds":300}`,
		`GET /api/devpods/pod-1/publish-requests?run=r1`,
		`POST /api/devpods/pod-1/publish-requests/2/decision {"decision":"approved","comment":"go","decided_by":"flo"}`,
		`POST /api/devpods/pod-1/release {"run":"r1"}`,
		`DELETE /api/devpods/pod-1`,
		`DELETE /api/devpods/gone`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests\n got %s\nwant %s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestStopAndReleaseTreatAMissingPodAsDone(t *testing.T) {
	store := listStore{newSyncStore()}
	a := &Activities{Store: store, Connectors: missingPod{&fakeConnectors{}}}
	ctx := context.Background()
	if _, err := a.StopDevPod(ctx, StopDevPodRequest{TraceID: "t", Pod: testPod, Artifact: "runs/t/stop"}); err != nil || !store.has("runs/t/stop") {
		t.Fatalf("stop %v", err)
	}
	if err := a.ReleaseDevPod(ctx, ReleaseDevPodRequest{Pod: testPod, Run: "t"}); err != nil {
		t.Fatalf("release %v", err)
	}
	if _, err := (&Activities{Store: store}).RunCommand(ctx, &CommandRequest{Pod: testPod, Command: "ls"}); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("no connector service: %v", err)
	}
}

func TestCommandStepReceivesTheRunInputOnStandardInput(t *testing.T) {
	const input = "2025 day 1\n\n  it's \"raw\" $HOME `x`\n"
	env, store, connectors, _ := podEnv(t)
	artifact := "runs/" + podRun + "/input"
	if err := store.Put(context.Background(), artifact, []byte(input), Meta{Creator: "test", TraceID: podRun}); err != nil {
		t.Fatal(err)
	}
	runPod(env, &Definition{Name: "check", Steps: []Step{
		podStep(),
		{ID: "unpack", Service: CommandService, Command: "./unpack.sh", RunInput: true, DependsOn: []string{"pod"}},
	}})
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(input))
	if connectors.called("exec pod-1 base64 -d <<'RUN_INPUT' | (\n"+encoded+"\nRUN_INPUT\n./unpack.sh\n)") != 1 {
		t.Errorf("calls %q", connectors.calls)
	}
	// The step's document names the command of the step, not the data.
	if out := store.text("runs/" + podRun + "/unpack"); !strings.Contains(out, `"command": "./unpack.sh"`) {
		t.Errorf("command output %s", out)
	}
	gate := &Definition{Name: "check", Steps: []Step{{ID: "ask", Service: GateService, RunInput: true}}}
	if err := Validate(gate); err == nil || !strings.Contains(err.Error(), "run_input") {
		t.Errorf("run_input on a gate: %v", err)
	}
}

func TestCreateDevPodWithoutRepositorySkipsGitRevParse(t *testing.T) {
	store := listStore{newSyncStore()}
	connectors := &fakeConnectors{exec: map[string]PodExecResult{}}
	a := &Activities{Store: store, Connectors: connectors}
	res, err := a.CreateDevPod(context.Background(), &CreateDevPodRequest{
		TraceID:  podRun,
		Step:     "pod",
		Artifact: "runs/" + podRun + "/pod",
	})
	if err != nil {
		t.Fatalf("CreateDevPod without repository failed: %v", err)
	}
	if res.Pod.Repository != "" || res.Pod.SourceBranch != "" || res.Pod.SourceCommit != "" || res.Pod.WorkBranch != "" {
		t.Fatalf("unexpected git fields on empty pod: %+v", res.Pod)
	}
	if connectors.called("exec") != 0 {
		t.Fatalf("unexpected git rev-parse exec calls: %v", connectors.calls)
	}
}

func TestCreateDevPodForwardsSourceCommit(t *testing.T) {
	store := listStore{newSyncStore()}
	connectors := &fakeConnectors{exec: map[string]PodExecResult{}}
	a := &Activities{Store: store, Connectors: connectors}
	const wantCommit = "0123456789abcdef0123456789abcdef01234567"
	res, err := a.CreateDevPod(context.Background(), &CreateDevPodRequest{
		TraceID:      podRun,
		Step:         "pod",
		Repository:   "claims-build",
		SourceBranch: "main",
		SourceCommit: "  0123456789ABCDEF0123456789abcdef01234567 ",
		WorkBranch:   podBranch,
		Artifact:     "runs/" + podRun + "/pod",
		Metadata:     "runs/" + podRun + "/metadata.json",
	})
	if err != nil {
		t.Fatalf("CreateDevPod with source_commit failed: %v", err)
	}
	if len(connectors.created) != 1 || connectors.created[0].SourceCommit != wantCommit {
		t.Fatalf("created pod = %+v, want SourceCommit=%s", connectors.created, wantCommit)
	}
	if res.Pod.SourceCommit != wantCommit {
		t.Fatalf("pod metadata source_commit = %q, want %q", res.Pod.SourceCommit, wantCommit)
	}
	raw, err := store.Get(context.Background(), "runs/"+podRun+"/pod")
	var out DevPodOutput
	if err != nil || json.Unmarshal(raw, &out) != nil || out.SourceCommit != wantCommit {
		t.Fatalf("artifact = %q (%v), want source_commit=%q", string(raw), err, wantCommit)
	}
}

func TestResolveDevPodStepEventTemplatesAndReadOnlyValidation(t *testing.T) {
	def := &Definition{
		Name: "dev/pr-review",
		Steps: []Step{{
			ID:           "pod",
			Service:      DevPodService,
			Repository:   "{event.repository}",
			SourceBranch: "{event.head_branch}",
			SourceCommit: "{event.head_sha}",
			WorkBranch:   "pr-{event.pr_number}",
			ReadOnly:     true,
		}},
	}
	if err := Validate(def); err != nil {
		t.Fatalf("valid dynamic read_only step rejected: %v", err)
	}
	in := &Input{
		TraceID: "run-123",
		Intake: &IntakeInput{
			Event: json.RawMessage(`{"repository":"claims","source_branch":"feat/x","head_branch":"feat/x","base_branch":"main","pr_number":42,"head_sha":"0123456789abcdef"}`),
		},
	}
	resolved, err := resolveDevPodStep(&def.Steps[0], in)
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if resolved.Repository != "claims" || resolved.SourceBranch != "feat/x" || resolved.SourceCommit != "0123456789abcdef" || resolved.WorkBranch != "pr-42" || resolved.PRNumber != 42 {
		t.Fatalf("unexpected resolved step: %+v", resolved)
	}
	if _, err := resolveDevPodStep(&def.Steps[0], &Input{TraceID: "run-123"}); err == nil {
		t.Fatal("expected error when {event.*} step is started without intake event")
	}
	bad := Definition{
		Name:  "dev/bad",
		Steps: []Step{{ID: "pod", Service: DevPodService, Repository: "{event.unknown}", SourceBranch: "main", WorkBranch: "agent/{trace_id}"}},
	}
	if Validate(&bad) == nil {
		t.Fatal("expected unknown repository template to be rejected")
	}
}

func TestCreateDevPodHEADRecordsResolvedCommitHash(t *testing.T) {
	store := listStore{newSyncStore()}
	connectors := &fakeConnectors{exec: map[string]PodExecResult{}}
	a := &Activities{Store: store, Connectors: connectors}
	res, err := a.CreateDevPod(context.Background(), &CreateDevPodRequest{
		TraceID:      podRun,
		Step:         "pod",
		Repository:   "claims-build",
		SourceBranch: testSourceBranch,
		SourceCommit: "HEAD",
		WorkBranch:   podBranch,
		Artifact:     "runs/" + podRun + "/pod",
		Metadata:     "runs/" + podRun + "/metadata.json",
	})
	if err != nil {
		t.Fatalf("CreateDevPod with HEAD failed: %v", err)
	}
	if len(connectors.created) != 1 || connectors.created[0].SourceCommit != "" {
		t.Fatalf("created pod = %+v, want empty SourceCommit for HEAD", connectors.created)
	}
	if res.Pod.SourceCommit != testStartCommit {
		t.Fatalf("pod metadata source_commit = %q, want resolved %s", res.Pod.SourceCommit, testStartCommit)
	}
	raw, err := store.Get(context.Background(), "runs/"+podRun+"/pod")
	var out DevPodOutput
	if err != nil || json.Unmarshal(raw, &out) != nil || out.SourceCommit != testStartCommit || out.StartCommit != testStartCommit {
		t.Fatalf("artifact = %q (%v), want source_commit=%s start_commit=%s", string(raw), err, testStartCommit, testStartCommit)
	}
}

func TestResolveDevPodStepOverridesAndHEAD(t *testing.T) {
	step := Step{
		ID:           "pod",
		Service:      DevPodService,
		Repository:   "claims-build",
		SourceBranch: testSourceBranch,
		SourceCommit: "0123456",
		WorkBranch:   "agent/{trace_id}",
	}
	// Backtest / Re-run override replaces repo, branch, and commit.
	resolved, err := resolveDevPodStep(&step, &Input{
		TraceID: "t1",
		DevPodOverride: &DevPodOverride{
			Repository:   "other-repo",
			SourceBranch: "release/v2",
			SourceCommit: "ABCDEF1234567",
		},
	})
	if err != nil {
		t.Fatalf("override failed: %v", err)
	}
	if resolved.Repository != "other-repo" || resolved.SourceBranch != "release/v2" || resolved.SourceCommit != "abcdef1234567" || resolved.WorkBranch != "agent/t1" {
		t.Fatalf("unexpected resolved override: %+v", resolved)
	}
	// HEAD override clears pinned source_commit so git-helper checks out branch HEAD.
	resolvedHead, err := resolveDevPodStep(&step, &Input{
		TraceID:        "t2",
		DevPodOverride: &DevPodOverride{SourceCommit: "head"},
	})
	if err != nil {
		t.Fatalf("HEAD override failed: %v", err)
	}
	if resolvedHead.Repository != "claims-build" || resolvedHead.SourceBranch != testSourceBranch || resolvedHead.SourceCommit != "" {
		t.Fatalf("unexpected resolved HEAD: %+v", resolvedHead)
	}
	// Overrides can satisfy {event.*} templates without an intake event.
	eventStep := Step{
		ID:           "pod",
		Service:      DevPodService,
		Repository:   "{event.repository}",
		SourceBranch: "{event.source_branch}",
		SourceCommit: "{event.head_sha}",
		WorkBranch:   "agent/{trace_id}",
	}
	resolvedEvent, err := resolveDevPodStep(&eventStep, &Input{
		TraceID:        "t3",
		DevPodOverride: &DevPodOverride{Repository: "claims", SourceBranch: testSourceBranch, SourceCommit: "0123456"},
	})
	if err != nil || resolvedEvent.Repository != "claims" || resolvedEvent.SourceBranch != testSourceBranch || resolvedEvent.SourceCommit != "0123456" {
		t.Fatalf("event template override = %+v (%v)", resolvedEvent, err)
	}
}

func TestValidateDevPodOverride(t *testing.T) {
	withPod := &Definition{
		Name: "w",
		Steps: []Step{{
			ID: "pod", Service: DevPodService, Repository: "claims", SourceBranch: testSourceBranch, WorkBranch: "agent/{trace_id}",
		}},
	}
	withoutPod := &Definition{
		Name:  "plain",
		Steps: []Step{{ID: "a", Service: "agent", Agent: "a@v1"}},
	}
	if err := ValidateDevPodOverride(withPod, &DevPodOverride{Repository: "other", SourceBranch: "dev", SourceCommit: "HEAD"}); err != nil {
		t.Fatalf("valid HEAD override rejected: %v", err)
	}
	if err := ValidateDevPodOverride(withPod, &DevPodOverride{SourceCommit: "0123456789abcdef"}); err != nil {
		t.Fatalf("valid hash override rejected: %v", err)
	}
	if err := ValidateDevPodOverride(withoutPod, &DevPodOverride{SourceBranch: testSourceBranch}); err == nil {
		t.Fatal("expected error overriding workflow without devpod step")
	}
	if err := ValidateDevPodOverride(withPod, &DevPodOverride{SourceCommit: "not-a-hash"}); err == nil {
		t.Fatal("expected error for invalid source_commit override")
	}
	if err := ValidateDevPodOverride(withPod, &DevPodOverride{SourceBranch: "bad branch"}); err == nil {
		t.Fatal("expected error for invalid source_branch override")
	}
}

// missingPod answers every call about a pod with 404.
type missingPod struct{ *fakeConnectors }

func (missingPod) DeletePod(context.Context, string) error {
	return &ConnectorError{Status: http.StatusNotFound, Message: "no such dev pod"}
}

func (missingPod) Release(context.Context, string, string) error {
	return &ConnectorError{Status: http.StatusNotFound, Message: "no such dev pod"}
}

func (f *fakeConnectors) CleanupResource(_ context.Context, key, run, action string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note("%s %s %s", action, key, run)
	return nil
}
