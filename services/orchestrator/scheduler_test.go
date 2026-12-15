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
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

import "opensoftwarefactory/orchestrator/pipeline"

type schedMemStore struct {
	data         map[string][]byte
	meta         map[string]pipeline.Meta
	rev          map[string]int
	batchGetErr  error
	lastBatchIDs []string
	mu           sync.Mutex
}

func newSchedMemStore() *schedMemStore {
	return &schedMemStore{
		data: map[string][]byte{},
		meta: map[string]pipeline.Meta{},
		rev:  map[string]int{},
	}
}

func (m *schedMemStore) Put(_ context.Context, id string, data []byte, meta pipeline.Meta) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[id] = append([]byte{}, data...)
	m.meta[id] = meta
	m.rev[id]++
	return nil
}

func (m *schedMemStore) Get(_ context.Context, id string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.data[id]
	if !ok {
		return nil, pipeline.ErrNotFound
	}
	return append([]byte{}, data...), nil
}

func (m *schedMemStore) BatchGet(_ context.Context, ids []string) (map[string][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastBatchIDs = append([]string{}, ids...)
	if m.batchGetErr != nil {
		return nil, m.batchGetErr
	}
	out := make(map[string][]byte, len(ids))
	for _, id := range ids {
		if data, ok := m.data[id]; ok {
			out[id] = append([]byte{}, data...)
		}
	}
	return out, nil
}

func (m *schedMemStore) GetWithRevision(_ context.Context, id string) (data []byte, rev string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.data[id]
	if !ok {
		return nil, "", pipeline.ErrNotFound
	}
	return append([]byte{}, data...), strconv.Itoa(m.rev[id]), nil
}

func (m *schedMemStore) PutIfAbsent(_ context.Context, id string, data []byte, meta pipeline.Meta) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data[id]; ok {
		return "", pipeline.ErrPreconditionFailed
	}
	m.data[id] = append([]byte{}, data...)
	m.meta[id] = meta
	m.rev[id] = 1
	return "1", nil
}

func (m *schedMemStore) PutIfMatch(_ context.Context, id string, data []byte, meta pipeline.Meta, revision string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.rev[id]
	if !ok || strconv.Itoa(cur) != revision {
		return "", pipeline.ErrPreconditionFailed
	}
	m.data[id] = append([]byte{}, data...)
	m.meta[id] = meta
	m.rev[id] = cur + 1
	return strconv.Itoa(cur + 1), nil
}

func (m *schedMemStore) Delete(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, id)
	delete(m.meta, id)
	delete(m.rev, id)
	return nil
}

func (m *schedMemStore) List(_ context.Context, prefix string) (dirs, objects []string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	dirSet := map[string]bool{}
	for id := range m.data {
		if !strings.HasPrefix(id, prefix+"/") {
			continue
		}
		rest := strings.TrimPrefix(id, prefix+"/")
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			dirSet[rest[:slash]] = true
		} else {
			objects = append(objects, id)
		}
	}
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	sort.Strings(objects)
	return dirs, objects, nil
}

