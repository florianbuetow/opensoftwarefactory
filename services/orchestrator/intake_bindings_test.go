package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

import "opensoftwarefactory/orchestrator/pipeline"

type memIntakeStore struct {
	objects map[string]memBlob
	listErr error
	getErr  error
	putErr  error
	delErr  error
	mu      sync.Mutex
	seq     int
}

type memBlob struct {
	rev  string
	data []byte
}

func newMemIntakeStore() *memIntakeStore {
	return &memIntakeStore{objects: map[string]memBlob{}}
}

func (m *memIntakeStore) Put(_ context.Context, id string, data []byte, _ pipeline.Meta) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.putErr != nil {
		return m.putErr
	}
	m.seq++
	m.objects[id] = memBlob{data: append([]byte(nil), data...), rev: fmt.Sprintf("r%d", m.seq)}
	return nil
}

func (m *memIntakeStore) Get(_ context.Context, id string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getErr != nil {
		return nil, m.getErr
	}
	b, ok := m.objects[id]
	if !ok {
		return nil, pipeline.ErrNotFound
	}
	return append([]byte(nil), b.data...), nil
}

func (m *memIntakeStore) GetWithRevision(_ context.Context, id string) (data []byte, rev string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getErr != nil {
		return nil, "", m.getErr
	}
	b, ok := m.objects[id]
	if !ok {
		return nil, "", pipeline.ErrNotFound
	}
	return append([]byte(nil), b.data...), b.rev, nil
}

func (m *memIntakeStore) PutIfAbsent(_ context.Context, id string, data []byte, _ pipeline.Meta) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.putErr != nil {
		return "", m.putErr
	}
	if _, exists := m.objects[id]; exists {
		return "", pipeline.ErrPreconditionFailed
	}
	m.seq++
	rev := fmt.Sprintf("r%d", m.seq)
	m.objects[id] = memBlob{data: append([]byte(nil), data...), rev: rev}
	return rev, nil
}

func (m *memIntakeStore) PutIfMatch(_ context.Context, id string, data []byte, _ pipeline.Meta, revision string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.putErr != nil {
		return "", m.putErr
	}
	b, exists := m.objects[id]
	if !exists || b.rev != revision {
		return "", pipeline.ErrPreconditionFailed
	}
	m.seq++
	rev := fmt.Sprintf("r%d", m.seq)
	m.objects[id] = memBlob{data: append([]byte(nil), data...), rev: rev}
	return rev, nil
}

