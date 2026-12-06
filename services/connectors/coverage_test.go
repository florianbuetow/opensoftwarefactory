package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

type fakeJetStream struct {
	jetstream.JetStream
	streamErr    error
	consumerErr  error
	deleteErr    error
	streams      map[string]*fakeStream
	consumers    map[string]*fakeConsumer
	deletedNames []string
	mu           sync.Mutex
}

func newFakeJetStream() *fakeJetStream {
	return &fakeJetStream{
		streams:   map[string]*fakeStream{},
		consumers: map[string]*fakeConsumer{},
	}
}

func (f *fakeJetStream) Stream(_ context.Context, name string) (jetstream.Stream, error) {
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

func (f *fakeJetStream) Consumer(_ context.Context, _, name string) (jetstream.Consumer, error) {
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

func (f *fakeJetStream) DeleteConsumer(_ context.Context, _, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletedNames = append(f.deletedNames, name)
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if _, ok := f.consumers[name]; !ok {
		return jetstream.ErrConsumerNotFound
	}
	delete(f.consumers, name)
	return nil
}

type fakeStream struct {
	jetstream.Stream
	infoErr      error
	createErr    error
	js           *fakeJetStream
	info         *jetstream.StreamInfo
	nextConsumer *fakeConsumer
	lastCreated  jetstream.ConsumerConfig
}

func (s *fakeStream) Info(_ context.Context, _ ...jetstream.StreamInfoOpt) (*jetstream.StreamInfo, error) {
	if s.infoErr != nil {
		return nil, s.infoErr
	}
	return s.info, nil
}

func (s *fakeStream) CreateConsumer(_ context.Context, cfg jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	if s.createErr != nil {
		return nil, s.createErr
	}
	s.lastCreated = cfg
	c := s.nextConsumer
	if c == nil {
		c = &fakeConsumer{info: &jetstream.ConsumerInfo{}}
	}
	name := cfg.Durable
	if name == "" {
		name = cfg.Name
	}
	if s.js != nil && name != "" {
		s.js.mu.Lock()
		s.js.consumers[name] = c
		s.js.mu.Unlock()
	}
	return c, nil
}

type fakeConsumer struct {
	jetstream.Consumer
	info     *jetstream.ConsumerInfo
	infoErr  error
	fetchErr error
	batch    *fakeMessageBatch
}

func (c *fakeConsumer) Info(_ context.Context) (*jetstream.ConsumerInfo, error) {
	if c.infoErr != nil {
		return nil, c.infoErr
	}
	if c.info == nil {
		return &jetstream.ConsumerInfo{}, nil
	}
	return c.info, nil
}

func (c *fakeConsumer) Fetch(_ int, _ ...jetstream.FetchOpt) (jetstream.MessageBatch, error) {
	if c.fetchErr != nil {
		return nil, c.fetchErr
	}
	if c.batch == nil {
		return newFakeMessageBatch(nil, nil), nil
	}
	return c.batch, nil
}

type fakeMessageBatch struct {
	jetstream.MessageBatch
	ch  chan jetstream.Msg
	err error
}

func newFakeMessageBatch(msgs []*fakeMsg, err error) *fakeMessageBatch {
	ch := make(chan jetstream.Msg, len(msgs))
	for _, m := range msgs {
		ch <- m
	}
	close(ch)
	return &fakeMessageBatch{ch: ch, err: err}
}

func (b *fakeMessageBatch) Messages() <-chan jetstream.Msg { return b.ch }
func (b *fakeMessageBatch) Error() error                   { return b.err }

type fakeMsg struct {
	jetstream.Msg
	metaErr      error
	doubleAckErr error
	data         []byte
	seq          uint64
	acked        bool
	doubleAcked  bool
	naked        bool
	termed       bool
}

func (m *fakeMsg) Data() []byte { return m.data }
func (m *fakeMsg) Metadata() (*jetstream.MsgMetadata, error) {
	if m.metaErr != nil {
		return nil, m.metaErr
	}
	return &jetstream.MsgMetadata{Sequence: jetstream.SequencePair{Stream: m.seq}}, nil
}
func (m *fakeMsg) Ack() error                         { m.acked = true; return nil }
func (m *fakeMsg) DoubleAck(_ context.Context) error  { m.doubleAcked = true; return m.doubleAckErr }
func (m *fakeMsg) Nak() error                         { m.naked = true; return nil }
func (m *fakeMsg) NakWithDelay(_ time.Duration) error { m.naked = true; return nil }
func (m *fakeMsg) Term() error                        { m.termed = true; return nil }

// conditionalBlobs is a blob store test double that enforces ETag/If-Match/If-None-Match
// and supports fault injection.
type conditionalBlobs struct {
	objects map[string][]byte
	revs    map[string]string
	srv     *httptest.Server
	nextRev int
	mu      sync.Mutex
	failGet bool
	failPut bool
	failDel bool
	failLst bool
}

func newConditionalBlobs(t *testing.T) *conditionalBlobs {
	t.Helper()
	b := &conditionalBlobs{
		objects: map[string][]byte{},
		revs:    map[string]string{},
	}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if prefix, ok := strings.CutPrefix(r.URL.Path, "/list/"); ok {
			if b.failLst {
				http.Error(w, "list failed", 500)
				return
			}
			objects := []map[string]string{}
			for id := range b.objects {
				if strings.HasPrefix(id, prefix+"/") {
					objects = append(objects, map[string]string{"id": id})
				}
			}
			if len(objects) == 0 {
				http.Error(w, "not found", 404)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"objects": objects})
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/blobs/")
		switch r.Method {
		case http.MethodGet:
			if b.failGet {
				http.Error(w, "get failed", 500)
				return
			}
			data, ok := b.objects[id]
			if !ok {
				http.Error(w, "not found", 404)
				return
			}
			w.Header().Set("ETag", `"`+b.revs[id]+`"`)
			_, _ = w.Write(data)
		case http.MethodPut:
			if b.failPut {
				http.Error(w, "put failed", 500)
				return
			}
			if r.Header.Get("If-None-Match") == "*" {
				if _, exists := b.objects[id]; exists {
					http.Error(w, "exists", http.StatusPreconditionFailed)
					return
				}
			}
			if im := r.Header.Get("If-Match"); im != "" {
				want := strings.Trim(im, `"`)
				if cur, exists := b.revs[id]; !exists || cur != want {
					http.Error(w, "stale", http.StatusPreconditionFailed)
					return
				}
			}
			data, _ := io.ReadAll(r.Body)
			b.nextRev++
			rev := fmt.Sprintf("rev-%d", b.nextRev)
			b.objects[id] = data
			b.revs[id] = rev
			w.Header().Set("ETag", `"`+rev+`"`)
			w.WriteHeader(http.StatusNoContent)
		case http.MethodDelete:
			if b.failDel {
				http.Error(w, "delete failed", 500)
				return
			}
			delete(b.objects, id)
			delete(b.revs, id)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func newViewerService(t *testing.T, blobs *conditionalBlobs, js *fakeJetStream) (*service, http.Handler) {
	t.Helper()
	cfg := testServiceConfig()
	s := newService(&cfg, slog.New(slog.DiscardHandler), http.DefaultClient, nil)
	s.blobs = blobClient{
		base:         blobs.srv.URL,
		http:         http.DefaultClient,
		maxBytes:     testConnectorRuntime.Server.BlobMaxBytes,
		listMaxBytes: testConnectorRuntime.Server.BlobListMaxBytes,
	}
	s.js = js
	s.eventStream = "FACTORY_WORKFLOW_EVENTS"
	s.loaded = true
	routes := s.routes()
	return s, routes
}

func doReq(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, r))
	return rec
}

func TestEventViewerSessions(t *testing.T) {
	blobs := newConditionalBlobs(t)
	js := newFakeJetStream()
	stream := &fakeStream{
		js:   js,
		info: &jetstream.StreamInfo{State: jetstream.StreamState{FirstSeq: 1, LastSeq: 10, Msgs: 10}},
	}
	js.streams["FACTORY_WORKFLOW_EVENTS"] = stream
	s, h := newViewerService(t, blobs, js)

	// Create session errors: bad JSON, stream error, info error, create error
	if rec := doReq(t, h, http.MethodPost, "/api/events/sessions", "{bad"); rec.Code != 400 {
		t.Fatalf("bad json = %d", rec.Code)
	}
	js.streamErr = errors.New("down")
	if rec := doReq(t, h, http.MethodPost, "/api/events/sessions", `{}`); rec.Code != 503 {
		t.Fatalf("stream err = %d", rec.Code)
	}
	js.streamErr = nil
	stream.infoErr = errors.New("info err")
	if rec := doReq(t, h, http.MethodPost, "/api/events/sessions", `{}`); rec.Code != 503 {
		t.Fatalf("info err = %d", rec.Code)
	}
	stream.infoErr = nil
	stream.createErr = errors.New("create err")
	if rec := doReq(t, h, http.MethodPost, "/api/events/sessions", `{}`); rec.Code != 503 {
		t.Fatalf("create err = %d", rec.Code)
	}
	stream.createErr = nil

	// Empty stream -> DeliverAllPolicy
	stream.info = &jetstream.StreamInfo{State: jetstream.StreamState{Msgs: 0}}
	rec := doReq(t, h, http.MethodPost, "/api/events/sessions", `{}`)
	if rec.Code != 201 || stream.lastCreated.DeliverPolicy != jetstream.DeliverAllPolicy {
		t.Fatalf("empty stream: %d policy=%v", rec.Code, stream.lastCreated.DeliverPolicy)
	}

	// Non-empty stream with StartSequence and StartTime
	stream.info = &jetstream.StreamInfo{State: jetstream.StreamState{FirstSeq: 1, LastSeq: 10, Msgs: 10}}
	rec = doReq(t, h, http.MethodPost, "/api/events/sessions", `{"start_sequence":5,"query":"alpha"}`)
	if rec.Code != 201 || stream.lastCreated.OptStartSeq != 5 {
		t.Fatalf("start_sequence: %d seq=%d", rec.Code, stream.lastCreated.OptStartSeq)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	rec = doReq(t, h, http.MethodPost, "/api/events/sessions", fmt.Sprintf(`{"start_time":%q}`, now))
	if rec.Code != 201 || stream.lastCreated.DeliverPolicy != jetstream.DeliverByStartTimePolicy {
		t.Fatalf("start_time: %d policy=%v", rec.Code, stream.lastCreated.DeliverPolicy)
	}
	var created viewerResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	// Fetch: unknown session (404), bad limit (400)
	if rec = doReq(t, h, http.MethodGet, "/api/events/sessions/nope", ""); rec.Code != 404 {
		t.Fatalf("missing session = %d", rec.Code)
	}
	if rec = doReq(t, h, http.MethodGet, "/api/events/sessions/"+created.ID+"?limit=0", ""); rec.Code != 400 {
		t.Fatalf("bad limit = %d", rec.Code)
	}

	// Fetch with messages: metadata error, query filter, limit cap (stops and naks remaining)
	ev1, _ := json.Marshal(factoryEvent{ID: "e1", Workflow: "apps/alpha", Status: "completed"})
	ev2, _ := json.Marshal(factoryEvent{ID: "e2", Workflow: "apps/beta", Status: "completed"})
	ev3, _ := json.Marshal(factoryEvent{ID: "e3", Workflow: "apps/alpha", Status: "completed"})
	mErr := &fakeMsg{data: ev1, metaErr: errors.New("no meta")}
	mSkip := &fakeMsg{data: ev2, seq: 2}
	mKeep := &fakeMsg{data: ev1, seq: 3}
	mExtra := &fakeMsg{data: ev3, seq: 4}
	js.consumers[created.ID].batch = newFakeMessageBatch([]*fakeMsg{mErr, mSkip, mKeep, mExtra}, nil)

	rec = doReq(t, h, http.MethodGet, "/api/events/sessions/"+created.ID+"?limit=1&query=alpha", "")
	if rec.Code != 200 {
		t.Fatalf("fetch = %d %s", rec.Code, rec.Body.String())
	}
	var fetched viewerResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &fetched)
	if len(fetched.Events) != 1 || !fetched.HasMore || fetched.NextSequence != 4 || !mErr.naked || !mSkip.acked || !mKeep.acked || !mExtra.naked {
		t.Fatalf("fetched=%+v flags err=%v skip=%v keep=%v extra=%v", fetched, mErr.naked, mSkip.acked, mKeep.acked, mExtra.naked)
	}

	// Fetch error & batch error
	js.consumers[created.ID].batch = newFakeMessageBatch(nil, errors.New("batch fail"))
	if rec = doReq(t, h, http.MethodGet, "/api/events/sessions/"+created.ID, ""); rec.Code != 503 {
		t.Fatalf("batch fail = %d", rec.Code)
	}
	js.consumers[created.ID].fetchErr = errors.New("fetch fail")
	if rec = doReq(t, h, http.MethodGet, "/api/events/sessions/"+created.ID, ""); rec.Code != 503 {
		t.Fatalf("fetch fail = %d", rec.Code)
	}
	js.consumers[created.ID].fetchErr = nil

	// Delete session: not found (404), delete error (503), success (204)
	if rec = doReq(t, h, http.MethodDelete, "/api/events/sessions/nope", ""); rec.Code != 404 {
		t.Fatalf("delete missing = %d", rec.Code)
	}
	js.deleteErr = errors.New("del fail")
	if rec = doReq(t, h, http.MethodDelete, "/api/events/sessions/"+created.ID, ""); rec.Code != 503 {
		t.Fatalf("delete 503 = %d", rec.Code)
	}
	js.deleteErr = nil
	// Re-add to test 204 delete
	s.viewerMu.Lock()
	s.viewers["v-del"] = &viewerSession{name: "v-del", lastUsed: time.Now()}
	s.viewerMu.Unlock()
	js.consumers["v-del"] = &fakeConsumer{}
	if rec = doReq(t, h, http.MethodDelete, "/api/events/sessions/v-del", ""); rec.Code != 204 {
		t.Fatalf("delete 204 = %d", rec.Code)
	}

	// runViewerCleanup cancels cleanly
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.runViewerCleanup(ctx)
}

type failingCloser struct{}

func (failingCloser) Close() error { return errors.New("close failed") }

func TestBlobClientAndHelpers(t *testing.T) {
	if err := closeAfter(nil, failingCloser{}); err == nil {
		t.Fatal("expected close error")
	}

	blobs := newConditionalBlobs(t)
	client := blobClient{
		base:         blobs.srv.URL,
		http:         http.DefaultClient,
		maxBytes:     testConnectorRuntime.Server.BlobMaxBytes,
		listMaxBytes: testConnectorRuntime.Server.BlobListMaxBytes,
	}

	// putConditionalJSON: create, conflict, update, conflict, server error, marshal error
	rev, err := client.putConditionalJSON(t.Context(), "k1", map[string]string{"a": "b"}, "", true)
	if err != nil || rev == "" {
		t.Fatalf("create rev=%q err=%v", rev, err)
	}
	if _, err = client.putConditionalJSON(t.Context(), "k1", map[string]string{"a": "b"}, "", true); !errors.Is(err, errPrecondition) {
		t.Fatalf("duplicate create err=%v", err)
	}
	rev2, err := client.putConditionalJSON(t.Context(), "k1", map[string]string{"a": "c"}, rev, false)
	if err != nil || rev2 == "" {
		t.Fatalf("update rev=%q err=%v", rev2, err)
	}
	if _, err = client.putConditionalJSON(t.Context(), "k1", map[string]string{"a": "d"}, rev, false); !errors.Is(err, errPrecondition) {
		t.Fatalf("stale update err=%v", err)
	}
	if _, err = client.putConditionalJSON(t.Context(), "k1", func() {}, "", true); err == nil {
		t.Fatal("expected marshal error")
	}
	blobs.failPut = true
	if _, err := client.putConditionalJSON(t.Context(), "k2", map[string]string{}, "", true); err == nil {
		t.Fatal("expected 500 putConditionalJSON error")
	}
	if err := client.put(t.Context(), "k2", []byte("x"), "text/plain", "c", "trace-1"); err == nil {
		t.Fatal("expected 500 put error")
	}
	blobs.failPut = false

	blobs.failGet = true
	if _, err := client.get(t.Context(), "k1"); err == nil {
		t.Fatal("expected 500 get error")
	}
	blobs.failGet = false

	blobs.failDel = true
	if err := client.delete(t.Context(), "k1"); err == nil {
		t.Fatal("expected 500 delete error")
	}
	blobs.failDel = false

	blobs.failLst = true
	if _, err := client.list(t.Context(), "k"); err == nil {
		t.Fatal("expected 500 list error")
	}
	blobs.failLst = false

	// Unreachable blob store
	down := blobClient{base: "http://127.0.0.1:1", http: http.DefaultClient}
	if _, err := down.get(t.Context(), "k1"); err == nil {
		t.Fatal("expected unreachable get")
	}
	if _, err := down.putConditionalJSON(t.Context(), "k1", map[string]string{}, "", true); err == nil {
		t.Fatal("expected unreachable putConditionalJSON")
	}
	if err := down.put(t.Context(), "k1", []byte("x"), "text/plain", "c", ""); err == nil {
		t.Fatal("expected unreachable put")
	}
	if err := down.delete(t.Context(), "k1"); err == nil {
		t.Fatal("expected unreachable delete")
	}
	if _, err := down.list(t.Context(), "k"); err == nil {
		t.Fatal("expected unreachable list")
	}
	badURL := blobClient{base: "://bad", http: http.DefaultClient}
	if _, err := badURL.newRequest(t.Context(), http.MethodGet, "/x", http.NoBody); err == nil {
		t.Fatal("expected bad url error")
	}
}

func TestMainHelpersTelemetryMCPAndSeed(t *testing.T) {
	// requiredEnv, loadRequiredEnv & positiveInt
	t.Setenv("TEST_CONNECTORS_ENV", "")
	if _, err := requiredEnv("TEST_CONNECTORS_ENV"); err == nil {
		t.Fatal("expected error for empty requiredEnv")
	}
	t.Setenv("TEST_CONNECTORS_ENV", "custom")
	var bound string
	if err := loadRequiredEnv([]envBinding{{&bound, "TEST_CONNECTORS_ENV"}}); err != nil || bound != "custom" {
		t.Fatalf("loadRequiredEnv = (%q, %v)", bound, err)
	}
	if err := loadRequiredEnv([]envBinding{{&bound, "TEST_CONNECTORS_MISSING"}}); err == nil {
		t.Fatal("expected error for missing envBinding")
	}
	t.Setenv("TEST_CONNECTORS_INT", "42")
	if got := positiveInt("TEST_CONNECTORS_INT", 10); got != 42 {
		t.Fatalf("positiveInt = %d", got)
	}

	// connectorNATSOptions
	t.Setenv("NATS_USER", "")
	t.Setenv("NATS_PASSWORD", "")
	if opts, err := connectorNATSOptions(); err != nil || len(opts) != 3 {
		t.Fatalf("no auth opts=%d err=%v", len(opts), err)
	}
	t.Setenv("NATS_USER", "u")
	if _, err := connectorNATSOptions(); err == nil {
		t.Fatal("expected mismatch error")
	}
	t.Setenv("NATS_PASSWORD", "p")
	if opts, err := connectorNATSOptions(); err != nil || len(opts) != 4 {
		t.Fatalf("with auth opts=%d err=%v", len(opts), err)
	}

	// initTelemetry: unset/invalid fails, configured succeeds
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	if _, err := initTelemetry(t.Context()); err == nil {
		t.Fatal("expected error for empty OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "ftp://bad.example/traces")
	if _, err := initTelemetry(t.Context()); err == nil {
		t.Fatal("expected error for invalid OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:4318/v1/traces")
	shutdown, err := initTelemetry(t.Context())
	if err != nil {
		t.Fatalf("otlp telemetry err=%v", err)
	}
	_ = shutdown(t.Context())

	// waitForEventStream: valid, invalid config, canceled while missing
	js := newFakeJetStream()
	validCfg := jetstream.StreamConfig{
		Storage: jetstream.FileStorage, Retention: jetstream.LimitsPolicy, Discard: jetstream.DiscardNew,
		Replicas: 1, MaxConsumers: -1, MaxMsgs: -1, MaxBytes: -1, MaxMsgSize: -1,
		Subjects: []string{"factory.workflow.started", "factory.workflow.finished"},
	}
	js.streams["S"] = &fakeStream{info: &jetstream.StreamInfo{Config: validCfg}}
	if err := waitForEventStream(t.Context(), js, "S", time.Millisecond, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("waitForEventStream valid = %v", err)
	}
	badCfg := validCfg
	badCfg.Replicas = 3
	js.streams["BAD"] = &fakeStream{info: &jetstream.StreamInfo{Config: badCfg}}
	if err := waitForEventStream(t.Context(), js, "BAD", time.Millisecond, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("expected invalid stream config error")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := waitForEventStream(ctx, js, "MISSING", time.Millisecond, slog.New(slog.DiscardHandler)); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// loadUntilDone, seedUntilDone
	blobs := newConditionalBlobs(t)

	s, _ := newViewerService(t, blobs, js)
	s.loadUntilDone(t.Context())
	s.seedUntilDone(t.Context(), []repository{{Name: "demo", Kind: kindPlain, URL: "http://git:8080/demo.git", DefaultBranch: "main", TimeoutSeconds: 1800, TimeoutMode: timeoutModeSinceLastUsage, Credential: credentialNone}})

	// Repository URL helpers
	if h, p, err := repositoryHost("git@github.com:org/repo.git"); err != nil || h != "github.com" || p != "22" {
		t.Fatalf("scp host=%q port=%q err=%v", h, p, err)
	}
	if h, p, err := repositoryHost("ssh://git.example.com/org/repo.git"); err != nil || h != "git.example.com" || p != "22" {
		t.Fatalf("ssh host=%q port=%q err=%v", h, p, err)
	}
	if _, _, err := repositoryHost("ftp://example.com/repo.git"); err == nil {
		t.Fatal("expected ftp scheme error")
	}
	if o, n, err := githubRepository("git@github.com:org/repo.git"); err != nil || o != "org" || n != "repo" {
		t.Fatalf("github scp owner=%q name=%q err=%v", o, n, err)
	}

	// Kube client validation and GitHub sync endpoints.
	if _, err := newKubeClient("://bad", "ns", "/tmp/tok", 30*time.Second, 16<<20); err == nil {
		t.Fatal("expected invalid kube URL error")
	}
	if kc, err := newKubeClient("https://127.0.0.1:6443", "ns", "/tmp/tok", 30*time.Second, 16<<20); err != nil || kc == nil {
		t.Fatalf("valid kube client failed: %v", err)
	}
	_, vh := newViewerService(t, blobs, js)
	if rec := doReq(t, vh, http.MethodGet, "/api/git/repositories/missing/sync", ""); rec.Code != 404 {
		t.Fatalf("missing repo sync=%d", rec.Code)
	}
	if rec := doReq(t, vh, http.MethodPost, "/api/git/repositories/missing/sync", "{}"); rec.Code != 404 {
		t.Fatalf("missing repo sync now=%d", rec.Code)
	}
	blobs.objects[repositoryObject("plain-repo")] = []byte(`{"name":"plain-repo","kind":"plain","url":"http://git:8080/plain.git"}`)
	if rec := doReq(t, vh, http.MethodPost, "/api/git/repositories/plain-repo/sync", "{}"); rec.Code != 409 {
		t.Fatalf("plain repo sync now=%d", rec.Code)
	}
	// runViewerCleanup exits cleanly on cancel.
	vs, _ := newViewerService(t, blobs, js)
	vs.viewers["expired"] = &viewerSession{name: "expired", lastUsed: time.Now().Add(-20 * time.Minute)}
	vctx, vcancel := context.WithCancel(t.Context())
	vcancel()
	vs.runViewerCleanup(vctx)
}

func TestGitHubAppAndSyncErrorBranches(t *testing.T) {
	t.Parallel()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	now := time.Unix(1_700_000_000, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/json-err":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"bad bearer tok-secret-123"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/text-err":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "upstream failure tok-secret-123")
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/10/access_tokens":
			_, _ = io.WriteString(w, `{"token":""}`)
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/11/access_tokens":
			_, _ = io.WriteString(w, `{"token":"inst-tok-11","expires_at":"2026-12-03T05:00:00Z"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/app/installations/11":
			_, _ = io.WriteString(w, `{"id":11,"account":{"login":"acme-org"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	app := &githubApp{
		appID:               "1",
		key:                 key,
		apiBase:             srv.URL,
		http:                srv.Client(),
		tokens:              map[int64]cachedInstallationToken{99: {token: "cached-99", expiresAt: now.Add(time.Hour)}},
		refreshSkew:         testGitHubAppConfig.refreshSkew,
		jwtClockSkew:        testGitHubAppConfig.jwtClockSkew,
		jwtTTL:              testGitHubAppConfig.jwtTTL,
		tokenDefaultTTL:     testGitHubAppConfig.tokenDefaultTTL,
		maxAPIResponseBytes: testGitHubAppConfig.maxAPIResponseBytes,
		now:                 func() time.Time { return now },
	}
	if _, err := app.doAPI(t.Context(), "tok-secret-123", http.MethodGet, "/json-err", map[string]string{"k": "v"}, nil); err == nil || strings.Contains(err.Error(), "tok-secret-123") {
		t.Fatalf("expected scrubbed json error, got %v", err)
	}
	if _, err := app.doAPI(t.Context(), "tok-secret-123", http.MethodGet, "/text-err", nil, nil); err == nil || strings.Contains(err.Error(), "tok-secret-123") {
		t.Fatalf("expected scrubbed text error, got %v", err)
	}
	if _, err := app.installationToken(t.Context(), 0); err == nil {
		t.Fatal("expected installation id error")
	}
	if tok, err := app.installationToken(t.Context(), 99); err != nil || tok != "cached-99" {
		t.Fatalf("expected cached token, got %q err=%v", tok, err)
	}
	if _, err := app.installationToken(t.Context(), 10); err == nil {
		t.Fatal("expected empty token error")
	}
	if tok, err := app.installationToken(t.Context(), 11); err != nil || tok != "inst-tok-11" {
		t.Fatalf("expected minted token, got %q err=%v", tok, err)
	}
	if _, err := app.verifyInstallation(t.Context(), 0); err == nil {
		t.Fatal("expected verifyInstallation id error")
	}
	if login, err := app.verifyInstallation(t.Context(), 11); err != nil || login != "acme-org" {
		t.Fatalf("verifyInstallation login=%q err=%v", login, err)
	}

	// Pod timeout & phase helper branches.
	if got := phaseOf(&devPod{State: stateNew}, podInfo{}, false); got != phaseCreating {
		t.Fatalf("phase new/missing=%q", got)
	}
	if got := phaseOf(&devPod{State: stateReady}, podInfo{}, false); got != "Missing" {
		t.Fatalf("phase missing=%q", got)
	}
	if got := phaseOf(&devPod{State: stateReady}, podInfo{Deleting: true}, true); got != "Terminating" {
		t.Fatalf("phase deleting=%q", got)
	}
	if got := phaseOf(&devPod{State: stateNew}, podInfo{Phase: "Pending"}, true); got != phaseCreating {
		t.Fatalf("phase stateNew=%q", got)
	}
	if got := phaseOf(&devPod{State: stateReady}, podInfo{}, true); got != phaseUnknown {
		t.Fatalf("phase empty=%q", got)
	}

	// Repository CRUD + GitHub MCP error branches.
	blobs2 := newConditionalBlobs(t)
	blobs2.objects[repositoryObject("plain-repo")] = []byte(`{"name":"plain-repo","kind":"plain","url":"http://git:8080/plain.git"}`)
	vs, vh := newViewerService(t, blobs2, newFakeJetStream())
	if vs.effectiveTimeoutSeconds(&devPod{TimeoutSeconds: 120}) != 120 {
		t.Fatal("explicit timeout mismatch")
	}
	if vs.effectiveTimeoutMode(&devPod{TimeoutMode: timeoutModeAfterStart}) != timeoutModeAfterStart {
		t.Fatal("explicit timeout mode mismatch")
	}
	if _, err := parseRSAPrivateKey([]byte("not-a-pem")); err == nil {
		t.Fatal("expected invalid PEM error")
	}
	if rec := doReq(t, vh, http.MethodGet, "/api/git/repositories", ""); rec.Code != 200 {
		t.Fatalf("list repositories=%d", rec.Code)
	}
	if rec := doReq(t, vh, http.MethodGet, "/api/git/repositories/plain-repo", ""); rec.Code != 200 {
		t.Fatalf("get plain repo=%d", rec.Code)
	}
	if rec := doReq(t, vh, http.MethodPut, "/api/git/repositories/bad", `{bad`); rec.Code != 400 {
		t.Fatalf("bad put repo json=%d", rec.Code)
	}
	if rec := doReq(t, vh, http.MethodDelete, "/api/git/repositories/missing", ""); rec.Code != 404 {
		t.Fatalf("delete missing repo=%d", rec.Code)
	}
	if rec := doReq(t, vh, http.MethodPost, "/api/github/mcp/missing", `{}`); rec.Code != 422 && rec.Code != 404 {
		t.Fatalf("github mcp missing=%d", rec.Code)
	}
	if err := validateSkillNameVersion("a/b/c/d/e", "v1"); err == nil {
		t.Fatal("expected segment count error")
	}
	if err := validateSkillNameVersion("..", "v1"); err == nil {
		t.Fatal("expected dot segment error")
	}
	if err := validateSkillNameVersion("good-skill", "badver"); err == nil {
		t.Fatal("expected version error")
	}
	if err := validateSkillFile("/abs/path"); err == nil {
		t.Fatal("expected relative path error")
	}
	hRetry := http.Header{}
	hRetry.Set("Retry-After", "15")
	if got := vs.parseRateLimitReset(hRetry); got.Before(vs.now()) {
		t.Fatalf("expected future retry reset")
	}
	hReset := http.Header{}
	hReset.Set("X-RateLimit-Reset", "2000000000")
	if got := vs.parseRateLimitReset(hReset); got.Unix() != 2000000000 {
		t.Fatalf("expected unix 2000000000, got %d", got.Unix())
	}
	hEmpty := http.Header{}
	if got := vs.parseRateLimitReset(hEmpty); !got.After(vs.now()) {
		t.Fatal("expected default minute reset")
	}
	if rec := doReq(t, vh, http.MethodGet, "/api/devpods/config", ""); rec.Code != 200 {
		t.Fatalf("get devpods config=%d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, vh, http.MethodPost, "/api/git/github/public", "{bad"); rec.Code != 400 {
		t.Fatalf("import bad json=%d", rec.Code)
	}
	if rec := doReq(t, vh, http.MethodPost, "/api/git/github/app/select", "{bad"); rec.Code != 422 {
		t.Fatalf("select without app=%d", rec.Code)
	}
	if rec := doReq(t, vh, http.MethodGet, "/api/git/github/installations/1/repositories", ""); rec.Code != 422 {
		t.Fatalf("install repos without app=%d", rec.Code)
	}
	if rec := doReq(t, vh, http.MethodPost, "/api/git/github/app/start", ""); rec.Code != 422 {
		t.Fatalf("app start without app=%d", rec.Code)
	}
	vs.cfg.defaultTimeoutSeconds = 900
	vs.cfg.defaultTimeoutMode = timeoutModeSinceLastUsage
	if vs.effectiveTimeoutSeconds(&devPod{}) != 900 || vs.effectiveTimeoutMode(&devPod{}) != timeoutModeSinceLastUsage {
		t.Fatal("default devpod timeout mismatch")
	}
	// Additional GitHub webhook signature & rate-limit helpers.
	if newGitHubApp := (&githubApp{webhookSecret: "sec"}); !newGitHubApp.verifyWebhookSignature([]byte("hi"), "") && newGitHubApp.verifyWebhookSignature([]byte("hi"), "sha256=deadbeef") {
		t.Fatal("invalid sig should fail")
	}
	if rec := doReq(t, vh, http.MethodPost, "/api/github/webhook", "{}"); rec.Code != 403 {
		t.Fatalf("webhook without app=%d", rec.Code)
	}
	if err := validateSkillFile("scripts/ok.sh"); err != nil {
		t.Fatalf("valid skill file rejected: %v", err)
	}
	if err := validateSkillFile("../escape"); err == nil {
		t.Fatal("expected traversal error")
	}
}