func (m *schedMemStore) TraceObjects(_ context.Context, trace string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ids []string
	for id, meta := range m.meta {
		if meta.TraceID == trace {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

type schedRunner struct {
	statuses map[string]RunStatus
	fakeRunner
}

func (r *schedRunner) Status(ctx context.Context, traceID string) (RunStatus, error) {
	if r.statuses != nil {
		if st, ok := r.statuses[traceID]; ok {
			return st, nil
		}
	}
	return r.fakeRunner.Status(ctx, traceID)
}

func newSchedulerTestHarness(t *testing.T, now time.Time, sqldbURL string) (*server, *schedMemStore, *schedRunner, *time.Time) {
	t.Helper()
	store := newSchedMemStore()
	runner := &schedRunner{statuses: map[string]RunStatus{}}
	limits := testOperationalLimits()
	wfStore := &workflowStore{
		blobs:  store,
		limits: limits,
		config: Config{Workflows: []pipeline.Definition{
			{
				Name: "ops/triage", Version: 1,
				Steps: []pipeline.Step{{ID: "plan", Service: "agent", Agent: "intake@v1"}},
			},
			{
				Name: "ops/triage", Version: 2,
				Steps: []pipeline.Step{{ID: "plan", Service: "agent", Agent: "intake@v1"}},
			},
		}},
	}
	clock := now.UTC()
	srv := &server{
		workflows: wfStore, blobs: store, runner: runner,
		logger:                slog.New(slog.NewJSONHandler(io.Discard, nil)),
		now:                   func() time.Time { return clock },
		httpClient:            http.DefaultClient,
		sqldbURL:              sqldbURL,
		maxBodyBytes:          1 << 20,
		metadataSchemaVersion: 1,
		sqldbTimeout:          5 * time.Second,
		registryTimeout:       10 * time.Second,
		limits:                limits,
	}
	sched := newSchedulerService(srv, store, schedulerSettings{
		TickInterval:      10 * time.Second,
		DueGraceWindow:    time.Minute,
		MaxHistoryEntries: 50,
	})
	sched.now = func() time.Time { return clock }
	srv.scheduler = sched
	return srv, store, runner, &clock
}

func TestCronParsingAndOccurrences(t *testing.T) {
	if _, err := parseCron(""); err == nil {
		t.Fatal("expected error for empty cron")
	}
	if _, err := parseCron("* * *"); err == nil {
		t.Fatal("expected error for 3-field cron")
	}
	if _, err := parseCron("60 * * * *"); err == nil {
		t.Fatal("expected error for out-of-range minute")
	}
	if _, err := parseCron("0 9-5 * * *"); err == nil {
		t.Fatal("expected error for inverted range")
	}
	if _, err := parseCron("*/0 * * * *"); err == nil {
		t.Fatal("expected error for zero step")
	}

	spec, err := parseCron("*/15 9-11 * jan-dec mon-fri")
	if err != nil {
		t.Fatalf("parseCron valid: %v", err)
	}
	loc, _ := time.LoadLocation("Europe/Berlin")
	if ams, amsErr := time.LoadLocation("Europe/Amsterdam"); amsErr != nil || ams == nil {
		t.Fatalf("load Europe/Amsterdam: %v", amsErr)
	}
	// Monday 2026-12-07 08:50 CET -> next should be 09:00 CET.
	start := time.Date(2026, 12, 7, 8, 50, 0, 0, loc)
	next := spec.nextN(loc, start, 3)
	if len(next) != 3 {
		t.Fatalf("nextN len = %d", len(next))
	}
	if got := next[0].In(loc).Format("15:04"); got != "09:00" {
		t.Fatalf("first occurrence = %s, want 09:00", got)
	}
	if got := next[1].In(loc).Format("15:04"); got != "09:15" {
		t.Fatalf("second occurrence = %s, want 09:15", got)
	}

	hourly, err := parseCron("@hourly")
	if err != nil {
		t.Fatal(err)
	}
	latest, ok := hourly.latestBetween(time.UTC, time.Date(2026, 12, 1, 7, 30, 0, 0, time.UTC), time.Date(2026, 12, 1, 9, 48, 0, 0, time.UTC))
	if !ok || !latest.Equal(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("latestBetween = (%v, %v), want 09:00Z", latest, ok)
	}

	// Standard Vixie DOM/DOW OR matching when both are restricted.
	orSpec, err := parseCron("0 12 15 * sun")
	if err != nil {
		t.Fatal(err)
	}
	if !orSpec.matches(time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)) {
		t.Fatal("expected 15th to match")
	}
	if !orSpec.matches(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)) {
		t.Fatal("expected Sunday to match")
	}
}

func TestSchedulerMissedSkipVsCatchupOneAndCooldown(t *testing.T) {
	// Start at 07:30Z, hourly schedule at :00, grace 1m, cooldown 30m from start.
	t0 := time.Date(2026, 12, 1, 7, 30, 0, 0, time.UTC)
	srv, store, runner, clock := newSchedulerTestHarness(t, t0, "")

	catchupSched := Schedule{
		ID: "s-catchup", Name: "Hourly catchup", Enabled: true,
		Workflow: "ops/triage", WorkflowVersion: 2,
		Cron: "0 * * * *", Timezone: "UTC",
		MissedPolicy: missedCatchupOne, OverlapPolicy: overlapSkip,
		Cooldown: "30m", CooldownFrom: cooldownFromStart, CooldownScope: cooldownScopeSchedule, CooldownIncludeFailed: true,
		Input: ScheduleInput{Mode: inputModePrompt, Prompt: "Hourly check"},
	}
	skipSched := Schedule{
		ID: "s-skip", Name: "Hourly skip", Enabled: true,
		Workflow: "ops/triage", WorkflowVersion: 2,
		Cron: "0 * * * *", Timezone: "UTC",
		MissedPolicy: missedSkip, OverlapPolicy: overlapSkip,
		Cooldown: "0s", CooldownFrom: cooldownFromStart, CooldownScope: cooldownScopeSchedule,
		Input: ScheduleInput{Mode: inputModeEmpty},
	}
	for _, s := range []Schedule{catchupSched, skipSched} {
		raw, _ := json.Marshal(s)
		if _, err := store.PutIfAbsent(t.Context(), scheduleObject(s.ID), raw, pipeline.Meta{Creator: "test"}); err != nil {
			t.Fatal(err)
		}
		st := ScheduleState{SchemaVersion: 1, ScheduleID: s.ID, LastCheckedAt: t0}
		if err := srv.scheduler.saveState(t.Context(), &st, "", false); err != nil {
			t.Fatal(err)
		}
	}

	// Simulate downtime from 07:30 until 09:48:10 (08:00 and 09:00 missed).
	*clock = time.Date(2026, 12, 1, 9, 48, 10, 0, time.UTC)
	srv.scheduler.tick(t.Context())

	if len(runner.started) != 1 {
		t.Fatalf("started runs after restart = %d, want 1 catchup run", len(runner.started))
	}
	catchupTrace := runner.started[0].TraceID
	if string(store.data["runs/"+catchupTrace+"/input"]) != "Hourly check" {
		t.Fatalf("catchup input = %q", store.data["runs/"+catchupTrace+"/input"])
	}
	var rec RunRecord
	_ = json.Unmarshal(store.data["runs/"+catchupTrace+"/run.json"], &rec)
	if rec.TriggerKind != triggerCatchup || rec.Source != "schedule:s-catchup" || rec.StartedBy != "scheduler" {
		t.Fatalf("unexpected run record: %+v", rec)
	}

	// Ensure catchup run finished fast so only cooldown (not overlap) blocks 10:00.
	runner.statuses[catchupTrace] = RunStatus{TraceID: catchupTrace, Status: "Completed", Started: *clock, Finished: clock.Add(time.Minute)}
	// Also keep skipSched state verified as skipped_missed.
	skipSt, _, _, _ := srv.scheduler.loadState(t.Context(), "s-skip")
	if skipSt.LastDecision != decisionSkippedMissed {
		t.Fatalf("skip schedule decision = %q, want skipped_missed", skipSt.LastDecision)
	}

	// Advance to 10:00:05 (11m55s after 09:48:10 catchup -> inside 30m cooldown for s-catchup, normal run for s-skip).
	*clock = time.Date(2026, 12, 1, 10, 0, 5, 0, time.UTC)
	srv.scheduler.tick(t.Context())

	if len(runner.started) != 2 {
		t.Fatalf("started runs at 10:00 = %d, want 2 (s-skip only; s-catchup skipped by cooldown)", len(runner.started))
	}
	if len(store.data["runs/"+runner.started[1].TraceID+"/input"]) != 0 {
		t.Fatalf("empty input expected for s-skip, got %q", store.data["runs/"+runner.started[1].TraceID+"/input"])
	}
	cSt, _, _, _ := srv.scheduler.loadState(t.Context(), "s-catchup")
	if cSt.LastDecision != decisionSkippedCooldown {
		t.Fatalf("s-catchup decision at 10:00 = %q, want skipped_cooldown", cSt.LastDecision)
	}
	if !cSt.LastRunAt.Equal(time.Date(2026, 12, 1, 9, 48, 10, 0, time.UTC)) {
		t.Fatalf("skipped cooldown must not alter LastRunAt: %v", cSt.LastRunAt)
	}

	// Advance to 11:00:05 (> 30m since 09:48:10 -> s-catchup fires normally).
	*clock = time.Date(2026, 12, 1, 11, 0, 5, 0, time.UTC)
	srv.scheduler.tick(t.Context())
	if len(runner.started) != 4 {
		t.Fatalf("started runs at 11:00 = %d, want 4", len(runner.started))
	}
}

func TestSchedulerCooldownFromFinishScopeAndFailureFilter(t *testing.T) {
	// Fake sqldb server returning runs for workflow and schedule scopes.
	var sqldbRuns []sqldbRunRow
	dbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		source := r.URL.Query().Get("source")
		wf := r.URL.Query().Get("workflow")
		var filtered []sqldbRunRow
		for _, row := range sqldbRuns {
			if source != "" && row.Source != source {
				continue
			}
			if wf != "" && row.Workflow != wf {
				continue
			}
			filtered = append(filtered, row)
		}
		writeJSON(w, http.StatusOK, map[string]any{"runs": filtered})
	}))
	defer dbSrv.Close()

	t0 := time.Date(2026, 12, 1, 9, 55, 0, 0, time.UTC)
	srv, store, runner, clock := newSchedulerTestHarness(t, t0, dbSrv.URL)

	// Schedule with cooldown_from=finish, cooldown_scope=workflow, cooldown_include_failed=false.
	sched := Schedule{
		ID: "s-wf", Name: "Workflow scoped", Enabled: true,
		Workflow: "ops/triage", WorkflowVersion: 2,
		Cron: "0 * * * *", Timezone: "UTC",
		MissedPolicy: missedSkip, OverlapPolicy: overlapAllow,
		Cooldown: "20m", CooldownFrom: cooldownFromFinish, CooldownScope: cooldownScopeWorkflow, CooldownIncludeFailed: false,
		Input: ScheduleInput{Mode: inputModeArtifact, ArtifactID: "tasks/daily/check.md", Template: "wrap"},
	}
	_ = store.Put(t.Context(), "tasks/daily/check.md", []byte("Audit repo"), pipeline.Meta{Creator: "flo"})
	_ = store.Put(t.Context(), "templates/tasks/wrap.md", []byte("Task:\n{{task}}"), pipeline.Meta{Creator: "flo"})
	raw, _ := json.Marshal(sched)
	_, _ = store.PutIfAbsent(t.Context(), scheduleObject(sched.ID), raw, pipeline.Meta{Creator: "test"})
	st := ScheduleState{SchemaVersion: 1, ScheduleID: sched.ID, LastCheckedAt: t0}
	_ = srv.scheduler.saveState(t.Context(), &st, "", false)

	// A manual run of ops/triage finished at 09:50 (10m ago), BUT failed -> ignored since cooldown_include_failed=false!
	sqldbRuns = []sqldbRunRow{
		{
			TraceID: "manual-fail", Workflow: "ops/triage", WorkflowVersion: 2,
			Started: "2026-12-01T09:45:00Z", Finished: "2026-12-01T09:50:00Z", Status: "Failed", Source: "",
		},
	}
	*clock = time.Date(2026, 12, 1, 10, 0, 5, 0, time.UTC)
	srv.scheduler.tick(t.Context())
	if len(runner.started) != 1 {
		t.Fatalf("expected run to start when prior failure is excluded from cooldown, got %d", len(runner.started))
	}
	gotInput := string(store.data["runs/"+runner.started[0].TraceID+"/input"])
	if gotInput != "Task:\nAudit repo" {
		t.Fatalf("artifact+template input = %q", gotInput)
	}

	// At 11:00, a manual Completed run finished at 10:50 (10m ago < 20m cooldown from finish) -> must skip!
	sqldbRuns = append([]sqldbRunRow{{
		TraceID: "manual-ok", Workflow: "ops/triage", WorkflowVersion: 2,
		Started: "2026-12-01T10:30:00Z", Finished: "2026-12-01T10:50:00Z", Status: "Completed", Source: "",
	}}, sqldbRuns...)
	*clock = time.Date(2026, 12, 1, 11, 0, 5, 0, time.UTC)
	srv.scheduler.tick(t.Context())
	if len(runner.started) != 1 {
		t.Fatalf("expected 11:00 tick to be skipped by workflow-scoped cooldown, got %d runs", len(runner.started))
	}
}

