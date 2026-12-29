package pipeline

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestWorkspaceSelection(t *testing.T) {
	for _, tc := range []struct{ fields, problem string }{
		{`"pods":["web","api"]`, ""},
		{`"pods":[]`, ""},
		{`"pods":["api"]`, ""},
		{`"pods":["web","web"]`, "duplicate"},
		{`"pods":["other"]`, "other"},
		{`"pods":null`, "null"},
		{`"max_attempts":1`, "pods"},
	} {
		raw := `{"name":"test/pair","steps":[{"id":"web","service":"devpod"},{"id":"api","service":"devpod"},{"id":"inspect","service":"agent","agent":"test/pod-reader@v1","depends_on":["web","api"],` + tc.fields + `}]}`
		var d Definition
		err := json.Unmarshal([]byte(raw), &d)
		if err == nil {
			err = Validate(&d)
		}
		if tc.problem != "" {
			if err == nil || !strings.Contains(err.Error(), tc.problem) {
				t.Errorf("%s: got %v, want %s", tc.fields, err, tc.problem)
			}
		} else if err != nil {
			t.Errorf("%s: %v", tc.fields, err)
		} else if b, e := json.Marshal(d); e != nil || !strings.Contains(string(b), tc.fields) {
			t.Errorf("lost %s: %s (%v)", tc.fields, b, e)
		}
	}
}

const (
	webAlias    = "web"
	apiAlias    = "api"
	testWebRepo = "test-web"
	testAPIRepo = "test-api"
)

func TestWorkspaceJoinAndSubset(t *testing.T) {
	web, api := podStep(), podStep()
	web.ID, web.Repository = webAlias, testWebRepo
	api.ID, api.Repository = apiAlias, testAPIRepo
	inspect := agentStep("inspect", webAlias, apiAlias)
	inspect.Pods = Aliases{apiAlias, webAlias}
	review := agentStep("review", "inspect")
	review.Pods = Aliases{webAlias}
	def := Definition{Name: "test/pair", Steps: []Step{web, api, inspect, review}}
	env, store, c, a := podEnv(t)
	runPod(env, &def)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	calls := a.runsOf("inspect")
	if len(calls) != 1 || len(calls[0].Pods) != 2 || calls[0].Pods[0].PodID != "pod-test-api" || calls[0].Pods[1].PodID != "pod-test-web" || len(calls[0].Inputs) != 1 || calls[0].Inputs[0].Artifact != "runs/"+podRun+"/input" {
		t.Fatalf("inspect %+v", calls)
	}
	got := a.runsOf("review")
	if len(got) != 1 || len(got[0].Inputs) != 2 || len(got[0].Pods) != 1 || got[0].Pods[0].Alias != webAlias || strings.Contains(store.text(got[0].ManifestRef), "test-api") {
		t.Fatalf("review %+v", got)
	}
	var manifest WorkspaceManifest
	if err := json.Unmarshal([]byte(store.text("runs/"+podRun+"/workspaces.json")), &manifest); err != nil || len(manifest.Pods) != 2 || manifest.Pods[0].Alias != webAlias || manifest.Pods[1].Alias != apiAlias || c.called("release ") != 2 {
		t.Fatalf("manifest %+v err %v calls %v", manifest, err, c.calls)
	}
}

