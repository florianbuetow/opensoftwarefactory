package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

import "github.com/nats-io/nats.go/jetstream"

import "opensoftwarefactory/orchestrator/pipeline"

const (
	teamCommsStream  = "FACTORY_TEAM_COMMS"
	teamCommsCreator = "orchestrator"
)

// jetStreamComms implements pipeline.TeamComms over NATS JetStream stream FACTORY_TEAM_COMMS
// with Blobstore persistence for per-member pull_messages notification markers.
type jetStreamComms struct {
	js         jetstream.JetStream
	store      pipeline.Store
	streamErr  error
	teamLocks  map[string]*sync.Mutex
	settings   teamCommsSettings
	streamOnce sync.Once
	mu         sync.Mutex
}

func newJetStreamComms(js jetstream.JetStream, store pipeline.Store, settings teamCommsSettings) *jetStreamComms {
	return &jetStreamComms{
		js:        js,
		store:     store,
		settings:  settings,
		teamLocks: map[string]*sync.Mutex{},
	}
}

func (c *jetStreamComms) lockFor(key string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.teamLocks[key]
	if !ok {
		m = &sync.Mutex{}
		c.teamLocks[key] = m
	}
	return m
}

func (c *jetStreamComms) ensureStream(ctx context.Context) (jetstream.Stream, error) {
	c.streamOnce.Do(func() {
		_, c.streamErr = c.js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
			Name:              teamCommsStream,
			Subjects:          []string{"team.>"},
			Retention:         jetstream.LimitsPolicy,
			MaxAge:            c.settings.MaxAge,
			MaxMsgsPerSubject: c.settings.MaxMsgsPerSubject,
		})
	})
	if c.streamErr != nil {
		return nil, fmt.Errorf("ensuring stream %s: %w", teamCommsStream, c.streamErr)
	}
	return c.js.Stream(ctx, teamCommsStream)
}

func shortHash(v string, hexChars int) string {
	sum := sha256.Sum256([]byte(v))
	out := hex.EncodeToString(sum[:])
	if hexChars > 0 && hexChars < len(out) {
		return out[:hexChars]
	}
	return out
}

func safeSubjectToken(v string) string {
	var b strings.Builder
	for _, r := range v {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return shortHash(v, 12)
	}
	return b.String()
}

func teamChannelSubject(traceID, team, channel string) string {
	return fmt.Sprintf("team.%s.%s.%s", safeSubjectToken(traceID), shortHash(team, 12), shortHash(channel, 12))
}

func teamConsumerName(team, channel, member string) string {
	return fmt.Sprintf("tm_%s_%s_%s", shortHash(team, 10), shortHash(channel, 10), shortHash(member, 10))
}

func (c *jetStreamComms) ensureConsumer(ctx context.Context, stream jetstream.Stream, traceID, team, channel, member string) (jetstream.Consumer, error) {
	return stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Durable:       teamConsumerName(team, channel, member),
		FilterSubject: teamChannelSubject(traceID, team, channel),
		AckPolicy:     jetstream.AckExplicitPolicy,
		DeliverPolicy: jetstream.DeliverAllPolicy,
		AckWait:       c.settings.AckWait,
	})
}

func (c *jetStreamComms) EnsureTeam(ctx context.Context, traceID, team string, channels []pipeline.TeamChannel) error {
	stream, err := c.ensureStream(ctx)
	if err != nil {
		return err
	}
	for _, ch := range channels {
		for _, member := range ch.Members {
			if member == pipeline.WorkflowSender || member == "" {
				continue
			}
			if _, err := c.ensureConsumer(ctx, stream, traceID, team, ch.ID, member); err != nil {
				return fmt.Errorf("ensuring consumer for member %q on channel %q: %w", member, ch.ID, err)
			}
		}
	}
	return nil
}