func TestSchedulerOverlapSkipAndClaimDedup(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 9, 59, 0, 0, time.UTC)
	srv, store, runner, clock := newSchedulerTestHarness(t, t0, "")

	sched := Schedule{
		ID: "s-overlap", Name: "Overlap test", Enabled: true,
		Workflow: "ops/triage", WorkflowVersion: 1,
		Cron: "* * * * *", Timezone: "UTC",
		MissedPolicy: missedSkip, OverlapPolicy: overlapSkip,
		Cooldown: "0s", CooldownFrom: cooldownFromStart, CooldownScope: cooldownScopeSchedule,
		Input: ScheduleInput{Mode: inputModeEmpty},
	}
	raw, _ := json.Marshal(sched)
	_, _ = store.PutIfAbsent(t.Context(), scheduleObject(sched.ID), raw, pipeline.Meta{Creator: "test"})
	_ = srv.scheduler.saveState(t.Context(), &ScheduleState{SchemaVersion: 1, ScheduleID: sched.ID, LastCheckedAt: t0}, "", false)

	// 10:00 starts run 1; mark it Running in runner.
	*clock = time.Date(2026, 12, 1, 10, 0, 5, 0, time.UTC)
	srv.scheduler.tick(t.Context())
	if len(runner.started) != 1 {
		t.Fatalf("started = %d, want 1", len(runner.started))
	}
	firstTrace := runner.started[0].TraceID
	runner.statuses[firstTrace] = RunStatus{TraceID: firstTrace, Status: "Running", Started: *clock}

	// 10:01 sees run 1 still Running -> skipped_overlap.
	*clock = time.Date(2026, 12, 1, 10, 1, 5, 0, time.UTC)
	srv.scheduler.tick(t.Context())
	if len(runner.started) != 1 {
		t.Fatalf("expected overlap skip while Running, got %d runs", len(runner.started))
	}
	st, _, _, _ := srv.scheduler.loadState(t.Context(), sched.ID)
	if st.LastDecision != decisionSkippedOverlap {
		t.Fatalf("decision = %q, want skipped_overlap", st.LastDecision)
	}

	// Simulate crash recovery where state cursor was not saved past 10:02, yet claim exists.
	due1002 := time.Date(2026, 12, 1, 10, 2, 0, 0, time.UTC)
	claimBytes, _ := json.Marshal(scheduleClaim{
		SchemaVersion: 1, ScheduleID: sched.ID, DueAt: due1002, TraceID: "already-claimed-trace", Kind: triggerScheduled, ClaimedAt: due1002,
	})
	claimID, err := scheduleClaimID(sched.ID, due1002)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = store.PutIfAbsent(t.Context(), claimID, claimBytes, pipeline.Meta{Creator: scheduleCreator})
	runner.statuses[firstTrace] = RunStatus{TraceID: firstTrace, Status: "Completed", Started: t0}
	*clock = time.Date(2026, 12, 1, 10, 2, 5, 0, time.UTC)
	srv.scheduler.tick(t.Context())
	if len(runner.started) != 1 {
		t.Fatalf("claim dedup failed: started = %d, want 1", len(runner.started))
	}
}