func (m *memIntakeStore) List(_ context.Context, prefix string) (dirs, objects []string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.listErr != nil {
		return nil, nil, m.listErr
	}
	want := strings.TrimSuffix(prefix, "/") + "/"
	var ids []string
	for id := range m.objects {
		if strings.HasPrefix(id, want) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return nil, ids, nil
}

func (m *memIntakeStore) Delete(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.delErr != nil {
		return m.delErr
	}
	delete(m.objects, id)
	return nil
}

type fakeIntakeJetStream struct {
	streams     map[string]*fakeIntakeStream
	consumers   map[string]*fakeIntakeConsumer
	streamErr   error
	consumerErr error
	deleteErr   error
	mu          sync.Mutex
}

func newFakeIntakeJS() *fakeIntakeJetStream {
	return &fakeIntakeJetStream{
		streams:   map[string]*fakeIntakeStream{},
		consumers: map[string]*fakeIntakeConsumer{},
	}
}

func (f *fakeIntakeJetStream) Stream(_ context.Context, name string) (jetstream.Stream, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.streamErr != nil {
		return nil, f.streamErr
	}
	st, ok := f.streams[name]
	if !ok {
		return nil, jetstream.ErrStreamNotFound
	}
	return st, nil
}

func (f *fakeIntakeJetStream) Consumer(_ context.Context, _, name string) (jetstream.Consumer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.consumerErr != nil {
		return nil, f.consumerErr
	}
	c, ok := f.consumers[name]
	if !ok {
		return nil, jetstream.ErrConsumerNotFound
	}
	return c, nil
}

func (f *fakeIntakeJetStream) DeleteConsumer(_ context.Context, _, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if _, ok := f.consumers[name]; !ok {
		return jetstream.ErrConsumerNotFound
	}
	delete(f.consumers, name)
	return nil
}

type fakeIntakeStream struct {
	jetstream.Stream
	js          *fakeIntakeJetStream
	info        *jetstream.StreamInfo
	infoErr     error
	createErr   error
	lastCreated jetstream.ConsumerConfig
}

func (s *fakeIntakeStream) Info(_ context.Context, _ ...jetstream.StreamInfoOpt) (*jetstream.StreamInfo, error) {
	if s.infoErr != nil {
		return nil, s.infoErr
	}
	return s.info, nil
}

func (s *fakeIntakeStream) CreateConsumer(_ context.Context, cfg jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	if s.createErr != nil {
		return nil, s.createErr
	}
	s.lastCreated = cfg
	c := &fakeIntakeConsumer{info: &jetstream.ConsumerInfo{}}
	if s.js != nil && cfg.Durable != "" {
		s.js.mu.Lock()
		s.js.consumers[cfg.Durable] = c
		s.js.mu.Unlock()
	}
	return c, nil
}

type fakeIntakeConsumer struct {
	jetstream.Consumer
	info     *jetstream.ConsumerInfo
	infoErr  error
	fetchErr error
	batch    *fakeIntakeBatch
}

func (c *fakeIntakeConsumer) Info(_ context.Context) (*jetstream.ConsumerInfo, error) {
	if c.infoErr != nil {
		return nil, c.infoErr
	}
	if c.info == nil {
		return &jetstream.ConsumerInfo{}, nil
	}
	return c.info, nil
}

func (c *fakeIntakeConsumer) Fetch(_ int, _ ...jetstream.FetchOpt) (jetstream.MessageBatch, error) {
	if c.fetchErr != nil {
		return nil, c.fetchErr
	}
	if c.batch == nil {
		return newFakeIntakeBatch(nil, nil), nil
	}
	b := c.batch
	c.batch = nil
	return b, nil
}

type fakeIntakeMsg struct {
	jetstream.Msg
	ackErr    error
	nakErr    error
	termErr   error
	doubleErr error
	data      []byte
	acked     bool
	doubleAck bool
	nacked    bool
	termed    bool
}

func (m *fakeIntakeMsg) Data() []byte { return m.data }
func (m *fakeIntakeMsg) Ack() error   { m.acked = true; return m.ackErr }
func (m *fakeIntakeMsg) DoubleAck(_ context.Context) error {
	m.doubleAck = true
	return m.doubleErr
}
func (m *fakeIntakeMsg) NakWithDelay(_ time.Duration) error { m.nacked = true; return m.nakErr }
func (m *fakeIntakeMsg) Term() error                        { m.termed = true; return m.termErr }

type fakeIntakeBatch struct {
	ch  chan jetstream.Msg
	err error
}

func newFakeIntakeBatch(msgs []*fakeIntakeMsg, err error) *fakeIntakeBatch {
	ch := make(chan jetstream.Msg, len(msgs))
	for _, msg := range msgs {
		ch <- msg
	}
	close(ch)
	return &fakeIntakeBatch{ch: ch, err: err}
}

func (b *fakeIntakeBatch) Messages() <-chan jetstream.Msg { return b.ch }
func (b *fakeIntakeBatch) Error() error                   { return b.err }

func doIntakeReq(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader = http.NoBody
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func newTestIntakeServer(blobs intakeBlobStore, js intakeJetStream, submit func(context.Context, *intakeRunRequest) (intakeRunResult, int, error)) (*intakeService, http.Handler) {
	if submit == nil {
		submit = func(_ context.Context, req *intakeRunRequest) (intakeRunResult, int, error) {
			return intakeRunResult{TraceID: "0123456789abcdef0123456789abcdef", Workflow: req.Workflow, WorkflowVersion: req.WorkflowVersion}, http.StatusAccepted, nil
		}
	}
	svc := newIntakeService(blobs, js, submit, slog.New(slog.NewTextHandler(io.Discard, nil)), "FACTORY_WORKFLOW_EVENTS", "GITHUB_EVENTS", "INTEGRATION_EVENTS", 1<<20, intakeSettings{TickInterval: time.Second, AckWait: 30 * time.Second, FetchBatchSize: 32, FetchMaxWait: 100 * time.Millisecond})
	s := &server{intake: svc, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return svc, s.routes()
}

func TestBindingValidationAcrossSources(t *testing.T) {
	b := IntakeBinding{ID: "quality", Name: "Quality", Source: "factory", SourceWorkflows: []string{"apps/source"}, Outcomes: []string{"completed"}, Workflow: "judges/score", WorkflowVersion: 2}
	if err := validateBinding(&b); err != nil {
		t.Fatal(err)
	}
	b.WorkflowVersion = 0
	if err := validateBinding(&b); err == nil {
		t.Fatal("unpinned destination accepted")
	}
	b.WorkflowVersion = 2
	b.SourceWorkflows = nil
	if err := validateBinding(&b); err == nil {
		t.Fatal("implicit source filter accepted")
	}

	gh := IntakeBinding{
		ID: "gh-mentions", Name: "GH Mentions", Source: "github",
		Workflow: "apps/fix", WorkflowVersion: 1,
		GitHub: &GitHubIntakeFilter{Repositories: []string{"claims"}, EventTypes: []string{"mention.factory"}},
	}
	if err := validateBinding(&gh); err != nil {
		t.Fatalf("valid github binding rejected: %v", err)
	}
	gh.GitHub.EventTypes = []string{"not.an.event"}
	if err := validateBinding(&gh); err == nil {
		t.Fatal("invalid github event type accepted")
	}

	for source, eventType := range map[string]string{
		"linear":     "issue.created",
		"jira":       "issue.transitioned",
		"confluence": "page.updated",
		"slack":      "mention",
		"telegram":   "command",
		"discord":    "thread.created",
		"twitch":     "chat.command",
	} {
		ib := IntakeBinding{
			ID: source + "-trigger", Name: source + " trigger", Source: source,
			Workflow: "apps/fix", WorkflowVersion: 1,
			Integration: &IntegrationIntakeFilter{Instances: []string{source + "-main"}, EventTypes: []string{eventType}},
		}
		if err := validateBinding(&ib); err != nil {
			t.Fatalf("valid %s binding rejected: %v", source, err)
		}
		ib.Integration.EventTypes = []string{"bad.event"}
		if err := validateBinding(&ib); err == nil {
			t.Fatalf("invalid %s event type accepted", source)
		}
		ib.Integration.EventTypes = []string{eventType}
		ib.Integration.Instances = []string{"BAD INSTANCE"}
		if err := validateBinding(&ib); err == nil {
			t.Fatalf("invalid %s instance id accepted", source)
		}
	}

	badSource := b
	badSource.Source = "unknown"
	if err := validateBinding(&badSource); err == nil {
		t.Fatal("unknown source accepted")
	}
}

func TestBindingCycleDetectionUsesFullGroupedNames(t *testing.T) {
	existing := []IntakeBinding{{ID: "one", SourceWorkflows: []string{"apps/a"}, Workflow: "apps/b"}}
	if !createsCycle(existing, &IntakeBinding{ID: "two", SourceWorkflows: []string{"apps/b"}, Workflow: "apps/a"}) {
		t.Fatal("two-binding cycle not detected")
	}
	if createsCycle(existing, &IntakeBinding{ID: "two", SourceWorkflows: []string{"other/b"}, Workflow: "apps/a"}) {
		t.Fatal("basename collision treated as same grouped workflow")
	}
}

func TestIntegrationBindingMatchingAndBotSuppression(t *testing.T) {
	b := IntakeBinding{
		ID: "twitch-cmds", Source: "twitch", Workflow: "ops/triage", WorkflowVersion: 1,
		Integration: &IntegrationIntakeFilter{
			Instances:     []string{"twitch-main"},
			EventTypes:    []string{"chat.command"},
			Scopes:        []string{"#mychannel"},
			AllowedRoles:  []string{"broadcaster", "moderator"},
			CommandPrefix: "!factory",
		},
	}
	validEv := &integrationIntakeEvent{
		SchemaVersion: 1,
		EventID:       "twitch:twitch-main:msg-1",
		Kind:          "twitch",
		InstanceID:    "twitch-main",
		EventType:     "chat.command",
		Actor:         integrationEventActor{ID: "u1", Name: "mod1", Roles: []string{"moderator"}},
		Target:        integrationEventTarget{Channel: "#mychannel"},
		Body:          "!factory fix tests",
	}
	if !integrationBindingMatches(&b, validEv) {
		t.Fatal("expected moderator twitch command to match")
	}
	botEv := *validEv
	botEv.Actor.IsBot = true
	if integrationBindingMatches(&b, &botEv) {
		t.Fatal("bot event must be ignored by default")
	}
	viewerEv := *validEv
	viewerEv.Actor.Roles = []string{"viewer"}
	if integrationBindingMatches(&b, &viewerEv) {
		t.Fatal("unprivileged viewer matched moderator-only binding")
	}
	otherChannel := *validEv
	otherChannel.Target.Channel = "#other"
	if integrationBindingMatches(&b, &otherChannel) {
		t.Fatal("wrong channel matched scoped binding")
	}
	wrongPrefix := *validEv
	wrongPrefix.Body = "!other cmd"
	if integrationBindingMatches(&b, &wrongPrefix) {
		t.Fatal("wrong command prefix matched")
	}

	slackBinding := IntakeBinding{
		ID: "slack-mentions", Source: "slack", Workflow: "ops/triage", WorkflowVersion: 1,
		Integration: &IntegrationIntakeFilter{
			Instances:     []string{"slack-eng"},
			EventTypes:    []string{"mention"},
			MentionHandle: "@factory",
		},
	}
	slackEv := &integrationIntakeEvent{
		SchemaVersion: 1, EventID: "slack:slack-eng:1700.1", Kind: "slack", InstanceID: "slack-eng", EventType: "mention",
		Body: "hey @factory please check",
	}
	if !integrationBindingMatches(&slackBinding, slackEv) {
		t.Fatal("slack mention did not match")
	}
	slackEv.Body = "```\n@factory inside code\n```"
	if integrationBindingMatches(&slackBinding, slackEv) {
		t.Fatal("code-fenced mention should not match")
	}
}

func TestIntakeBindingCRUDAndErrors(t *testing.T) {
	blobs := newMemIntakeStore()
	js := newFakeIntakeJS()
	js.streams["FACTORY_WORKFLOW_EVENTS"] = &fakeIntakeStream{js: js, info: &jetstream.StreamInfo{State: jetstream.StreamState{LastSeq: 5}}}
	js.streams["INTEGRATION_EVENTS"] = &fakeIntakeStream{js: js, info: &jetstream.StreamInfo{State: jetstream.StreamState{LastSeq: 10}}}
	_, h := newTestIntakeServer(blobs, js, nil)

	if rec := doIntakeReq(t, h, http.MethodGet, "/api/intake/bindings", ""); rec.Code != 200 {
		t.Fatalf("empty list=%d", rec.Code)
	}
	if rec := doIntakeReq(t, h, http.MethodGet, "/api/intake/bindings/missing", ""); rec.Code != 404 {
		t.Fatalf("missing get=%d", rec.Code)
	}
	if rec := doIntakeReq(t, h, http.MethodGet, "/api/intake/bindings/missing/status", ""); rec.Code != 404 {
		t.Fatalf("missing status=%d", rec.Code)
	}
	if rec := doIntakeReq(t, h, http.MethodPut, "/api/intake/bindings/b1", "{bad"); rec.Code != 400 {
		t.Fatalf("bad json=%d", rec.Code)
	}
	if rec := doIntakeReq(t, h, http.MethodPut, "/api/intake/bindings/b1", `{"name":""}`); rec.Code != 422 {
		t.Fatalf("invalid=%d", rec.Code)
	}

	valid := `{"name":"Score","source":"factory","source_workflows":["apps/a"],"outcomes":["completed"],"workflow":"judges/b","workflow_version":1,"enabled":true}`
	rec := doIntakeReq(t, h, http.MethodPut, "/api/intake/bindings/b1", valid)
	if rec.Code != 200 {
		t.Fatalf("create=%d %s", rec.Code, rec.Body.String())
	}
	var created IntakeBinding
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.Revision == "" {
		t.Fatalf("created=%+v err=%v", created, err)
	}
	if st := js.streams["FACTORY_WORKFLOW_EVENTS"]; st.lastCreated.OptStartSeq != 6 {
		t.Fatalf("expected start seq 6, got %d", st.lastCreated.OptStartSeq)
	}

	cycle := `{"name":"Cycle","source":"factory","source_workflows":["judges/b"],"outcomes":["completed"],"workflow":"apps/a","workflow_version":1,"enabled":true}`
	if rec = doIntakeReq(t, h, http.MethodPut, "/api/intake/bindings/b2", cycle); rec.Code != 422 {
		t.Fatalf("cycle=%d", rec.Code)
	}
	if rec = doIntakeReq(t, h, http.MethodPut, "/api/intake/bindings/b1", valid); rec.Code != 412 {
		t.Fatalf("stale=%d", rec.Code)
	}

	update := fmt.Sprintf(`{"name":"Score 2","revision":%q,"source":"factory","source_workflows":["apps/a"],"outcomes":["completed"],"workflow":"judges/b","workflow_version":1,"enabled":false}`, created.Revision)
	if rec = doIntakeReq(t, h, http.MethodPut, "/api/intake/bindings/b1", update); rec.Code != 200 {
		t.Fatalf("update=%d %s", rec.Code, rec.Body.String())
	}
	if rec = doIntakeReq(t, h, http.MethodGet, "/api/intake/bindings/b1/status", ""); rec.Code != 200 {
		t.Fatalf("status=%d", rec.Code)
	}
	if rec = doIntakeReq(t, h, http.MethodDelete, "/api/intake/bindings/b1", ""); rec.Code != 204 {
		t.Fatalf("delete=%d", rec.Code)
	}

	postBody := `{"name":"Slack","source":"slack","workflow":"ops/fix","workflow_version":1,"enabled":true,"integration":{"instances":["slack-eng"],"event_types":["mention"]}}`
	rec = doIntakeReq(t, h, http.MethodPost, "/api/intake/bindings", postBody)
	if rec.Code != 201 {
		t.Fatalf("post integration=%d %s", rec.Code, rec.Body.String())
	}
	var posted IntakeBinding
	_ = json.Unmarshal(rec.Body.Bytes(), &posted)
	if posted.ID == "" {
		t.Fatal("missing generated ID")
	}
	if st := js.streams["INTEGRATION_EVENTS"]; st.lastCreated.FilterSubjects[0] != "integrations.slack.>" {
		t.Fatalf("unexpected filter subjects: %+v", st.lastCreated.FilterSubjects)
	}

	blobs.listErr = errors.New("blobstore down")
	if rec = doIntakeReq(t, h, http.MethodGet, "/api/intake/bindings", ""); rec.Code != 503 {
		t.Fatalf("expected 503 on list error, got %d", rec.Code)
	}
}

func TestIntakeConsumeSubmitsAndTracksPendingAndBacklog(t *testing.T) {
	blobs := newMemIntakeStore()
	js := newFakeIntakeJS()
	js.streams["INTEGRATION_EVENTS"] = &fakeIntakeStream{js: js, info: &jetstream.StreamInfo{State: jetstream.StreamState{LastSeq: 1}}}

	var submitted []*intakeRunRequest
	svc, _ := newTestIntakeServer(blobs, js, func(_ context.Context, req *intakeRunRequest) (intakeRunResult, int, error) {
		submitted = append(submitted, req)
		return intakeRunResult{TraceID: "0123456789abcdef0123456789abcdef", Workflow: req.Workflow, WorkflowVersion: req.WorkflowVersion}, http.StatusAccepted, nil
	})

	en := IntakeBinding{
		ID: "en", Name: "Enabled", Source: "slack", Workflow: "ops/reply", WorkflowVersion: 1, Enabled: true,
		Integration: &IntegrationIntakeFilter{Instances: []string{"slack-eng"}, EventTypes: []string{"mention"}},
	}
	dis := IntakeBinding{
		ID: "dis", Name: "Disabled", Source: "slack", Workflow: "ops/reply", WorkflowVersion: 1, Enabled: false,
		Integration: &IntegrationIntakeFilter{Instances: []string{"slack-eng"}, EventTypes: []string{"mention"}},
	}
	rev1, _ := blobs.PutIfAbsent(context.Background(), bindingObject("en"), mustJSON(en), pipeline.Meta{Creator: "test"})
	rev2, _ := blobs.PutIfAbsent(context.Background(), bindingObject("dis"), mustJSON(dis), pipeline.Meta{Creator: "test"})
	en.Revision, dis.Revision = rev1, rev2

	evPayload := mustJSON(integrationIntakeEvent{
		SchemaVersion: 1, EventID: "slack:slack-eng:1700.99", Kind: "slack", InstanceID: "slack-eng", EventType: "mention",
		Actor: integrationEventActor{ID: "U1", Name: "alice"}, Target: integrationEventTarget{Channel: "C1", ThreadID: "1700.99"},
		Body: "@factory help",
	})
	matchMsg := &fakeIntakeMsg{data: evPayload}
	nonMatchMsg := &fakeIntakeMsg{data: mustJSON(integrationIntakeEvent{SchemaVersion: 1, EventID: "slack:other:1", Kind: "slack", InstanceID: "other", EventType: "mention"})}
	badMsg := &fakeIntakeMsg{data: []byte("{bad")}

	enCons := &fakeIntakeConsumer{
		info:  &jetstream.ConsumerInfo{NumPending: 1},
		batch: newFakeIntakeBatch([]*fakeIntakeMsg{badMsg, nonMatchMsg, matchMsg}, nil),
	}
	disCons := &fakeIntakeConsumer{info: &jetstream.ConsumerInfo{NumPending: 4, NumAckPending: 2}}
	js.consumers[durableBindingName("en")] = enCons
	js.consumers[durableBindingName("dis")] = disCons

	svc.consumeBindings(context.Background())

	if len(submitted) != 1 || submitted[0].EventID != "slack:slack-eng:1700.99" || submitted[0].BindingRevision != rev1 {
		t.Fatalf("unexpected submitted runs: %+v", submitted)
	}
	if !badMsg.termed || !nonMatchMsg.acked || !matchMsg.doubleAck {
		t.Fatalf("unexpected message acks: bad=%v nonMatch=%v match=%v", badMsg.termed, nonMatchMsg.acked, matchMsg.doubleAck)
	}
	svc.mu.Lock()
	enSt, disSt := svc.status["en"], svc.status["dis"]
	svc.mu.Unlock()
	if enSt.Pending != 1 || enSt.LastAccepted.IsZero() {
		t.Fatalf("unexpected enabled status: %+v", enSt)
	}
	if disSt.Pending != 6 {
		t.Fatalf("expected disabled pending=6, got %+v", disSt)
	}

	// Run loop exits immediately when context is canceled.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	svc.run(ctx)
}

func TestFactoryAndGitHubBindingMatchingAndHelpers(t *testing.T) {
	b := IntakeBinding{ID: "f1", Source: "factory", SourceWorkflows: []string{"apps/a"}, Outcomes: []string{"completed"}, Workflow: "judges/b", WorkflowVersion: 1}
	evFactory := mustJSON(factoryWorkflowEvent{ID: "e1", SchemaVersion: 1, Type: "workflow.finished", Workflow: "apps/a", Status: "completed"})
	if id, matched, ok := matchBindingMessage(&b, evFactory); !ok || !matched || id != "e1" {
		t.Fatalf("factory match=(%q,%v,%v)", id, matched, ok)
	}
	if _, matched, ok := matchBindingMessage(&b, mustJSON(factoryWorkflowEvent{ID: "e2", SchemaVersion: 1, Type: "workflow.started", Workflow: "apps/a"})); !ok || matched {
		t.Fatal("workflow.started must not match")
	}
	if _, _, ok := matchBindingMessage(&b, []byte(`{"schema_version":1}`)); ok {
		t.Fatal("empty event id must be invalid")
	}

	draftFalse := false
	gh := IntakeBinding{
		ID: "g1", Source: "github", Workflow: "ops/fix", WorkflowVersion: 1,
		GitHub: &GitHubIntakeFilter{
			Repositories:  []string{"claims"},
			EventTypes:    []string{"pr.opened", "mention.factory"},
			Labels:        []string{"bug"},
			Branches:      []string{"main"},
			IgnoreDrafts:  &draftFalse,
			MentionHandle: "@factory",
		},
	}
	ghPayload := mustJSON(githubIntakeEvent{
		ID: "gh-1", SchemaVersion: 1, Type: "pr.opened", Repository: "claims",
		Actor: "alice", ActorType: "User", Labels: []string{"Bug"}, BaseBranch: "main", Draft: true,
	})
	if id, matched, ok := matchBindingMessage(&gh, ghPayload); !ok || !matched || id != "gh-1" {
		t.Fatalf("github match=(%q,%v,%v)", id, matched, ok)
	}
	if githubBindingMatches(&gh, &githubIntakeEvent{ID: "gh-2", SchemaVersion: 1, Type: "pr.opened", Repository: "claims", Actor: "bot[bot]", ActorType: "Bot", Labels: []string{"bug"}, BaseBranch: "main"}) {
		t.Fatal("bot event must be ignored")
	}
	if !githubBindingMatches(&gh, &githubIntakeEvent{ID: "gh-3", SchemaVersion: 1, Type: "mention.factory", Repository: "claims", DefaultBranch: "main", Labels: []string{"bug"}, Body: "@factory ping"}) {
		t.Fatal("default branch + mention handle should match")
	}
	if githubBindingMatches(&gh, &githubIntakeEvent{ID: "gh-4", SchemaVersion: 1, Type: "mention.factory", Repository: "claims", DefaultBranch: "main", Labels: []string{"bug"}, Body: "no mention"}) {
		t.Fatal("missing mention handle should not match")
	}
	if cfg := bindingConsumerConfigForWithAckWait(&IntakeBinding{ID: "x", Source: sourceFactory}, 9, 30*time.Second); cfg.OptStartSeq != 9 || cfg.FilterSubjects[0] != "factory.workflow.started" {
		t.Fatalf("consumer config=%+v", cfg)
	}
}

func TestIntakeBindingHandlersEdgeAndErrorPaths(t *testing.T) {
	blobs := newMemIntakeStore()
	js := newFakeIntakeJS()
	js.streams["FACTORY_WORKFLOW_EVENTS"] = &fakeIntakeStream{js: js, info: &jetstream.StreamInfo{State: jetstream.StreamState{LastSeq: 1}}}
	_, h := newTestIntakeServer(blobs, js, nil)

	valid := `{"name":"Score","source":"factory","source_workflows":["apps/a"],"outcomes":["completed"],"workflow":"judges/b","workflow_version":1,"enabled":true}`
	rec := doIntakeReq(t, h, http.MethodPut, "/api/intake/bindings/b1", valid)
	if rec.Code != 200 {
		t.Fatalf("put b1=%d", rec.Code)
	}
	if rec = doIntakeReq(t, h, http.MethodGet, "/api/intake/bindings/b1", ""); rec.Code != 200 {
		t.Fatalf("get b1=%d", rec.Code)
	}
	if rec = doIntakeReq(t, h, http.MethodPost, "/api/intake/bindings", "{bad"); rec.Code != 400 {
		t.Fatalf("post bad json=%d", rec.Code)
	}
	if rec = doIntakeReq(t, h, http.MethodPost, "/api/intake/bindings", `{"id":"explicit","name":"Score"}`); rec.Code != 400 {
		t.Fatalf("post caller id=%d", rec.Code)
	}

	// Corrupt stored binding -> 500 on get and status.
	blobs.mu.Lock()
	blobs.objects[bindingObject("corrupt")] = memBlob{data: []byte("{bad"), rev: "r1"}
	blobs.mu.Unlock()
	if rec = doIntakeReq(t, h, http.MethodGet, "/api/intake/bindings/corrupt", ""); rec.Code != 500 {
		t.Fatalf("corrupt get=%d", rec.Code)
	}
	if rec = doIntakeReq(t, h, http.MethodGet, "/api/intake/bindings/corrupt/status", ""); rec.Code != 500 {
		t.Fatalf("corrupt status=%d", rec.Code)
	}
	if rec = doIntakeReq(t, h, http.MethodDelete, "/api/intake/bindings/corrupt", ""); rec.Code != 500 {
		t.Fatalf("corrupt delete=%d", rec.Code)
	}

	// Put error rolls back provisioned consumer.
	blobs.putErr = errors.New("put failed")
	if rec = doIntakeReq(t, h, http.MethodPut, "/api/intake/bindings/b2", valid); rec.Code != 503 {
		t.Fatalf("put err=%d", rec.Code)
	}
	blobs.putErr = nil

	// Stream missing -> 503 on provision.
	js.streamErr = errors.New("nats down")
	if rec = doIntakeReq(t, h, http.MethodPut, "/api/intake/bindings/b2", valid); rec.Code != 503 {
		t.Fatalf("stream err=%d", rec.Code)
	}
	js.streamErr = nil

	// Delete error paths.
	blobs.delErr = errors.New("delete failed")
	if rec = doIntakeReq(t, h, http.MethodDelete, "/api/intake/bindings/b1", ""); rec.Code != 503 {
		t.Fatalf("del blob err=%d", rec.Code)
	}
	blobs.delErr = nil
	js.deleteErr = errors.New("delete consumer failed")
	if rec = doIntakeReq(t, h, http.MethodDelete, "/api/intake/bindings/b1", ""); rec.Code != 503 {
		t.Fatalf("del consumer err=%d", rec.Code)
	}
	js.deleteErr = nil

	// connectIntakeNATS requires env vars.
	t.Setenv("NATS_INTAKE_USER", "")
	t.Setenv("NATS_INTAKE_PASSWORD", "")
	if _, _, err := connectIntakeNATS(); err == nil {
		t.Fatal("expected error when NATS_INTAKE_USER missing")
	}
	t.Setenv("NATS_INTAKE_USER", "u")
	if _, _, err := connectIntakeNATS(); err == nil {
		t.Fatal("expected error when NATS_INTAKE_PASSWORD missing")
	}
	t.Setenv("NATS_INTAKE_PASSWORD", "p")
	t.Setenv("NATS_URL", "")
	if _, _, err := connectIntakeNATS(); err == nil {
		t.Fatal("expected error when NATS_URL missing")
	}

	// Additional branch coverage for consumeBindings/consumeBinding/claimIntakeRun.
	s, h2 := newTestIntakeServer(blobs, js, func(_ context.Context, _ *intakeRunRequest) (intakeRunResult, int, error) {
		return intakeRunResult{}, http.StatusServiceUnavailable, errors.New("submit boom")
	})
	_ = h2
	b3 := IntakeBinding{
		ID: "b3", Name: "B3", Source: "github", Workflow: "ops/fix", WorkflowVersion: 1, Enabled: true,
		GitHub: &GitHubIntakeFilter{Repositories: []string{"claims"}, EventTypes: []string{"push"}},
	}
	blobs.mu.Lock()
	blobs.objects[bindingObject("b3")] = memBlob{data: mustJSON(b3), rev: "r1"}
	blobs.mu.Unlock()
	js.streams["GITHUB_EVENTS"] = &fakeIntakeStream{js: js, info: &jetstream.StreamInfo{State: jetstream.StreamState{LastSeq: 2}}}
	s.setLoadedBindings([]IntakeBinding{b3})
	s.consumeBindings(context.Background())
	cons := js.consumers[durableBindingName("b3")]
	nakMsg := &fakeIntakeMsg{data: mustJSON(githubIntakeEvent{ID: "gh-push-1", SchemaVersion: 1, Type: "push", Repository: "claims"})}
	cons.batch = newFakeIntakeBatch([]*fakeIntakeMsg{nakMsg}, nil)
	s.consumeBindings(context.Background())
	if !nakMsg.nacked {
		t.Fatal("expected NakWithDelay when submit fails")
	}
	cons.fetchErr = errors.New("fetch err")
	s.consumeBindings(context.Background())
	cons.fetchErr = nil
	cons.batch = newFakeIntakeBatch(nil, errors.New("batch err"))
	if err := s.consumeBinding(context.Background(), &b3); err == nil {
		t.Fatal("expected batch err")
	}

	// Test githubBranchMatches with HeadBranch & missing branches.
	if !githubBranchMatches([]string{"feat"}, &githubIntakeEvent{HeadBranch: "feat"}) {
		t.Fatal("head branch should match")
	}
	if githubBranchMatches([]string{"main"}, &githubIntakeEvent{}) {
		t.Fatal("empty branches should not match")
	}
	if !integrationScopeMatches([]string{" ", "proj"}, &integrationEventTarget{Project: "Proj"}) {
		t.Fatal("case-insensitive project scope should match")
	}
	if integrationScopeMatches([]string{"other"}, &integrationEventTarget{Workspace: "ws"}) {
		t.Fatal("mismatched scope should not match")
	}
	if factoryBindingMatches(&IntakeBinding{SourceWorkflows: []string{"a/b"}, Outcomes: []string{"completed"}}, &factoryWorkflowEvent{SchemaVersion: 2}) {
		t.Fatal("wrong schema should not match")
	}
	if factoryBindingMatches(&IntakeBinding{SourceWorkflows: []string{"a/b"}, Outcomes: []string{"completed"}}, &factoryWorkflowEvent{SchemaVersion: 1, Type: "workflow.finished", Workflow: "a/b", Status: "failed"}) {
		t.Fatal("wrong outcome should not match")
	}

	// Default intakeSettings & consumer helpers.
	svc := newIntakeService(blobs, js, nil, slog.New(slog.DiscardHandler), "FACTORY_WORKFLOW_EVENTS", "GITHUB_EVENTS", "INTEGRATION_EVENTS", 1<<20, intakeSettings{TickInterval: time.Second, AckWait: 30 * time.Second, FetchBatchSize: 32, FetchMaxWait: 100 * time.Millisecond})
	if svc.tickInterval != time.Second || svc.ackWait != 30*time.Second || svc.fetchBatchSize != 32 || svc.fetchMaxWait != 100*time.Millisecond {
		t.Fatalf("unexpected default settings: %+v", svc)
	}
	cfgDefault := bindingConsumerConfigForWithAckWait(&IntakeBinding{ID: "b-def", Source: sourceFactory}, 4, 30*time.Second)
	if cfgDefault.OptStartSeq != 4 || cfgDefault.AckWait != 30*time.Second {
		t.Fatalf("unexpected bindingConsumerConfig: %+v", cfgDefault)
	}
	if err := svc.decodeBinding(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, "/x", strings.NewReader("   ")), &IntakeBinding{}); err != nil {
		t.Fatalf("empty body decodeBinding err=%v", err)
	}

	// Exhaustive validateBinding & matchBindingMessage branches.
	invalidBindings := []IntakeBinding{
		{ID: "bad/id", Name: "X", Workflow: "a/b", WorkflowVersion: 1, Source: "factory"},
		{ID: "ok1", Name: "X", Workflow: "bad name", WorkflowVersion: 1, Source: "factory"},
		{ID: "ok1", Name: "X", Workflow: "a/b", WorkflowVersion: 1, Source: "unknown"},
		{ID: "ok1", Name: "X", Workflow: "a/b", WorkflowVersion: 1, Source: "factory", SourceWorkflows: []string{"bad name"}, Outcomes: []string{"completed"}},
		{ID: "ok1", Name: "X", Workflow: "a/b", WorkflowVersion: 1, Source: "factory", SourceWorkflows: []string{"a/b"}, Outcomes: []string{"bogus"}},
		{ID: "ok1", Name: "X", Workflow: "a/b", WorkflowVersion: 1, Source: "github"},
		{ID: "ok1", Name: "X", Workflow: "a/b", WorkflowVersion: 1, Source: "github", GitHub: &GitHubIntakeFilter{Repositories: []string{"bad/repo"}, EventTypes: []string{"push"}}},
		{ID: "ok1", Name: "X", Workflow: "a/b", WorkflowVersion: 1, Source: "github", GitHub: &GitHubIntakeFilter{Repositories: []string{"repo"}, EventTypes: []string{"bogus"}}},
		{ID: "ok1", Name: "X", Workflow: "a/b", WorkflowVersion: 1, Source: "slack"},
		{ID: "ok1", Name: "X", Workflow: "a/b", WorkflowVersion: 1, Source: "slack", Integration: &IntegrationIntakeFilter{Instances: []string{"../bad"}, EventTypes: []string{"mention"}}},
		{ID: "ok1", Name: "X", Workflow: "a/b", WorkflowVersion: 1, Source: "slack", Integration: &IntegrationIntakeFilter{Instances: []string{"slack-1"}, EventTypes: []string{"bogus"}}},
	}
	for i := range invalidBindings {
		if err := validateBinding(&invalidBindings[i]); err == nil {
			t.Fatalf("expected invalid binding error for case %d: %+v", i, invalidBindings[i])
		}
	}
	if _, _, ok := matchBindingMessage(&IntakeBinding{Source: "factory"}, []byte("{")); ok {
		t.Fatal("expected invalid factory JSON")
	}
	if _, _, ok := matchBindingMessage(&IntakeBinding{Source: "github"}, []byte("{")); ok {
		t.Fatal("expected invalid github JSON")
	}
	if _, _, ok := matchBindingMessage(&IntakeBinding{Source: "slack"}, []byte("{")); ok {
		t.Fatal("expected invalid integration JSON")
	}
	if integrationBindingMatches(nil, &integrationIntakeEvent{SchemaVersion: 1}) {
		t.Fatal("nil binding should not match")
	}
	if integrationBindingMatches(&IntakeBinding{Source: "discord", Integration: &IntegrationIntakeFilter{}}, &integrationIntakeEvent{SchemaVersion: 1, Kind: "slack"}) {
		t.Fatal("kind mismatch should not match")
	}
	if integrationBindingMatches(&IntakeBinding{Source: "slack", Integration: &IntegrationIntakeFilter{Instances: []string{"s1"}, EventTypes: []string{"mention"}, Labels: []string{"urgent"}}}, &integrationIntakeEvent{SchemaVersion: 1, Kind: "slack", InstanceID: "s1", EventType: "mention", Labels: []string{"other"}}) {
		t.Fatal("missing label should not match")
	}
	if integrationBindingMatches(&IntakeBinding{Source: "slack", Integration: &IntegrationIntakeFilter{Instances: []string{"s1"}, EventTypes: []string{"mention"}, States: []string{"open"}}}, &integrationIntakeEvent{SchemaVersion: 1, Kind: "slack", InstanceID: "s1", EventType: "mention", State: "closed"}) {
		t.Fatal("wrong state should not match")
	}
	if !createsCycle(
		[]IntakeBinding{{ID: "b1", Source: "factory", SourceWorkflows: []string{"a/1"}, Outcomes: []string{"completed"}, Workflow: "b/1"}},
		&IntakeBinding{ID: "b2", Source: "factory", SourceWorkflows: []string{"b/1"}, Outcomes: []string{"completed"}, Workflow: "a/1"},
	) {
		t.Fatal("expected 2-hop cycle")
	}
	// Run loop canceled exits promptly.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.run(ctx)

	// pendingEvents, streamForBinding fallback, consumeBinding disabled & invalid-msg branches, reconcileConsumers delete.
	if got := pendingEvents(&jetstream.ConsumerInfo{NumPending: 3, NumAckPending: 2}); got != 5 {
		t.Fatalf("pendingEvents=%d", got)
	}
	if s.streamForBinding(nil) != "FACTORY_WORKFLOW_EVENTS" {
		t.Fatal("nil binding stream mismatch")
	}
	if s.streamForBinding(&IntakeBinding{Source: "linear"}) != "INTEGRATION_EVENTS" {
		t.Fatal("linear stream mismatch")
	}
	js.streams["FACTORY_WORKFLOW_EVENTS"] = &fakeIntakeStream{js: js, info: &jetstream.StreamInfo{State: jetstream.StreamState{LastSeq: 1}}}
	js.consumers[durableBindingName("disabled")] = &fakeIntakeConsumer{info: &jetstream.ConsumerInfo{NumPending: 7}}
	if err := s.consumeBinding(context.Background(), &IntakeBinding{ID: "disabled", Source: "factory", Enabled: false}); err != nil {
		t.Fatalf("disabled consumeBinding=%v", err)
	}
	statusOf := func(id string) bindingStatus {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.status[id]
	}
	if st := statusOf("disabled"); st.Pending != 7 {
		t.Fatalf("expected pending=7 on disabled binding, got %+v", st)
	}
	if s.streamForBinding(&IntakeBinding{Source: "github"}) != "GITHUB_EVENTS" {
		t.Fatal("github stream mismatch")
	}
	s.setBindingError("disabled", errors.New("sample err"))
	if st := statusOf("disabled"); st.LastError == "" {
		t.Fatal("expected last error set")
	}
	s.setBindingAccepted("disabled")
	if st := statusOf("disabled"); st.LastError != "" || st.LastAccepted.IsZero() {
		t.Fatalf("expected cleared error and accepted timestamp, got %+v", st)
	}
	b4 := IntakeBinding{ID: "b4", Name: "B4", Source: "github", Workflow: "ops/fix", WorkflowVersion: 1, Enabled: true, GitHub: &GitHubIntakeFilter{Repositories: []string{"claims"}, EventTypes: []string{"push"}}}
	blobs.mu.Lock()
	blobs.objects[bindingObject("b4")] = memBlob{data: mustJSON(b4), rev: "r4"}
	blobs.mu.Unlock()
	s.setLoadedBindings([]IntakeBinding{b4})
	js.streams["GITHUB_EVENTS"] = &fakeIntakeStream{js: js, info: &jetstream.StreamInfo{State: jetstream.StreamState{LastSeq: 1}}}
	s.consumeBindings(context.Background())
	cons4 := js.consumers[durableBindingName("b4")]
	badMsg := &fakeIntakeMsg{data: []byte("{bad-json")}
	cons4.batch = newFakeIntakeBatch([]*fakeIntakeMsg{badMsg}, nil)
	s.consumeBindings(context.Background())
	if !badMsg.termed {
		t.Fatal("expected Term on malformed message")
	}
	if _, err := s.blobs.PutIfAbsent(context.Background(), bindingObject("bad"), []byte("{"), pipeline.Meta{}); err == nil {
		if _, err := s.loadBindings(context.Background()); err == nil {
			t.Fatal("expected loadBindings JSON error")
		}
		_ = s.blobs.Delete(context.Background(), bindingObject("bad"))
	}
	// Additional status, provision, and consumer-update error paths.
	if rec = doIntakeReq(t, h, http.MethodPost, "/api/intake/bindings", `{"id":"disallowed"}`); rec.Code != 400 {
		t.Fatalf("post with id=%d", rec.Code)
	}
	if rec = doIntakeReq(t, h, http.MethodDelete, "/api/intake/bindings/missing", ""); rec.Code != 404 && rec.Code != 204 {
		t.Fatalf("delete missing=%d", rec.Code)
	}
	bUpdate := IntakeBinding{ID: "b-upd", Name: "Upd", Source: "github", Workflow: "ops/fix", WorkflowVersion: 1, Enabled: true, GitHub: &GitHubIntakeFilter{Repositories: []string{"claims"}, EventTypes: []string{"push"}}}
	blobs.mu.Lock()
	blobs.objects[bindingObject("b-upd")] = memBlob{data: mustJSON(bUpdate), rev: "r9"}
	blobs.mu.Unlock()
	js.streams["GITHUB_EVENTS"].createErr = errors.New("ensure boom")
	delete(js.consumers, durableBindingName("b-upd"))
	if err := s.consumeBinding(context.Background(), &bUpdate); err == nil {
		t.Fatal("expected consumeBinding ensure err")
	}
	js.streams["GITHUB_EVENTS"].createErr = nil
	// Unmatched event ack failure + submit failure coverage.
	unmatched := &fakeIntakeMsg{data: mustJSON(githubIntakeEvent{ID: "gh-0", SchemaVersion: 1, Type: "issues", Repository: "other"}), ackErr: errors.New("ack fail")}
	js.consumers[durableBindingName("b-upd")] = &fakeIntakeConsumer{
		info:  &jetstream.ConsumerInfo{Config: bindingConsumerConfigForWithAckWait(&bUpdate, 1, 30*time.Second)},
		batch: newFakeIntakeBatch([]*fakeIntakeMsg{unmatched}, nil),
	}
	if err := s.consumeBinding(context.Background(), &bUpdate); err == nil {
		t.Fatal("expected unmatched ack failure error")
	}
	// Additional binding handler error branches + submitBindingEvent conflict/invalid branches.
	blobs.listErr = errors.New("list down")
	if rec = doIntakeReq(t, h, http.MethodGet, "/api/intake/bindings", ""); rec.Code != 503 {
		t.Fatalf("list err=%d", rec.Code)
	}
	blobs.listErr = nil
	blobs.getErr = errors.New("get down")
	if rec = doIntakeReq(t, h, http.MethodGet, "/api/intake/bindings/b-upd", ""); rec.Code != 503 {
		t.Fatalf("get err=%d", rec.Code)
	}
	blobs.getErr = nil
	if rec = doIntakeReq(t, h, http.MethodGet, "/api/intake/bindings/invalid/id", ""); rec.Code != 404 {
		t.Fatalf("not found route=%d", rec.Code)
	}
	// Trigger additional submitBindingEvent & claimIntakeRun branches.
	if err := s.submitBindingEvent(context.Background(), &bUpdate, "ev-ok", []byte(`{"id":"1"}`)); err == nil {
		t.Fatal("expected fake submit error")
	}
	_ = svc
}

func TestGitProviderBindingsUseScopedNormalizedEvents(t *testing.T) {
	for _, source := range []string{"gitlab", "forgejo", "gitea", "bitbucket", "azure"} {
		binding := IntakeBinding{
			ID: "provider-" + source, Name: source, Source: source, Workflow: "test/provider-intake", WorkflowVersion: 1,
			Integration: &IntegrationIntakeFilter{Instances: []string{"provider-1"}, EventTypes: []string{"push", "change_request.opened"}, Scopes: []string{"remote-42"}},
		}
		if err := validateBinding(&binding); err != nil {
			t.Fatalf("%s binding rejected: %v", source, err)
		}
		event := integrationIntakeEvent{
			SchemaVersion: 1, EventID: source + "-delivery-1", Kind: source, InstanceID: "provider-1", EventType: "push",
			Target: integrationEventTarget{Project: "remote-42"},
		}
		id, matched, valid := matchBindingMessage(&binding, mustJSON(event))
		if !valid || !matched || id != event.EventID {
			t.Fatalf("%s match = (%q, %v, %v)", source, id, matched, valid)
		}
		event.Target.Project = "other-remote"
		if integrationBindingMatches(&binding, &event) {
			t.Fatalf("%s accepted event from another remote", source)
		}
	}
}