func (c *jetStreamComms) Publish(ctx context.Context, traceID, team, channel, from, text string, repeat bool, afterSeq uint64) (pipeline.TeamCommsMessage, error) {
	mu := c.lockFor(team + "/" + channel)
	mu.Lock()
	defer mu.Unlock()

	stream, err := c.ensureStream(ctx)
	if err != nil {
		return pipeline.TeamCommsMessage{}, err
	}
	subj := teamChannelSubject(traceID, team, channel)
	if !repeat {
		raw, getErr := stream.GetLastMsgForSubject(ctx, subj)
		if getErr == nil {
			var last pipeline.TeamCommsMessage
			if json.Unmarshal(raw.Data, &last) == nil {
				last.Seq = raw.Sequence
				if last.From == from && last.Text == text && last.Seq > afterSeq {
					return last, nil
				}
			}
		} else if !errors.Is(getErr, jetstream.ErrMsgNotFound) {
			return pipeline.TeamCommsMessage{}, fmt.Errorf("inspecting channel %q: %w", channel, getErr)
		}
	}

	msg := pipeline.TeamCommsMessage{
		Channel: channel,
		From:    from,
		Text:    text,
		Sent:    time.Now().UTC().Format("2006-01-02T15:04:05.000000Z07:00"),
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		return pipeline.TeamCommsMessage{}, err
	}
	ack, err := c.js.Publish(ctx, subj, payload)
	if err != nil {
		return pipeline.TeamCommsMessage{}, fmt.Errorf("publishing to channel %q: %w", channel, err)
	}
	msg.Seq = ack.Sequence
	return msg, nil
}

func (c *jetStreamComms) ListMessages(ctx context.Context, traceID, team, channel string, afterSeq uint64, limit int) ([]pipeline.TeamCommsMessage, uint64, error) {
	stream, err := c.ensureStream(ctx)
	if err != nil {
		return nil, 0, err
	}
	subj := teamChannelSubject(traceID, team, channel)
	lastRaw, err := stream.GetLastMsgForSubject(ctx, subj)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("reading latest message on channel %q: %w", channel, err)
	}
	latestSeq := lastRaw.Sequence
	if latestSeq <= afterSeq {
		return nil, latestSeq, nil
	}
	cursor := afterSeq + 1
	if cursor == 0 {
		cursor = 1
	}
	var out []pipeline.TeamCommsMessage
	for cursor <= latestSeq {
		raw, getErr := stream.GetMsg(ctx, cursor, jetstream.WithGetMsgSubject(subj))
		if errors.Is(getErr, jetstream.ErrMsgNotFound) {
			break
		}
		if getErr != nil {
			return nil, latestSeq, fmt.Errorf("reading message %d on channel %q: %w", cursor, channel, getErr)
		}
		var m pipeline.TeamCommsMessage
		if jsonErr := json.Unmarshal(raw.Data, &m); jsonErr != nil {
			return nil, latestSeq, fmt.Errorf("decoding message %d on channel %q: %w", raw.Sequence, channel, jsonErr)
		}
		m.Seq = raw.Sequence
		out = append(out, m)
		if limit > 0 && len(out) >= limit {
			break
		}
		cursor = raw.Sequence + 1
	}
	return out, latestSeq, nil
}