func TestScheduleHTTPAPIAndWorkflowRename(t *testing.T) {
	var sqldbRuns []sqldbRunRow
	dbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"runs": sqldbRuns})
	}))
	defer dbSrv.Close()

	t0 := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	srv, store, runner, _ := newSchedulerTestHarness(t, t0, dbSrv.URL)
	_ = store.Put(t.Context(), "tasks/ops/daily.md", []byte("Check health"), pipeline.Meta{Creator: "flo"})
	httpSrv := httptest.NewServer(srv.routes())
	defer httpSrv.Close()

	do := func(method, path string, body any) (int, []byte) {
		t.Helper()
		var r io.Reader = http.NoBody
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, httpSrv.URL+path, r)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Creator", "flo")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, data
	}

	// Preview endpoint.
	code, data := do(http.MethodPost, "/api/schedules/preview", map[string]any{"cron": "0 9 * * *", "timezone": "UTC", "count": 3})
	if code != http.StatusOK || !strings.Contains(string(data), "2026-12-01T09:00:00Z") {
		t.Fatalf("preview = %d %s", code, data)
	}
	if badCode, _ := do(http.MethodPost, "/api/schedules/preview", map[string]any{"cron": "bad", "timezone": "UTC"}); badCode != http.StatusUnprocessableEntity {
		t.Fatalf("bad preview = %d, want 422", badCode)
	}

	// Create schedule.
	createPayload := map[string]any{
		"name": "Daily triage", "enabled": false,
		"workflow": "ops/triage", "workflow_version": 2,
		"cron": "0 9 * * *", "timezone": "UTC",
		"missed_policy": "catchup_one", "overlap_policy": "skip",
		"cooldown": "15m", "cooldown_from": "start", "cooldown_scope": "schedule", "cooldown_include_failed": true,
		"input": map[string]any{"mode": "artifact", "artifact_id": "tasks/ops/daily.md"},
	}
	code, data = do(http.MethodPost, "/api/schedules", createPayload)
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, data)
	}
	var created ScheduleView
	_ = json.Unmarshal(data, &created)
	if created.ID == "" || created.Revision == "" {
		t.Fatalf("created = %+v", created)
	}

	// List & Get.
	code, data = do(http.MethodGet, "/api/schedules", nil)
	if code != http.StatusOK || !strings.Contains(string(data), created.ID) {
		t.Fatalf("list = %d %s", code, data)
	}
	code, _ = do(http.MethodGet, "/api/schedules/"+created.ID, nil)
	if code != http.StatusOK {
		t.Fatalf("get = %d", code)
	}

	// Stale revision rejected with 412; matching revision enables schedule.
	stale := created.Schedule
	stale.Revision = "wrong"
	if c, _ := do(http.MethodPut, "/api/schedules/"+created.ID, stale); c != http.StatusPreconditionFailed {
		t.Fatalf("stale put = %d, want 412", c)
	}
	update := created.Schedule
	update.Enabled = true
	code, data = do(http.MethodPut, "/api/schedules/"+created.ID, update)
	if code != http.StatusOK {
		t.Fatalf("update = %d %s", code, data)
	}

	// Manual Run now.
	code, data = do(http.MethodPost, "/api/schedules/"+created.ID+"/run", nil)
	if code != http.StatusAccepted {
		t.Fatalf("run now = %d %s", code, data)
	}
	var startedResp struct {
		TraceID string `json:"trace_id"`
	}
	_ = json.Unmarshal(data, &startedResp)
	if len(runner.started) != 1 || runner.started[0].TraceID != startedResp.TraceID {
		t.Fatalf("manual run did not start: %+v", runner.started)
	}

	// Merged schedule runs timeline (sqldb failure + manual run + skipped tick).
	_ = store.Put(t.Context(), "runs/"+startedResp.TraceID+"/metadata.json", []byte(`{"status":"failed","error":"agent timed out"}`), pipeline.Meta{Creator: "orchestrator"})
	sqldbRuns = []sqldbRunRow{{
		TraceID: startedResp.TraceID, Workflow: "ops/triage", WorkflowVersion: 2,
		Started: "2026-12-01T08:00:00Z", Finished: "2026-12-01T08:01:00Z", Status: "Failed",
		Source: "schedule:" + created.ID,
	}}
	code, data = do(http.MethodGet, "/api/schedules/"+created.ID+"/runs", nil)
	if code != http.StatusOK || !strings.Contains(string(data), startedResp.TraceID) || !strings.Contains(string(data), "agent timed out") {
		t.Fatalf("schedule runs = %d %s", code, data)
	}

	// Rename workflow updates schedule reference.
	code, _ = do(http.MethodPost, "/api/workflows/"+strings.ReplaceAll("ops/triage", "/", "%2F")+"/rename", map[string]string{"name": "ops/triage-renamed"})
	if code != http.StatusOK {
		t.Fatalf("rename workflow = %d", code)
	}
	_, data = do(http.MethodGet, "/api/schedules/"+created.ID, nil)
	if !strings.Contains(string(data), `"workflow":"ops/triage-renamed"`) {
		t.Fatalf("schedule was not updated after workflow rename: %s", data)
	}

	// Delete schedule.
	if c, _ := do(http.MethodDelete, "/api/schedules/"+created.ID, nil); c != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204", c)
	}
	if c, _ := do(http.MethodGet, "/api/schedules/"+created.ID, nil); c != http.StatusNotFound {
		t.Fatalf("get deleted = %d, want 404", c)
	}
}

