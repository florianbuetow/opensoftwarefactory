package providers

import (
	"context"
	"encoding/json"
	"testing"
)

import "opensoftwarefactory/integrations/internal/domain"

type fakeProvider string

func (f fakeProvider) Kind() string { return string(f) }
func (f fakeProvider) Metadata() domain.ProviderMetadata {
	return domain.ProviderMetadata{Kind: string(f), DisplayName: string(f)}
}

func (f fakeProvider) ValidateConfig(raw json.RawMessage, _ domain.AuthMaterial) (json.RawMessage, error) {
	return raw, nil
}

func (f fakeProvider) TestConnection(context.Context, json.RawMessage, domain.AuthMaterial) (domain.ProbeResult, error) {
	return domain.ProbeResult{OK: true}, nil
}

func TestRegistrySortedMetadata(t *testing.T) {
	t.Parallel()
	r := NewRegistry()
	r.Register(nil)
	r.Register(fakeProvider("twitch"))
	r.Register(fakeProvider("discord"))
	if _, ok := r.Get("twitch"); !ok {
		t.Fatal("missing twitch")
	}
	meta := r.Metadata()
	if len(meta) != 2 || meta[0].Kind != "discord" || meta[1].Kind != "twitch" {
		t.Fatalf("unexpected sorted metadata: %+v", meta)
	}
}