func (c *jetStreamComms) ChannelPending(ctx context.Context, traceID, team, member string, channels []pipeline.TeamChannel) ([]pipeline.TeamChannelSummary, error) {
	stream, err := c.ensureStream(ctx)
	if err != nil {
		return nil, err
	}
	var summaries []pipeline.TeamChannelSummary
	for _, ch := range channels {
		if !containsStr(ch.Members, member) {
			continue
		}
		pulled, _, curErr := c.consumerCursorWithStream(ctx, stream, traceID, team, member, ch.ID)
		if curErr != nil {
			return nil, curErr
		}
		msgs, _, listErr := c.ListMessages(ctx, traceID, team, ch.ID, pulled, 0)
		if listErr != nil {
			return nil, listErr
		}
		unread := 0
		var latest uint64
		seenSender := map[string]bool{}
		var senders []string
		for _, m := range msgs {
			if m.From != member {
				unread++
				if m.Seq > latest {
					latest = m.Seq
				}
				if !seenSender[m.From] {
					seenSender[m.From] = true
					senders = append(senders, m.From)
				}
			}
		}
		if unread == 0 && len(msgs) > 0 {
			// Only self-authored messages sit after pulledSeq; ack them so consumer NumPending stays exact.
			if _, ackErr := c.ackSelfOnly(ctx, stream, traceID, team, member, ch.ID); ackErr != nil {
				return nil, ackErr
			}
			continue
		}
		if unread > 0 {
			canSend := len(ch.Senders) == 0 && ch.From == ""
			if !canSend {
				if len(ch.Senders) > 0 {
					canSend = containsStr(ch.Senders, member)
				} else {
					canSend = ch.From == member
				}
			}
			summaries = append(summaries, pipeline.TeamChannelSummary{
				Channel:   ch.ID,
				Members:   append([]string(nil), ch.Members...),
				CanSend:   canSend,
				Unread:    unread,
				LatestSeq: latest,
				Senders:   senders,
			})
		}
	}
	return summaries, nil
}

func (c *jetStreamComms) Pull(ctx context.Context, traceID, team, member, channel string, limit int) ([]pipeline.TeamCommsMessage, int, error) {
	stream, err := c.ensureStream(ctx)
	if err != nil {
		return nil, 0, err
	}
	cons, err := c.ensureConsumer(ctx, stream, traceID, team, channel, member)
	if err != nil {
		return nil, 0, err
	}
	var out []pipeline.TeamCommsMessage
	for {
		batchSize := c.settings.PullBatchSize
		if limit > 0 {
			batchSize = limit - len(out)
			if batchSize <= 0 {
				break
			}
		}
		batch, fetchErr := cons.FetchNoWait(batchSize)
		if fetchErr != nil {
			return nil, 0, fmt.Errorf("fetching channel %q for %q: %w", channel, member, fetchErr)
		}
		count := 0
		for raw := range batch.Messages() {
			count++
			meta, metaErr := raw.Metadata()
			if metaErr != nil {
				return nil, 0, errors.Join(metaErr, raw.Nak())
			}
			var m pipeline.TeamCommsMessage
			if jsonErr := json.Unmarshal(raw.Data(), &m); jsonErr != nil {
				return nil, 0, errors.Join(jsonErr, raw.Term())
			}
			m.Seq = meta.Sequence.Stream
			if ackErr := raw.DoubleAck(ctx); ackErr != nil {
				return nil, 0, ackErr
			}
			if m.From != member {
				out = append(out, m)
			}
		}
		if batchErr := batch.Error(); batchErr != nil {
			return nil, 0, batchErr
		}
		if count < batchSize || (limit > 0 && len(out) >= limit) {
			break
		}
	}
	pending, pendErr := c.ChannelPending(ctx, traceID, team, member, []pipeline.TeamChannel{{ID: channel, Members: []string{member}}})
	if pendErr != nil {
		return out, 0, pendErr
	}
	if len(pending) == 0 {
		return out, 0, nil
	}
	return out, pending[0].Unread, nil
}

func (c *jetStreamComms) ackSelfOnly(ctx context.Context, stream jetstream.Stream, traceID, team, member, channel string) (uint64, error) {
	cons, err := c.ensureConsumer(ctx, stream, traceID, team, channel, member)
	if err != nil {
		return 0, err
	}
	for {
		batchSize := c.settings.PullBatchSize
		batch, fetchErr := cons.FetchNoWait(batchSize)
		if fetchErr != nil {
			return 0, fetchErr
		}
		count := 0
		stopped := false
		for raw := range batch.Messages() {
			count++
			var m pipeline.TeamCommsMessage
			if json.Unmarshal(raw.Data(), &m) == nil && m.From == member && !stopped {
				if ackErr := raw.DoubleAck(ctx); ackErr != nil {
					return 0, ackErr
				}
			} else {
				stopped = true
				if nakErr := raw.Nak(); nakErr != nil {
					return 0, nakErr
				}
			}
		}
		if batchErr := batch.Error(); batchErr != nil {
			return 0, batchErr
		}
		if count < batchSize || stopped {
			break
		}
	}
	info, infoErr := cons.Info(ctx)
	if infoErr != nil {
		return 0, infoErr
	}
	return info.AckFloor.Stream, nil
}