func TestSchedulerValidationErrorPathsAndLifecycle(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	srv, store, runner, clock := newSchedulerTestHarness(t, t0, "")
	httpSrv := httptest.NewServer(srv.routes())
	defer httpSrv.Close()

	doRaw := func(method, path, rawBody string, headers map[string]string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, httpSrv.URL+path, strings.NewReader(rawBody))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// Validation rejections on POST /api/schedules.
	badPayloads := []string{
		`{bad`,
		`{"id":"cannot-set","name":"x","workflow":"ops/triage","workflow_version":1,"cron":"* * * * *"}`,
		`{"name":"","workflow":"ops/triage","workflow_version":1,"cron":"* * * * *"}`,
		`{"name":"x","workflow":"","workflow_version":0,"cron":"* * * * *"}`,
		`{"name":"x","workflow":"ops/triage","workflow_version":99,"cron":"* * * * *"}`,
		`{"name":"x","workflow":"ops/triage","workflow_version":1,"cron":"bad"}`,
		`{"name":"x","workflow":"ops/triage","workflow_version":1,"cron":"* * * * *","timezone":"Mars/Olympus"}`,
		`{"name":"x","workflow":"ops/triage","workflow_version":1,"cron":"* * * * *","missed_policy":"all"}`,
		`{"name":"x","workflow":"ops/triage","workflow_version":1,"cron":"* * * * *","overlap_policy":"queue"}`,
		`{"name":"x","workflow":"ops/triage","workflow_version":1,"cron":"* * * * *","cooldown":"-5m"}`,
		`{"name":"x","workflow":"ops/triage","workflow_version":1,"cron":"* * * * *","cooldown_from":"middle"}`,
		`{"name":"x","workflow":"ops/triage","workflow_version":1,"cron":"* * * * *","cooldown_scope":"global"}`,
		`{"name":"x","workflow":"ops/triage","workflow_version":1,"cron":"* * * * *","input":{"mode":"prompt","prompt":""}}`,
		`{"name":"x","workflow":"ops/triage","workflow_version":1,"cron":"* * * * *","input":{"mode":"artifact","artifact_id":"../bad"}}`,
		`{"name":"x","workflow":"ops/triage","workflow_version":1,"cron":"* * * * *","input":{"mode":"artifact","artifact_id":"tasks/missing.md"}}`,
		`{"name":"x","workflow":"ops/triage","workflow_version":1,"cron":"* * * * *","input":{"mode":"unknown"}}`,
		`{"name":"x","workflow":"ops/triage","workflow_version":1,"cron":"* * * * *","input":{"mode":"empty","template":"missing-tmpl"}}`,
	}
	for i, body := range badPayloads {
		code := doRaw(http.MethodPost, "/api/schedules", body, nil)
		if code != http.StatusBadRequest && code != http.StatusUnprocessableEntity {
			t.Fatalf("bad payload #%d got %d, want 400 or 422", i, code)
		}
	}

	// Invalid IDs & missing resources on GET/PUT/DELETE/RUN/RUNS.
	if c := doRaw(http.MethodGet, "/api/schedules/missing-id", "", nil); c != http.StatusNotFound {
		t.Fatalf("get missing = %d", c)
	}
	if c := doRaw(http.MethodDelete, "/api/schedules/missing-id", "", nil); c != http.StatusNotFound {
		t.Fatalf("delete missing = %d", c)
	}
	if c := doRaw(http.MethodPost, "/api/schedules/missing-id/run", "", nil); c != http.StatusNotFound {
		t.Fatalf("run missing = %d", c)
	}
	if c := doRaw(http.MethodGet, "/api/schedules/missing-id/runs", "", nil); c != http.StatusNotFound {
		t.Fatalf("runs missing = %d", c)
	}
	if c := doRaw(http.MethodPut, "/api/schedules/missing-id", `{"revision":"1"}`, nil); c != http.StatusNotFound {
		t.Fatalf("put missing = %d", c)
	}
	if c := doRaw(http.MethodPut, "/api/schedules/s1", `{"name":"x"}`, nil); c != http.StatusPreconditionFailed {
		t.Fatalf("put without revision = %d", c)
	}

	// Create valid prompt schedule with template, verify fallback /runs without sqldb, and test error paths on tick.
	_ = store.Put(t.Context(), "templates/tasks/header.md", []byte("Header only"), pipeline.Meta{Creator: "flo"})
	createCode := doRaw(http.MethodPost, "/api/schedules", `{"name":"Templated","enabled":false,"workflow":"ops/triage","workflow_version":1,"cron":"@daily","timezone":"UTC","input":{"mode":"prompt","prompt":"Go","template":"header"}}`, nil)
	if createCode != http.StatusCreated {
		t.Fatalf("create templated = %d", createCode)
	}
	schedules, err := srv.scheduler.loadSchedules(t.Context())
	if err != nil || len(schedules) != 1 {
		t.Fatalf("loadSchedules = %+v, %v", schedules, err)
	}
	sched := schedules[0]

	// Disabled schedule does not run on tick.
	*clock = time.Date(2026, 12, 2, 0, 0, 5, 0, time.UTC)
	srv.scheduler.tick(t.Context())
	if len(runner.started) != 0 {
		t.Fatalf("disabled schedule ran unexpectedly")
	}

	// Enable via PUT using If-Match header -> anchors LastCheckedAt and runs now + checks /runs fallback without sqldb.
	sched.Enabled = true
	rev := sched.Revision
	sched.Revision = ""
	rawSched, _ := json.Marshal(sched)
	if c := doRaw(http.MethodPut, "/api/schedules/"+sched.ID, string(rawSched), map[string]string{"If-Match": `"` + rev + `"`}); c != http.StatusOK {
		t.Fatalf("put enable with If-Match = %d", c)
	}
	if c := doRaw(http.MethodPost, "/api/schedules/"+sched.ID+"/run", "", nil); c != http.StatusAccepted {
		t.Fatalf("manual run = %d", c)
	}
	if got := string(store.data["runs/"+runner.started[0].TraceID+"/input"]); got != "Header only\n\nGo" {
		t.Fatalf("composed template without {{task}} = %q", got)
	}
	// Mark running and verify cooldown_from=finish blocks due tick while running.
	runner.statuses[runner.started[0].TraceID] = RunStatus{TraceID: runner.started[0].TraceID, Status: "Running", Started: *clock}
	if inCd, _ := cooldownForRun(runner.started[0].TraceID, "Running", *clock, time.Time{}, clock.Add(time.Minute), 10*time.Minute, cooldownFromFinish); !inCd {
		t.Fatal("expected running workflow to stay in cooldown when cooldown_from=finish")
	}
	if c := doRaw(http.MethodGet, "/api/schedules/"+sched.ID+"/runs", "", nil); c != http.StatusOK {
		t.Fatalf("fallback runs without sqldb = %d", c)
	}

	// Delete pinned workflow -> mark prior run completed so overlap passes and tick records missing workflow error.
	runner.statuses[runner.started[0].TraceID] = RunStatus{TraceID: runner.started[0].TraceID, Status: "Completed", Started: *clock, Finished: clock.Add(time.Second)}
	srv.workflows.config.Workflows = nil
	*clock = time.Date(2026, 12, 3, 0, 0, 5, 0, time.UTC)
	srv.scheduler.tick(t.Context())
	st, _, _, _ := srv.scheduler.loadState(t.Context(), sched.ID)
	if !strings.Contains(st.LastError, "not found") {
		t.Fatalf("expected missing pinned workflow error, got %q", st.LastError)
	}

	// Exercise scheduler.run loop start and clean context cancellation.
	runCtx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		srv.scheduler.run(runCtx)
		close(done)
	}()
	cancel()
	<-done

	// Verify withScheduler returns 503 when scheduler is nil.
	srv.scheduler = nil
	if c := doRaw(http.MethodGet, "/api/schedules", "", nil); c != http.StatusServiceUnavailable {
		t.Fatalf("nil scheduler = %d, want 503", c)
	}
}

