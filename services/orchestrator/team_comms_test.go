package main

import (
	"context"
	"strings"
	"testing"
)

import "github.com/nats-io/nats.go/jetstream"

import "opensoftwarefactory/orchestrator/pipeline"

type fakeJS struct {
	jetstream.JetStream
	stream *fakeStream
}

//nolint:gocritic // hugeParam: signature dictated by jetstream.JetStream interface.
func (f *fakeJS) CreateOrUpdateStream(_ context.Context, _ jetstream.StreamConfig) (jetstream.Stream, error) {
	return f.stream, nil
}

func (f *fakeJS) Stream(_ context.Context, _ string) (jetstream.Stream, error) {
	return f.stream, nil
}

func (f *fakeJS) Publish(_ context.Context, subject string, payload []byte, _ ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	f.stream.nextSeq++
	seq := f.stream.nextSeq
	f.stream.msgs = append(f.stream.msgs, &jetstream.RawStreamMsg{Subject: subject, Sequence: seq, Data: append([]byte(nil), payload...)})
	return &jetstream.PubAck{Stream: teamCommsStream, Sequence: seq}, nil
}

type fakeStream struct {
	jetstream.Stream
	consumers map[string]*fakeConsumer
	msgs      []*jetstream.RawStreamMsg
	nextSeq   uint64
}

//nolint:gocritic // hugeParam: signature dictated by jetstream.Stream interface.
func (s *fakeStream) CreateOrUpdateConsumer(_ context.Context, cfg jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	c, ok := s.consumers[cfg.Durable]
	if !ok {
		c = &fakeConsumer{stream: s, filter: cfg.FilterSubject}
		s.consumers[cfg.Durable] = c
	}
	return c, nil
}

func (s *fakeStream) GetLastMsgForSubject(_ context.Context, subject string) (*jetstream.RawStreamMsg, error) {
	for i := len(s.msgs) - 1; i >= 0; i-- {
		if s.msgs[i].Subject == subject {
			return s.msgs[i], nil
		}
	}
	return nil, jetstream.ErrMsgNotFound
}

func (s *fakeStream) GetMsg(_ context.Context, seq uint64, _ ...jetstream.GetMsgOpt) (*jetstream.RawStreamMsg, error) {
	for _, m := range s.msgs {
		if m.Sequence >= seq {
			return m, nil
		}
	}
	return nil, jetstream.ErrMsgNotFound
}

type fakeConsumer struct {
	jetstream.Consumer
	stream   *fakeStream
	filter   string
	ackFloor uint64
}

func (c *fakeConsumer) FetchNoWait(maxMsgs int) (jetstream.MessageBatch, error) {
	ch := make(chan jetstream.Msg, maxMsgs)
	count := 0
	for _, m := range c.stream.msgs {
		if m.Subject == c.filter && m.Sequence > c.ackFloor && count < maxMsgs {
			ch <- &fakeJSMsg{raw: m, cons: c}
			count++
		}
	}
	close(ch)
	return &fakeBatch{ch: ch}, nil
}

func (c *fakeConsumer) Info(_ context.Context) (*jetstream.ConsumerInfo, error) {
	var pending uint64
	for _, m := range c.stream.msgs {
		if m.Subject == c.filter && m.Sequence > c.ackFloor {
			pending++
		}
	}
	return &jetstream.ConsumerInfo{
		AckFloor:   jetstream.SequenceInfo{Stream: c.ackFloor},
		NumPending: pending,
	}, nil
}

type fakeBatch struct {
	jetstream.MessageBatch
	ch chan jetstream.Msg
}

func (b *fakeBatch) Messages() <-chan jetstream.Msg { return b.ch }
func (b *fakeBatch) Error() error                   { return nil }

type fakeJSMsg struct {
	jetstream.Msg
	raw  *jetstream.RawStreamMsg
	cons *fakeConsumer
}

func (m *fakeJSMsg) Data() []byte { return m.raw.Data }
func (m *fakeJSMsg) Metadata() (*jetstream.MsgMetadata, error) {
	return &jetstream.MsgMetadata{Sequence: jetstream.SequencePair{Stream: m.raw.Sequence}}, nil
}

func (m *fakeJSMsg) DoubleAck(_ context.Context) error {
	if m.raw.Sequence > m.cons.ackFloor {
		m.cons.ackFloor = m.raw.Sequence
	}
	return nil
}