func (c *jetStreamComms) Ack(ctx context.Context, traceID, team, member, channel string, seq uint64) (uint64, error) {
	stream, err := c.ensureStream(ctx)
	if err != nil {
		return 0, err
	}
	cons, err := c.ensureConsumer(ctx, stream, traceID, team, channel, member)
	if err != nil {
		return 0, err
	}
	for {
		batchSize := c.settings.PullBatchSize
		batch, fetchErr := cons.FetchNoWait(batchSize)
		if fetchErr != nil {
			return 0, fetchErr
		}
		count := 0
		nacked := false
		for raw := range batch.Messages() {
			count++
			meta, metaErr := raw.Metadata()
			if metaErr != nil {
				return 0, errors.Join(metaErr, raw.Nak())
			}
			if seq > 0 && meta.Sequence.Stream > seq {
				nacked = true
				if nakErr := raw.Nak(); nakErr != nil {
					return 0, nakErr
				}
				continue
			}
			if ackErr := raw.DoubleAck(ctx); ackErr != nil {
				return 0, ackErr
			}
		}
		if batchErr := batch.Error(); batchErr != nil {
			return 0, batchErr
		}
		if count < batchSize || nacked {
			break
		}
	}
	info, err := cons.Info(ctx)
	if err != nil {
		return 0, err
	}
	if err := c.MarkNotified(ctx, traceID, team, member, map[string]uint64{channel: info.AckFloor.Stream}); err != nil {
		return info.AckFloor.Stream, err
	}
	return info.AckFloor.Stream, nil
}

func (c *jetStreamComms) consumerCursorWithStream(ctx context.Context, stream jetstream.Stream, traceID, team, member, channel string) (pulledSeq, numPending uint64, err error) {
	cons, err := c.ensureConsumer(ctx, stream, traceID, team, channel, member)
	if err != nil {
		return 0, 0, err
	}
	info, err := cons.Info(ctx)
	if err != nil {
		return 0, 0, err
	}
	return info.AckFloor.Stream, info.NumPending, nil
}

func (c *jetStreamComms) ConsumerCursor(ctx context.Context, traceID, team, member, channel string) (pulledSeq, numPending uint64, err error) {
	stream, err := c.ensureStream(ctx)
	if err != nil {
		return 0, 0, err
	}
	return c.consumerCursorWithStream(ctx, stream, traceID, team, member, channel)
}

func notifiedBlobID(team, member string) string {
	return team + "/comms/" + member + ".json"
}

func (c *jetStreamComms) NotifiedSeqs(ctx context.Context, _, team, member string) (map[string]uint64, error) {
	out := map[string]uint64{}
	if c.store == nil {
		return out, nil
	}
	data, err := c.store.Get(ctx, notifiedBlobID(team, member))
	if errors.Is(err, pipeline.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *jetStreamComms) MarkNotified(ctx context.Context, traceID, team, member string, seqs map[string]uint64) error {
	if c.store == nil || len(seqs) == 0 {
		return nil
	}
	mu := c.lockFor(team + "/notified/" + member)
	mu.Lock()
	defer mu.Unlock()

	cur, err := c.NotifiedSeqs(ctx, traceID, team, member)
	if err != nil {
		return err
	}
	changed := false
	for ch, seq := range seqs {
		if seq > cur[ch] {
			cur[ch] = seq
			changed = true
		}
	}
	if !changed {
		return nil
	}
	data, err := json.Marshal(cur)
	if err != nil {
		return err
	}
	return c.store.Put(ctx, notifiedBlobID(team, member), data, pipeline.Meta{Creator: teamCommsCreator, TraceID: traceID})
}

func containsStr(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