func TestSchedulerEdgeCasesAndErrorRecovery(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	srv, store, _, clock := newSchedulerTestHarness(t, t0, "")
	httpSrv := httptest.NewServer(srv.routes())
	defer httpSrv.Close()

	// Preview rejects invalid count.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpSrv.URL+"/api/schedules/preview", strings.NewReader(`{"cron":"* * * * *","timezone":"UTC","count":99}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("invalid count preview = %d, want 422", resp.StatusCode)
	}

	// Broken cron in stored schedule records error once in ScheduleState.
	badSched := Schedule{
		ID: "s-bad", Name: "Broken cron", Enabled: true,
		Workflow: "ops/triage", WorkflowVersion: 1,
		Cron: "not-a-cron", Timezone: "UTC",
		MissedPolicy: missedSkip, OverlapPolicy: overlapSkip,
		Cooldown: "0s", CooldownFrom: cooldownFromStart, CooldownScope: cooldownScopeSchedule,
		Input: ScheduleInput{Mode: inputModeEmpty},
	}
	raw, _ := json.Marshal(badSched)
	_, _ = store.PutIfAbsent(t.Context(), scheduleObject(badSched.ID), raw, pipeline.Meta{Creator: "test"})
	_ = srv.scheduler.saveState(t.Context(), &ScheduleState{SchemaVersion: 1, ScheduleID: badSched.ID, LastCheckedAt: t0}, "", false)
	*clock = t0.Add(time.Minute)
	srv.scheduler.tick(t.Context())
	st, _, _, _ := srv.scheduler.loadState(t.Context(), badSched.ID)
	if st.LastDecision != decisionError || st.LastError == "" {
		t.Fatalf("expected stored bad cron error state, got %+v", st)
	}

	// Default template fallback & composeTemplate edge cases.
	if got := composeTemplate("Title", ""); got != "Title" {
		t.Fatalf("composeTemplate empty body = %q", got)
	}
	resolvedDefault, err := srv.scheduler.resolveInput(t.Context(), &ScheduleInput{Mode: inputModePrompt, Prompt: "Hello", Template: defaultTemplateName})
	if err != nil || string(resolvedDefault) != "Hello" {
		t.Fatalf("default template fallback = (%q, %v)", resolvedDefault, err)
	}

	// Zero tick_interval exits run immediately without panic.
	srv.scheduler.settings.TickInterval = 0
	srv.scheduler.run(t.Context())
}

func TestCronMacrosAndEdgeCases(t *testing.T) {
	for _, macro := range []string{"@daily", "@midnight", "@weekly", "@monthly", "@yearly", "@annually"} {
		if _, err := parseCron(macro); err != nil {
			t.Fatalf("macro %s failed: %v", macro, err)
		}
	}
	spec, err := parseCron("5-15/5 10 1,15 * 7")
	if err != nil {
		t.Fatalf("step range failed: %v", err)
	}
	if !spec.minutes[5] || !spec.minutes[10] || !spec.minutes[15] || spec.minutes[6] {
		t.Fatalf("unexpected minutes set: %+v", spec.minutes)
	}
	if !spec.dow[0] {
		t.Fatal("expected Sunday=7 to alias 0")
	}
	// latestBetween when after >= until returns false.
	if _, ok := spec.latestBetween(time.UTC, time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC), time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)); ok {
		t.Fatal("expected false when after == until")
	}
}

func TestLoadTimezoneHasNoDefault(t *testing.T) {
	for _, name := range []string{"", "  ", "Local", "Nowhere/City"} {
		if _, err := loadTimezone(name); err == nil {
			t.Errorf("loadTimezone(%q) accepted", name)
		}
	}
	loc, err := loadTimezone(" Europe/Amsterdam ")
	if err != nil || loc.String() != "Europe/Amsterdam" {
		t.Fatalf("loadTimezone = %v, %v", loc, err)
	}
}

