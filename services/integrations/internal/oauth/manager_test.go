package oauth

import (
	"context"
	"maps"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

import "opensoftwarefactory/integrations/internal/domain"

const freshTok = "fresh-tok"

type memSecretStore struct {
	data map[string]map[string]string
	mu   sync.Mutex
}

func (m *memSecretStore) ApplySecret(_ context.Context, name string, _, data map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[name] = maps.Clone(data)
	return nil
}

func (m *memSecretStore) Secret(_ context.Context, name string) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[name]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return maps.Clone(v), nil
}

func (m *memSecretStore) DeleteSecret(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, name)
	return nil
}

func TestSingleflightRefreshAndPersist(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	secrets := &memSecretStore{
		data: map[string]map[string]string{
			"sec-twitch-1": {
				"access_token":  "old-tok",
				"refresh_token": "ref-tok",
				"expires_at":    now.Add(2 * time.Minute).Format(time.RFC3339),
			},
		},
	}
	mgr := NewManager(secrets, func(id string) string { return "sec-" + id }, 5*time.Minute)
	mgr.now = func() time.Time { return now }

	var calls atomic.Int32
	mgr.RegisterRefresher("twitch", func(_ context.Context, cur domain.AuthMaterial) (domain.AuthMaterial, error) {
		calls.Add(1)
		time.Sleep(15 * time.Millisecond)
		cur["access_token"] = freshTok
		cur["expires_at"] = now.Add(4 * time.Hour).Format(time.RFC3339)
		return cur, nil
	})

	inst := &domain.Instance{ID: "twitch-1", Kind: "twitch"}
	prov := mgr.Provider(inst)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mat, err := prov.Material(t.Context())
			if err != nil || mat["access_token"] != freshTok {
				t.Errorf("Material=%v err=%v", mat, err)
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("expected singleflight refresh count 1, got %d", calls.Load())
	}
	stored, _ := secrets.Secret(t.Context(), "sec-twitch-1")
	if stored["access_token"] != freshTok {
		t.Fatalf("secret store not updated: %+v", stored)
	}
	if _, err := mgr.ForceRefresh(t.Context(), inst); err != nil {
		t.Fatalf("ForceRefresh err=%v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected ForceRefresh to trigger 2nd refresh, got %d", calls.Load())
	}

	// Always read the current Secret, including changes made outside this process.
	mgr.SetSecretLabels("twitch-1", map[string]string{"env": "test"})
	if _, err := mgr.ForceRefresh(t.Context(), inst); err != nil {
		t.Fatalf("refresh after label change err=%v", err)
	}
	staticInst := &domain.Instance{ID: "static-1", Kind: "linear"}
	secrets.data["sec-static-1"] = map[string]string{"api_key": "lin-1"}
	if mat, err := mgr.Provider(staticInst).Material(t.Context()); err != nil || mat["api_key"] != "lin-1" {
		t.Fatalf("static Material=%v err=%v", mat, err)
	}
	secrets.data["sec-static-1"]["api_key"] = "rotated"
	if mat, err := mgr.Provider(staticInst).Material(t.Context()); err != nil || mat["api_key"] != "rotated" {
		t.Fatal("stale authorization")
	}
	if _, err := mgr.Provider(&domain.Instance{ID: "missing", Kind: "linear"}).Material(t.Context()); err == nil {
		t.Fatal("expected missing secret error")
	}
	if !mgr.needsRefresh(domain.AuthMaterial{"refresh_token": "r", "access_token": ""}) {
		t.Fatal("empty access_token with refresh_token must need refresh")
	}
	if !mgr.needsRefresh(domain.AuthMaterial{"refresh_token": "r", "access_token": "a", "expires_at": "bad"}) {
		t.Fatal("invalid expires_at must trigger refresh")
	}
}