func TestWorkspaceFixtures(t *testing.T) {
	raw, err := os.ReadFile("../../../fixtures/factory/orchestrator/test.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Workflows []Definition `json:"workflows"`
	}
	if err = json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	for i := range fixture.Workflows {
		d := &fixture.Workflows[i]
		if !UsesWorkspaces(d) {
			continue
		}
		if err = Validate(d); err != nil {
			t.Errorf("%s v%d: %v", d.Name, d.Version, err)
		}
		if err = ValidateWriters(d, func(ref string) bool {
			return strings.Contains(ref, "writer") || strings.Contains(ref, "publisher") || strings.Contains(ref, "script")
		}); err != nil {
			t.Errorf("%s: %v", d.Name, err)
		}
	}
	if err = ValidateSet(fixture.Workflows); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceReplayBijection(t *testing.T) {
	a := SourceKey{"root", webAlias, "default"}
	b := SourceKey{"root/child", "build", "lib"}
	c := SourceKey{"root", "frontend", "default"}
	record := func(k SourceKey, v string) RecordedSource {
		return RecordedSource{SourceOverride: SourceOverride{SourceKey: k, Repository: v, SourceBranch: "main", SourceCommit: strings.Repeat("a", 40)}, Provider: "gitlab", RemoteID: v}
	}
	old := []RecordedSource{record(a, webAlias), record(b, apiAlias)}
	keys := []SourceKey{b, c}
	rename := SourceMapping{From: a, To: c}
	override := SourceOverride{SourceKey: b, SourceCommit: "HEAD"}
	got, err := ReplaySources(old, keys, []SourceMapping{rename}, []SourceOverride{override})
	if err != nil || got[0].SourceCommit != "HEAD" || got[1] != record(c, webAlias) {
		t.Fatalf("%+v %v", got, err)
	}
	for _, bad := range [][]SourceMapping{nil, {rename, rename}, {{From: b, To: c}}, {rename, {From: c, To: b}}} {
		if _, err = ReplaySources(old, keys, bad, nil); err == nil {
			t.Errorf("accepted mapping %v", bad)
		}
	}
	if _, err = ReplaySources(old, keys, []SourceMapping{rename}, []SourceOverride{override, override}); err == nil {
		t.Error("duplicate override accepted")
	}
	old[1].SourceCommit = ""
	if _, err = ReplaySources(old, keys, []SourceMapping{rename}, nil); err == nil {
		t.Error("missing SHA accepted")
	}
}

func TestWorkspaceConflictAndStopOrder(t *testing.T) {
	pod := podStep()
	writer := agentStep("writer", "pod")
	reader := agentStep("reader", "pod")
	stop := Step{ID: "stop", Service: DevPodStopService, DependsOn: []string{"reader"}}
	d := Definition{Name: "test/conflict", Steps: []Step{pod, writer, reader}}
	writes := func(ref string) bool { return ref == writer.Agent }
	if ValidateWriters(&d, writes) == nil {
		t.Fatal("unordered mutation")
	}
	if err := ValidateWriters(&d, func(string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	d.Steps = append(d.Steps, stop)
	if Validate(&d) == nil {
		t.Fatal("early stop")
	}
	d.Steps[2].DependsOn = []string{"writer"}
	if err := ValidateWriters(&d, writes); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceTeamAllowsMultipleWritersOnSharedPod(t *testing.T) {
	pod := podStep()
	team := Step{
		ID:        "solve",
		Service:   TeamService,
		Agent:     "test/lead@v1",
		Agents:    []string{"test/writer-a@v1", "test/writer-b@v1"},
		DependsOn: []string{"pod"},
	}
	reader := agentStep("reader", "pod")
	d := Definition{Name: "test/team-writers", Steps: []Step{pod, team}}
	allWrite := func(string) bool { return true }
	if err := ValidateWriters(&d, allWrite); err != nil {
		t.Fatalf("team with multiple writers on one pod should be allowed: %v", err)
	}
	// The team still counts as a writer when checked against sibling steps.
	d.Steps = append(d.Steps, reader)
	if err := ValidateWriters(&d, func(ref string) bool { return ref != reader.Agent }); err == nil {
		t.Fatal("unordered sibling reader alongside writing team was accepted")
	}
	d.Steps[2].DependsOn = []string{"solve"}
	if err := ValidateWriters(&d, func(ref string) bool { return ref != reader.Agent }); err != nil {
		t.Fatalf("ordered reader after writing team should be allowed: %v", err)
	}
}

func TestWorkspaceNestedManifestOrderAndIsolation(t *testing.T) {
	web, api, lib := podStep(), podStep(), podStep()
	web.ID, web.Repository = webAlias, testWebRepo
	api.ID, api.Repository = apiAlias, testAPIRepo
	lib.ID, lib.Repository = "lib", "test-lib"
	child := Definition{Name: "test/child", Version: 1, Steps: []Step{lib, agentStep("inspect", "lib")}}
	child.Steps[1].Pods = Aliases{apiAlias, "lib"}
	parent := Definition{Name: "test/parent", Steps: []Step{web, api, {ID: "child", Service: WorkflowService, Workflow: "test/child@v1", DependsOn: []string{apiAlias}, Pods: Aliases{apiAlias}}, agentStep("review", webAlias, "child")}}
	parent.Steps[3].Pods = Aliases{webAlias, apiAlias}
	env, store, connector, agents := podEnv(t, child)
	runPod(env, &parent)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	var manifest WorkspaceManifest
	if err := json.Unmarshal([]byte(store.text(RunPrefix(podRun)+"/workspaces.json")), &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Pods) != 3 || manifest.Pods[2].Execution != "root/child" || manifest.Pods[2].Alias != "lib" {
		t.Fatalf("manifest %+v", manifest)
	}
	for step, expected := range map[string]string{"inspect": "api,lib", "review": "web,api"} {
		calls := agents.runsOf(step)
		if len(calls) != 1 || len(calls[0].Pods) != 2 || calls[0].Pods[0].Alias+","+calls[0].Pods[1].Alias != expected {
			t.Fatalf("%s calls %+v", step, calls)
		}
	}
	if connector.called("hold ") != 3 || connector.called("release ") != 3 {
		t.Fatalf("holds %v", connector.calls)
	}
}

func TestWorkspaceRecordRetryIsImmutable(t *testing.T) {
	store := &conditionalMemory{data: map[string][]byte{}}
	a := Activities{Conditional: store, Store: store}
	record := WorkspaceRecord{Ref: RunPrefix(podRun) + "/workspaces.json", Manifest: WorkspaceManifest{TraceID: podRun, SchemaVersion: 1, Creator: teamCreator}, Children: []string{RunPrefix(podRun) + "/nested/workspaces.json"}}
	if err := a.RecordWorkspaces(t.Context(), &record); err == nil || len(store.data) != 0 {
		t.Fatal("published partial aggregate")
	}
	record.Children = nil
	if err := a.RecordWorkspaces(t.Context(), &record); err != nil {
		t.Fatal(err)
	}
	if err := a.RecordWorkspaces(t.Context(), &record); err != nil {
		t.Fatal(err)
	}
	before := string(store.data[record.Ref])
	record.Manifest.Step = "changed"
	if err := a.RecordWorkspaces(t.Context(), &record); err == nil || string(store.data[record.Ref]) != before {
		t.Fatal("conflicting retry replaced manifest")
	}
}

func TestWorkspacePublicationTargetsAndReceipts(t *testing.T) {
	web, api := podStep(), podStep()
	web.ID, web.Repository = webAlias, testWebRepo
	api.ID, api.Repository = apiAlias, testAPIRepo
	publisher := agentStep("publisher", webAlias, "api")
	publisher.Pods = Aliases{webAlias, "api"}
	inspector := agentStep("inspector", "publisher")
	inspector.Pods = publisher.Pods
	def := Definition{Name: "test/publish", Steps: []Step{web, api, publisher, inspector}}
	env, store, c, agents := podEnv(t)
	c.byPod = map[string][]PublishRequest{}
	for _, alias := range publisher.Pods {
		c.byPod["pod-test-"+alias] = []PublishRequest{{N: 1, Kind: PublishPullRequest, State: PublishPending, Revision: "digest-" + alias, Checkout: "default", Repository: "test-" + alias, WorkBranch: "work/" + alias}}
	}
	var first string
	for i, alias := range publisher.Pods {
		env.RegisterDelayedCallback(func() {
			gates := pendingState(t, env).Gates
			if len(gates) != 1 || gates[0].Publish == nil {
				t.Fatalf("gates %+v", gates)
			}
			gate := gates[0]
			if gate.Step == first || gate.Publish.PodAlias != alias || gate.Publish.Revision != "digest-"+alias || gate.Publish.N != 1 {
				t.Errorf("gate %+v", gate)
			}
			verdict := Approved
			if i == 0 {
				first = gate.Step
				verdict = Rejected
			} else {
				env.SignalWorkflow(DecisionSignal, Decision{Step: first, Decision: Approved, DecidedBy: testUser})
			}
			env.SignalWorkflow(DecisionSignal, Decision{Step: gate.Step, Decision: verdict, DecidedBy: testUser})
		}, time.Duration(i+1)*time.Second)
	}
	runPod(env, &def)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	calls := agents.runsOf("inspector")
	if len(calls) != 1 || len(calls[0].Inputs) != 4 || len(c.decisions) != 2 || c.called("decide pod-test-api 1 approved") != 1 || c.called("decide pod-test-web 1 rejected") != 1 {
		t.Fatalf("calls %+v, connector %v", calls, c.calls)
	}
	for i, item := range calls[0].Inputs[2:] {
		raw := store.text(item.Artifact)
		if strings.Contains(raw, "pod-test-") || strings.Contains(raw, "requests/42") != (i == 1) || !strings.Contains(raw, "digest-"+publisher.Pods[i]) {
			t.Errorf("invalid receipt %s", raw)
		}
	}
}

func TestWorkspaceChildAfterStopHasNoImplicitAccess(t *testing.T) {
	child := Definition{Name: "test/after-stop", Version: 1, Steps: []Step{agentStep("inspect")}}
	def := Definition{Name: "test/stop", Steps: []Step{
		podStep(),
		{ID: "finish", Service: DevPodStopService, DependsOn: []string{"pod"}},
		{ID: "child", Service: WorkflowService, Workflow: "test/after-stop@v1", DependsOn: []string{"finish", "pod"}},
	}}
	env, _, _, agents := podEnv(t, child)
	runPod(env, &def)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	calls := agents.runsOf("inspect")
	if len(calls) != 1 || calls[0].DevPod != "" || len(calls[0].Pods) > 0 {
		t.Fatalf("stopped alias escaped: %+v", calls)
	}
	def.Steps[2].Pods = Aliases{"pod"}
	if err := Validate(&def); err == nil {
		t.Fatal("explicit access to stopped pod")
	}
}

func TestWorkspaceStopsByOwnershipExactlyOnce(t *testing.T) {
	web, api := podStep(), podStep()
	web.ID, web.Repository, web.StopOnExit = webAlias, testWebRepo, true
	api.ID, api.Repository, api.StopOnExit = apiAlias, testAPIRepo, true
	stop := Step{ID: "finish", Service: DevPodStopService, PodAlias: "api", DependsOn: []string{webAlias, apiAlias}}
	def := Definition{Name: "test/ownership", Steps: []Step{web, api, stop}}
	env, store, c, _ := podEnv(t)
	runPod(env, &def)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{webAlias, apiAlias} {
		if c.called("stop "+podRun+"/root/"+alias+"/1 "+podRun) != 1 {
			t.Fatalf("ownership calls %v", c.calls)
		}
	}
	if c.called("delete ") != 0 || c.called("release ") != 0 || !strings.Contains(store.text(RunPrefix(podRun)+"/finish"), "stopped") {
		t.Fatalf("extra cleanup or missing stop artifact: %v", c.calls)
	}
}

func TestWorkspaceEventCannotFallThroughToHEAD(t *testing.T) {
	step := Step{ID: "event", Service: DevPodService, Repository: "{event.repository}", SourceBranch: "{event.source_branch}", SourceCommit: "{event.head_sha}", ReadOnly: true}
	for _, sha := range []string{"", "HEAD", "abcdef0", strings.Repeat("a", 40)} {
		event := map[string]string{"repository": "test-api", "instance_id": "test-api", "remote_id": "42", "provider_instance": "https://git.example", "kind": "gitlab", "source_branch": "feature", "head_sha": sha}
		raw, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		resolved, resolveErr := resolveDevPodStep(&step, &Input{Intake: &IntakeInput{Event: raw}})
		if len(sha) == 40 {
			if resolveErr != nil || resolved.Repository != testAPIRepo || resolved.SourceCommit != sha || resolved.SourceBranch != "feature" {
				t.Fatalf("resolved %+v: %v", resolved, resolveErr)
			}
		} else if resolveErr == nil {
			t.Errorf("accepted missing or unresolved event commit %q", sha)
		}
	}
}

func TestWorkspaceRejectionRetainsOriginalManifestKeys(t *testing.T) {
	store := listStore{newSyncStore()}
	base := RunPrefix(podRun) + "/writer"
	a := Activities{Store: store}
	for _, suffix := range []string{"", ".workspace-1", ".workspace-1.input"} {
		if err := store.Put(t.Context(), base+suffix, []byte("original"), Meta{TraceID: podRun, Creator: teamCreator}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.KeepRounds(t.Context(), KeepRoundsRequest{TraceID: podRun, Steps: []KeptStep{{Base: base, Round: 1}}}); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{".workspace-1", ".workspace-1.input"} {
		if store.text(base+suffix) != "original" || store.text(base+".round-1"+suffix) != "" {
			t.Errorf("moved generation-scoped artifact %s", suffix)
		}
	}
	if store.text(base+".round-1") != "original" {
		t.Fatal("first output lost")
	}
}
