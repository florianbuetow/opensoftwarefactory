// Package intake provisions and publishes normalized events to JetStream INTEGRATION_EVENTS.
package intake

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

import "opensoftwarefactory/integrations/internal/domain"

// JetStreamClient abstracts JetStream operations used by intake publishing and tests.
type JetStreamClient interface {
	CreateOrUpdateStream(ctx context.Context, cfg jetstream.StreamConfig) (jetstream.Stream, error)
	Publish(ctx context.Context, subject string, payload []byte, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error)
}

// StreamConfig returns the required JetStream configuration for INTEGRATION_EVENTS.
func StreamConfig(name string, duplicates time.Duration) jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name:         name,
		Subjects:     []string{"integrations.>"},
		Retention:    jetstream.LimitsPolicy,
		Discard:      jetstream.DiscardNew,
		Storage:      jetstream.FileStorage,
		Replicas:     1,
		MaxConsumers: -1,
		MaxMsgs:      -1,
		MaxBytes:     -1,
		MaxMsgSize:   -1,
		Duplicates:   duplicates,
	}
}

// EnsureStream ensures INTEGRATION_EVENTS exists before webhook/poller ingestion starts.
func EnsureStream(ctx context.Context, js JetStreamClient, name string, duplicates, retryInterval time.Duration, log *slog.Logger) error {
	cfg := StreamConfig(name, duplicates)
	for {
		if _, err := js.CreateOrUpdateStream(ctx, cfg); err == nil {
			return nil
		} else if ctx.Err() != nil {
			return ctx.Err()
		} else if log != nil {
			log.Warn("waiting to provision integration event stream", "stream", name, "error", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryInterval):
		}
	}
}

// Subject builds the JetStream publish subject for one normalized integration event.
func Subject(kind, instanceID, eventType string) string {
	cleanInstance := strings.ReplaceAll(strings.TrimSpace(instanceID), ".", "_")
	cleanEvent := strings.TrimSpace(eventType)
	if cleanEvent == "" {
		cleanEvent = "event"
	}
	return fmt.Sprintf("integrations.%s.%s.%s", strings.TrimSpace(kind), cleanInstance, cleanEvent)
}

// DeterministicEventID computes a stable JetStream deduplication message ID from key parts.
func DeterministicEventID(kind, instanceID string, parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		if _, err := h.Write([]byte(part)); err != nil {
			return ""
		}
		if _, err := h.Write([]byte{0}); err != nil {
			return ""
		}
	}
	sum := hex.EncodeToString(h.Sum(nil))[:16]
	return fmt.Sprintf("%s:%s:%s", kind, instanceID, sum)
}

// Publisher validates and publishes normalized integration events to JetStream.
type Publisher struct {
	js JetStreamClient
}

// NewPublisher creates a JetStream event publisher.
func NewPublisher(js JetStreamClient) *Publisher {
	return &Publisher{js: js}
}

// Publish publishes one normalized event using Msg-Id deduplication and suppresses bot self-loops.
func (p *Publisher) Publish(ctx context.Context, ev *domain.NormalizedEvent) error {
	if p == nil || p.js == nil {
		return errors.New("JetStream is not connected")
	}
	if ev == nil {
		return errors.New("event is required")
	}
	if ev.Actor.IsBot {
		return nil
	}
	if strings.TrimSpace(ev.EventID) == "" || strings.TrimSpace(ev.Kind) == "" || strings.TrimSpace(ev.InstanceID) == "" || strings.TrimSpace(ev.EventType) == "" {
		return errors.New("event_id, kind, instance_id, and event_type are required")
	}
	cp := *ev
	cp.SchemaVersion = 1
	if cp.OccurredAt.IsZero() {
		cp.OccurredAt = time.Now().UTC()
	}
	payload, err := json.Marshal(&cp)
	if err != nil {
		return err
	}
	_, err = p.js.Publish(ctx, Subject(cp.Kind, cp.InstanceID, cp.EventType), payload, jetstream.WithMsgID(cp.EventID))
	return err
}