func TestScheduleReadFromAPICanBeSentBack(t *testing.T) {
	srv, _, _, _ := newSchedulerTestHarness(t, time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC), "")
	httpSrv := httptest.NewServer(srv.routes())
	defer httpSrv.Close()
	call := func(method, path, body string, headers map[string]string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, httpSrv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(data)
	}
	code, created := call(http.MethodPost, "/api/schedules", `{"name":"Round trip","enabled":true,"workflow":"ops/triage","workflow_version":1,"cron":"0 9 * * 1","timezone":"Europe/Berlin","input":{"mode":"empty"}}`, nil)
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, created)
	}
	var view ScheduleView
	if err := json.Unmarshal([]byte(created), &view); err != nil {
		t.Fatal(err)
	}
	code, read := call(http.MethodGet, "/api/schedules/"+view.ID, "", nil)
	if code != http.StatusOK || !strings.Contains(read, `"next_due_at"`) || !strings.Contains(read, `"state"`) {
		t.Fatalf("get = %d %s", code, read)
	}
	edited := strings.Replace(read, `"enabled":true`, `"enabled":false`, 1)
	if code, body := call(http.MethodPut, "/api/schedules/"+view.ID, edited, nil); code != http.StatusOK || !strings.Contains(body, `"enabled":false`) {
		t.Fatalf("put of the GET body = %d %s", code, body)
	}
	_, read = call(http.MethodGet, "/api/schedules/"+view.ID, "", nil)
	var current ScheduleView
	_ = json.Unmarshal([]byte(read), &current)
	typo := fmt.Sprintf(`{"revision":%q,"name":"Round trip","extra_field":true,"workflow":"ops/triage","workflow_version":1,"cron":"0 9 * * 1","timezone":"Europe/Berlin","input":{"mode":"empty"}}`, current.Revision)
	if code, body := call(http.MethodPut, "/api/schedules/"+view.ID, typo, nil); code != http.StatusBadRequest || !strings.Contains(body, "extra_field") {
		t.Fatalf("put with a misspelled field = %d %s", code, body)
	}
}