func (m *fakeJSMsg) Nak() error { return nil }

func TestJetStreamCommsLifecycle(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	js := &fakeJS{stream: &fakeStream{consumers: map[string]*fakeConsumer{}}}
	c := newJetStreamComms(js, store, testTeamCommsSettings())

	trace := testSampleTraceID
	team := "teams/" + trace + "/squad"
	channels := []pipeline.TeamChannel{
		{ID: "room", Members: []string{"lead", "coder", pipeline.HumanMember}},
	}
	if err := c.EnsureTeam(ctx, trace, team, channels); err != nil {
		t.Fatalf("EnsureTeam = %v", err)
	}

	m1, err := c.Publish(ctx, trace, team, "room", "lead", "start task", false, 0)
	if err != nil || m1.Seq != 1 {
		t.Fatalf("Publish 1 = %+v, %v", m1, err)
	}
	// Duplicate non-repeat publish collapses onto seq 1.
	dup, err := c.Publish(ctx, trace, team, "room", "lead", "start task", false, 0)
	if err != nil || dup.Seq != 1 {
		t.Fatalf("dup Publish = %+v, %v", dup, err)
	}

	// Lead sees no unread (self-authored ackSelfOnly clears pending).
	leadPending, err := c.ChannelPending(ctx, trace, team, "lead", channels)
	if err != nil || len(leadPending) != 0 {
		t.Fatalf("leadPending = %+v, %v", leadPending, err)
	}
	// Coder sees 1 unread; MarkNotified + NotifiedSeqs roundtrip cleanly.
	coderPending, err := c.ChannelPending(ctx, trace, team, "coder", channels)
	if err != nil || len(coderPending) != 1 || coderPending[0].Unread != 1 {
		t.Fatalf("coderPending = %+v, %v", coderPending, err)
	}
	if markErr := c.MarkNotified(ctx, trace, team, "coder", map[string]uint64{"room": 1}); markErr != nil {
		t.Fatal(markErr)
	}
	notified, err := c.NotifiedSeqs(ctx, trace, team, "coder")
	if err != nil || notified["room"] != 1 {
		t.Fatalf("notified = %v, %v", notified, err)
	}

	pulled, rem, err := c.Pull(ctx, trace, team, "coder", "room", 5)
	if err != nil || len(pulled) != 1 || rem != 0 || !strings.Contains(pulled[0].Text, "start task") {
		t.Fatalf("Pull = (%+v, %d, %v)", pulled, rem, err)
	}
	if _, err := c.Publish(ctx, trace, team, "room", "coder", "question for human", true, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Publish(ctx, trace, team, "room", "coder", "follow up", true, 0); err != nil {
		t.Fatal(err)
	}
	// ListMessages on empty channel and with limit=1.
	if emptyMsgs, latest, listErr := c.ListMessages(ctx, trace, team, "empty-room", 0, 0); listErr != nil || len(emptyMsgs) != 0 || latest != 0 {
		t.Fatalf("empty ListMessages = (%v, %d, %v)", emptyMsgs, latest, listErr)
	}
	if oneMsg, _, listErr := c.ListMessages(ctx, trace, team, "room", 0, 1); listErr != nil || len(oneMsg) != 1 {
		t.Fatalf("limited ListMessages = (%v, %v)", oneMsg, listErr)
	}
	// Ack with explicit seq stops at seq; then ack all clears remaining.
	if acked, ackErr := c.Ack(ctx, trace, team, pipeline.HumanMember, "room", 2); ackErr != nil || acked != 2 {
		t.Fatalf("partial Ack = (%d, %v)", acked, ackErr)
	}
	if acked, ackErr := c.Ack(ctx, trace, team, pipeline.HumanMember, "room", 0); ackErr != nil || acked < 3 {
		t.Fatalf("Ack = (%d, %v)", acked, ackErr)
	}
	if cur, pend, curErr := c.ConsumerCursor(ctx, trace, team, pipeline.HumanMember, "room"); curErr != nil || cur < 3 || pend != 0 {
		t.Fatalf("ConsumerCursor = (%d, %d, %v)", cur, pend, curErr)
	}
	if tok := safeSubjectToken("!!!"); tok == "" {
		t.Fatal("safeSubjectToken must fallback cleanly")
	}

	// Self message followed by another member's message: ackSelfOnly stops cleanly at non-self message,
	// Pull skips self message, and Pull(limit=1) reports remaining=1.
	if _, err := c.Publish(ctx, trace, team, "room", "coder", "coder note 1", true, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Publish(ctx, trace, team, "room", "lead", "lead question 1", true, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Publish(ctx, trace, team, "room", "lead", "lead question 2", true, 0); err != nil {
		t.Fatal(err)
	}
	// Restricted channel direction summaries in ChannelPending.
	oneWay := []pipeline.TeamChannel{
		{ID: "room", Members: []string{"lead", "coder", pipeline.HumanMember}, Senders: []string{"lead"}},
		{ID: "ignored", Members: []string{"lead", "human"}},
	}
	if sum, pErr := c.ChannelPending(ctx, trace, team, "coder", oneWay); pErr != nil || len(sum) != 1 || sum[0].CanSend {
		t.Fatalf("restricted pending = (%+v, %v)", sum, pErr)
	}
	legacyOneWay := []pipeline.TeamChannel{{ID: "room", Members: []string{"lead", "coder"}, From: "lead"}}
	if sum, pErr := c.ChannelPending(ctx, trace, team, "coder", legacyOneWay); pErr != nil || len(sum) != 1 || sum[0].CanSend {
		t.Fatalf("legacy one-way pending = (%+v, %v)", sum, pErr)
	}
	// ListMessages with afterSeq >= latest returns nil without error.
	if fresh, latest, listErr := c.ListMessages(ctx, trace, team, "room", 999, 0); listErr != nil || len(fresh) != 0 || latest == 0 {
		t.Fatalf("tail ListMessages = (%v, %d, %v)", fresh, latest, listErr)
	}
	// Nil store NotifiedSeqs and MarkNotified behave as empty/no-op cleanly.
	noStore := newJetStreamComms(js, nil, testTeamCommsSettings())
	if seqs, err := noStore.NotifiedSeqs(ctx, trace, team, "coder"); err != nil || len(seqs) != 0 {
		t.Fatalf("nil store NotifiedSeqs = (%v, %v)", seqs, err)
	}
	if err := noStore.MarkNotified(ctx, trace, team, "coder", map[string]uint64{"room": 1}); err != nil {
		t.Fatal(err)
	}
	batch1, rem1, pErr := c.Pull(ctx, trace, team, "coder", "room", 1)
	if pErr != nil || len(batch1) != 1 || rem1 != 1 {
		t.Fatalf("Pull limit=1 = (%+v, %d, %v)", batch1, rem1, pErr)
	}
	batch2, rem2, pErr := c.Pull(ctx, trace, team, "coder", "room", 10)
	if pErr != nil || len(batch2) != 1 || rem2 != 0 {
		t.Fatalf("Pull rest = (%+v, %d, %v)", batch2, rem2, pErr)
	}

	// Verify ackSelfOnly stops at non-self messages and Ack(seq) stops at seq boundary.
	if err := c.EnsureTeam(ctx, trace, team, []pipeline.TeamChannel{{ID: "room2", Members: []string{"lead", "coder"}}}); err != nil {
		t.Fatal(err)
	}
	msg1, _ := c.Publish(ctx, trace, team, "room2", "lead", "self first", true, 0)
	_, _ = c.Publish(ctx, trace, team, "room2", "coder", "reply second", true, 0)
	_, _ = c.ChannelPending(ctx, trace, team, "lead", []pipeline.TeamChannel{{ID: "room2", Members: []string{"lead", "coder"}}})
	if acked, ackErr := c.Ack(ctx, trace, team, "lead", "room2", msg1.Seq); ackErr != nil || acked != msg1.Seq {
		t.Fatalf("partial Ack = (%d, %v), want (%d, nil)", acked, ackErr, msg1.Seq)
	}
	if pulled, rem, curErr := c.ConsumerCursor(ctx, trace, team, "lead", "room2"); curErr != nil || pulled != msg1.Seq || rem != 1 {
		t.Fatalf("ConsumerCursor = (%d, %d, %v), want (%d, 1, nil)", pulled, rem, curErr, msg1.Seq)
	}
	if markErr := c.MarkNotified(ctx, trace, team, "coder", map[string]uint64{"room": 1}); markErr != nil {
		t.Fatal(markErr)
	}
}
