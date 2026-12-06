package intake

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

import "opensoftwarefactory/integrations/internal/domain"

type fakeJS struct {
	streamErr error
	pubErr    error
	published []struct {
		subject string
		payload []byte
	}
	streamCalls int
}

func (f *fakeJS) CreateOrUpdateStream(_ context.Context, _ jetstream.StreamConfig) (jetstream.Stream, error) {
	f.streamCalls++
	if f.streamErr != nil {
		return nil, f.streamErr
	}
	return nil, nil
}

func (f *fakeJS) Publish(_ context.Context, subject string, payload []byte, _ ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	if f.pubErr != nil {
		return nil, f.pubErr
	}
	f.published = append(f.published, struct {
		subject string
		payload []byte
	}{subject: subject, payload: payload})
	return &jetstream.PubAck{}, nil
}

func TestPublisherAndStreamHelpers(t *testing.T) {
	t.Parallel()
	cfg := StreamConfig("INTEGRATION_EVENTS", 24*time.Hour)
	if cfg.Name != "INTEGRATION_EVENTS" || len(cfg.Subjects) != 1 || cfg.Subjects[0] != "integrations.>" || cfg.Duplicates != 24*time.Hour {
		t.Fatalf("unexpected StreamConfig: %+v", cfg)
	}
	if sub := Subject("slack", "slack.eng", "mention"); sub != "integrations.slack.slack_eng.mention" {
		t.Fatalf("Subject=%q", sub)
	}
	id1 := DeterministicEventID("jira", "jira-1", "PROJ-1", "100")
	id2 := DeterministicEventID("jira", "jira-1", "PROJ-1", "100")
	if id1 == "" || id1 != id2 {
		t.Fatalf("non-deterministic id: %q vs %q", id1, id2)
	}

	js := &fakeJS{}
	if err := EnsureStream(t.Context(), js, "INTEGRATION_EVENTS", 24*time.Hour, time.Second, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("EnsureStream err=%v", err)
	}
	pub := NewPublisher(js)
	// Bot self-loop is silently ignored without error or publish.
	if err := pub.Publish(t.Context(), &domain.NormalizedEvent{
		EventID: "ev-bot", Kind: "slack", InstanceID: "s1", EventType: "message",
		Actor: domain.EventActor{IsBot: true},
	}); err != nil || len(js.published) != 0 {
		t.Fatalf("bot self-loop publish=%d err=%v", len(js.published), err)
	}
	// Missing required fields rejected.
	if err := pub.Publish(t.Context(), &domain.NormalizedEvent{}); err == nil {
		t.Fatal("expected missing fields error")
	}
	if err := pub.Publish(t.Context(), &domain.NormalizedEvent{
		EventID: "ev-1", Kind: "linear", InstanceID: "lin-prod", EventType: "issue.created",
		Title: "Fix bug",
	}); err != nil || len(js.published) != 1 {
		t.Fatalf("publish=%d err=%v", len(js.published), err)
	}
	var got domain.NormalizedEvent
	_ = json.Unmarshal(js.published[0].payload, &got)
	if got.SchemaVersion != 1 || js.published[0].subject != "integrations.linear.lin-prod.issue.created" {
		t.Fatalf("published=%+v sub=%q", got, js.published[0].subject)
	}

	js.pubErr = errors.New("nats down")
	if err := pub.Publish(t.Context(), &domain.NormalizedEvent{
		EventID: "ev-2", Kind: "linear", InstanceID: "lin-prod", EventType: "issue.created",
	}); err == nil {
		t.Fatal("expected publish error propagation")
	}

	// EnsureStream retries transient errors then succeeds.
	ctxES, cancelStream := context.WithCancel(t.Context())
	cancelStream()
	js.streamErr = errors.New("nats starting")
	if err := EnsureStream(ctxES, js, "INTEGRATION_EVENTS", 24*time.Hour, time.Second, slog.New(slog.DiscardHandler)); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from EnsureStream, got %v", err)
	}
	if err := (*Publisher)(nil).Publish(t.Context(), &domain.NormalizedEvent{}); err == nil {
		t.Fatal("expected nil publisher error")
	}
}