func TestScheduleRunsPopulatesErrorsFromBlobstoreBatch(t *testing.T) {
	sqldbRuns := []sqldbRunRow{
		{TraceID: "run-failed", Workflow: "ops/triage", WorkflowVersion: 2, Started: "2026-12-01T08:04:00Z", Finished: "2026-12-01T08:05:00Z", Status: "Failed", Source: "schedule:s-batch"},
		{TraceID: "run-blocked", Workflow: "ops/triage", WorkflowVersion: 2, Started: "2026-12-01T08:03:00Z", Finished: "2026-12-01T08:04:00Z", Status: "Blocked", Source: "schedule:s-batch"},
		{TraceID: "run-completed", Workflow: "ops/triage", WorkflowVersion: 2, Started: "2026-12-01T08:02:00Z", Finished: "2026-12-01T08:03:00Z", Status: "Completed", Source: "schedule:s-batch"},
		{TraceID: "run-running", Workflow: "ops/triage", WorkflowVersion: 2, Started: "2026-12-01T08:01:00Z", Status: "Running", Source: "schedule:s-batch"},
		{TraceID: "run-missing-meta", Workflow: "ops/triage", WorkflowVersion: 2, Started: "2026-12-01T08:00:00Z", Finished: "2026-12-01T08:00:30Z", Status: "Failed", Source: "schedule:s-batch"},
	}
	dbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"runs": sqldbRuns})
	}))
	defer dbSrv.Close()

	srv, store, runner, _ := newSchedulerTestHarness(t, time.Date(2026, 12, 1, 8, 10, 0, 0, time.UTC), dbSrv.URL)
	runner.statuses["run-running"] = RunStatus{TraceID: "run-running", Status: "Running"}
	sched := Schedule{
		ID: "s-batch", Name: "Batch test", Enabled: true,
		Workflow: "ops/triage", WorkflowVersion: 2,
		Cron: "0 * * * *", Timezone: "UTC",
		MissedPolicy: missedSkip, OverlapPolicy: overlapSkip,
		Cooldown: "0s", CooldownFrom: cooldownFromStart, CooldownScope: cooldownScopeSchedule,
		Input: ScheduleInput{Mode: inputModeEmpty},
	}
	raw, _ := json.Marshal(sched)
	_, _ = store.PutIfAbsent(t.Context(), scheduleObject(sched.ID), raw, pipeline.Meta{Creator: "test"})
	_ = store.Put(t.Context(), "runs/run-failed/metadata.json", []byte(`{"status":"failed","error":"step crashed"}`), pipeline.Meta{Creator: "orchestrator"})
	_ = store.Put(t.Context(), "runs/run-blocked/metadata.json", []byte(`{"status":"blocked","error":"needs credentials"}`), pipeline.Meta{Creator: "orchestrator"})

	httpSrv := httptest.NewServer(srv.routes())
	defer httpSrv.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, httpSrv.URL+"/api/schedules/s-batch/runs", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var body struct {
		Runs []ScheduleRunItem `json:"runs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	gotErr := map[string]string{}
	for _, r := range body.Runs {
		gotErr[r.TraceID] = r.Error
	}
	if gotErr["run-failed"] != "step crashed" || gotErr["run-blocked"] != "needs credentials" || gotErr["run-completed"] != "" || gotErr["run-running"] != "" || gotErr["run-missing-meta"] != "" {
		t.Fatalf("unexpected errors = %+v", gotErr)
	}
	// Completed and Running runs must not be requested from blobstore.
	for _, id := range store.lastBatchIDs {
		if strings.Contains(id, "run-completed") || strings.Contains(id, "run-running") {
			t.Fatalf("unexpected batch ID %q in %v", id, store.lastBatchIDs)
		}
	}
}

func TestPopulateRunErrorsEdgeCases(t *testing.T) {
	// Nil store is a no-op.
	svcNil := &schedulerService{server: &server{}}
	items := []ScheduleRunItem{{TraceID: "run-1", Status: "Failed"}}
	svcNil.populateRunErrors(t.Context(), items)
	if items[0].Error != "" {
		t.Fatalf("expected empty error with nil store, got %q", items[0].Error)
	}

	// Empty traceID, existing error, running/completed status, and invalid traceID result in no batch fetch.
	store := newSchedMemStore()
	svc := &schedulerService{server: &server{}, store: store}
	skipItems := []ScheduleRunItem{
		{TraceID: "", Status: "Failed"},
		{TraceID: "run-preset", Status: "Failed", Error: "already set"},
		{TraceID: "run-running", Status: "Running"},
		{TraceID: "run-done", Status: "Completed"},
		{TraceID: "../escape", Status: "Failed"},
	}
	svc.populateRunErrors(t.Context(), skipItems)
	if len(store.lastBatchIDs) != 0 {
		t.Fatalf("expected no batch call, got %v", store.lastBatchIDs)
	}

	// Duplicate traceIDs share one batch ID; malformed JSON and empty error are ignored.
	const dupErr = "duplicate run failed"
	_ = store.Put(t.Context(), "runs/run-dup/metadata.json", []byte(`{"error":"`+dupErr+`"}`), pipeline.Meta{Creator: "test"})
	_ = store.Put(t.Context(), "runs/run-badjson/metadata.json", []byte(`{bad`), pipeline.Meta{Creator: "test"})
	_ = store.Put(t.Context(), "runs/run-noerr/metadata.json", []byte(`{"status":"failed"}`), pipeline.Meta{Creator: "test"})
	dupItems := []ScheduleRunItem{
		{TraceID: "run-dup", Status: "Failed"},
		{TraceID: "run-dup", Status: "Failed"},
		{TraceID: "run-badjson", Status: "Failed"},
		{TraceID: "run-noerr", Status: "Failed"},
	}
	svc.populateRunErrors(t.Context(), dupItems)
	if dupItems[0].Error != dupErr || dupItems[1].Error != dupErr {
		t.Fatalf("expected both duplicate items populated, got %+v", dupItems[:2])
	}
	if dupItems[2].Error != "" || dupItems[3].Error != "" {
		t.Fatalf("expected malformed/empty metadata to leave error blank, got %+v", dupItems[2:])
	}
	if len(store.lastBatchIDs) != 3 {
		t.Fatalf("expected deduplicated 3 batch IDs, got %v", store.lastBatchIDs)
	}

	// BatchGet error logs a warning and leaves items unchanged.
	var logBuf strings.Builder
	store.batchGetErr = errors.New("blobstore down")
	failSvc := &schedulerService{
		server: &server{logger: slog.New(slog.NewTextHandler(&logBuf, nil))},
		store:  store,
	}
	errItems := []ScheduleRunItem{{TraceID: "run-dup", Status: "Failed"}}
	failSvc.populateRunErrors(t.Context(), errItems)
	if errItems[0].Error != "" {
		t.Fatalf("expected empty error on batch failure, got %q", errItems[0].Error)
	}
	if !strings.Contains(logBuf.String(), "blobstore down") {
		t.Fatalf("expected warning log on batch failure, got %q", logBuf.String())
	}
}

func TestValidateScheduleInputAndCheckOverlap(t *testing.T) {
	store := newSchedMemStore()
	_ = store.Put(t.Context(), "templates/tasks/daily.md", []byte("Daily: {{task}}"), pipeline.Meta{Creator: "test"})
	_ = store.Put(t.Context(), "inputs/saved.txt", []byte("saved payload"), pipeline.Meta{Creator: "test"})

	svc := &schedulerService{server: &server{}, store: store}

	// Valid empty, prompt, and artifact inputs with template.
	if err := svc.validateScheduleInput(t.Context(), &ScheduleInput{Mode: inputModeEmpty, Template: "daily"}); err != nil {
		t.Fatalf("valid empty with template: %v", err)
	}
	if err := svc.validateScheduleInput(t.Context(), &ScheduleInput{Mode: inputModeArtifact, ArtifactID: "inputs/saved.txt"}); err != nil {
		t.Fatalf("valid artifact: %v", err)
	}

	// Invalid template name, missing template, missing prompt, invalid/missing artifact, unknown mode.
	badInputs := []ScheduleInput{
		{Mode: inputModeEmpty, Template: "../bad"},
		{Mode: inputModeEmpty, Template: "missing"},
		{Mode: inputModePrompt, Prompt: "   "},
		{Mode: inputModeArtifact, ArtifactID: "../bad"},
		{Mode: inputModeArtifact, ArtifactID: "inputs/missing.txt"},
		{Mode: "bogus"},
	}
	for _, in := range badInputs {
		inCopy := in
		if err := svc.validateScheduleInput(t.Context(), &inCopy); err == nil {
			t.Fatalf("expected validation error for %+v", in)
		}
	}

	// checkOverlap: sqldb reports running row, runner confirms Running vs Completed, and fallback to LastRunTrace.
	dbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"runs": []sqldbRunRow{{TraceID: "run-db-1", Status: runStateRunning}},
		})
	}))
	defer dbSrv.Close()

	srv, _, runner, _ := newSchedulerTestHarness(t, time.Date(2026, 12, 1, 8, 10, 0, 0, time.UTC), dbSrv.URL)
	sched := &Schedule{ID: "s-ov"}

	// Runner confirms run-db-1 is Running.
	runner.statuses["run-db-1"] = RunStatus{TraceID: "run-db-1", Status: runStateRunning}
	if trace, active := srv.scheduler.checkOverlap(t.Context(), sched, &ScheduleState{}); !active || trace != "run-db-1" {
		t.Fatalf("expected active run-db-1, got (%q, %v)", trace, active)
	}

	// Runner says run-db-1 is Completed, but LastRunTrace is still Running.
	runner.statuses["run-db-1"] = RunStatus{TraceID: "run-db-1", Status: pipeline.RunCompleted}
	runner.statuses["run-last"] = RunStatus{TraceID: "run-last", Status: runStateRunning}
	if trace, active := srv.scheduler.checkOverlap(t.Context(), sched, &ScheduleState{LastRunTrace: "run-last"}); !active || trace != "run-last" {
		t.Fatalf("expected active run-last, got (%q, %v)", trace, active)
	}

	// Runner has no status for run-db-1 (returns error) -> trusts sqldb Running row.
	delete(runner.statuses, "run-db-1")
	if trace, active := srv.scheduler.checkOverlap(t.Context(), sched, &ScheduleState{}); !active || trace != "run-db-1" {
		t.Fatalf("expected fallback active run-db-1, got (%q, %v)", trace, active)
	}
}
