// Package oauth coordinates singleflight OAuth2 token refresh and durable SecretStore persistence.
package oauth

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

import "opensoftwarefactory/integrations/internal/domain"

// RefreshFunc exchanges a refresh token for updated auth material (must return updated expires_at RFC3339).
type RefreshFunc func(ctx context.Context, current domain.AuthMaterial) (domain.AuthMaterial, error)

// SecretNameFunc maps an instance ID to its Kubernetes Secret name.
type SecretNameFunc func(instanceID string) string

// Manager provides lock-free singleflight OAuth token refresh per instance.
type Manager struct {
	now        func() time.Time
	secrets    domain.SecretStore
	secretName SecretNameFunc
	refreshers map[string]RefreshFunc
	labels     map[string]map[string]string
	cached     map[string]domain.AuthMaterial
	group      singleflight.Group
	skew       time.Duration
	mu         sync.RWMutex
}

// NewManager constructs an OAuth refresh coordinator.
func NewManager(secrets domain.SecretStore, secretName SecretNameFunc, skew time.Duration) *Manager {
	return &Manager{
		secrets:    secrets,
		secretName: secretName,
		skew:       skew,
		now:        time.Now,
		refreshers: map[string]RefreshFunc{},
		labels:     map[string]map[string]string{},
		cached:     map[string]domain.AuthMaterial{},
	}
}

// RegisterRefresher configures refresh handling for one connector kind (e.g., "twitch").
func (m *Manager) RegisterRefresher(kind string, fn RefreshFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshers[kind] = fn
}

// SetSecretLabels overrides Secret metadata labels recorded on refresh writes.
func (m *Manager) SetSecretLabels(instanceID string, labels map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.labels[instanceID] = maps.Clone(labels)
}

// Invalidate drops any ephemeral refreshed token copy for an instance.
func (m *Manager) Invalidate(instanceID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.cached, instanceID)
}

// Provider returns an AuthProvider bound to one connector instance.
func (m *Manager) Provider(inst *domain.Instance) domain.AuthProvider {
	return &instanceAuthProvider{manager: m, inst: inst}
}

// ForceRefresh forces a singleflight token refresh for an instance (used on HTTP 401 retry).
func (m *Manager) ForceRefresh(ctx context.Context, inst *domain.Instance) (domain.AuthMaterial, error) {
	return m.resolve(ctx, inst, true)
}

type instanceAuthProvider struct {
	manager *Manager
	inst    *domain.Instance
}

func (p *instanceAuthProvider) Material(ctx context.Context) (domain.AuthMaterial, error) {
	return p.manager.resolve(ctx, p.inst, false)
}

func (m *Manager) resolve(ctx context.Context, inst *domain.Instance, force bool) (domain.AuthMaterial, error) {
	m.mu.RLock()
	fn := m.refreshers[inst.Kind]
	cached := maps.Clone(m.cached[inst.ID])
	m.mu.RUnlock()

	if !force && len(cached) > 0 && (fn == nil || !m.needsRefresh(cached)) {
		return cached, nil
	}

	raw, err := m.secrets.Secret(ctx, m.secretName(inst.ID))
	if err != nil {
		return nil, err
	}
	mat := domain.AuthMaterial(raw)
	if fn == nil || (!force && !m.needsRefresh(mat)) {
		m.mu.Lock()
		m.cached[inst.ID] = maps.Clone(mat)
		m.mu.Unlock()
		return maps.Clone(mat), nil
	}

	val, err, _ := m.group.Do(inst.ID, func() (any, error) {
		freshRaw, secretErr := m.secrets.Secret(ctx, m.secretName(inst.ID))
		if secretErr != nil {
			return nil, secretErr
		}
		current := domain.AuthMaterial(freshRaw)
		if !force && !m.needsRefresh(current) {
			return current, nil
		}
		updated, refreshErr := fn(ctx, maps.Clone(current))
		if refreshErr != nil {
			return nil, fmt.Errorf("refreshing %s credentials for %q: %w", inst.Kind, inst.ID, refreshErr)
		}
		m.mu.RLock()
		lbls := maps.Clone(m.labels[inst.ID])
		m.mu.RUnlock()
		if len(lbls) == 0 {
			lbls = map[string]string{
				"app.kubernetes.io/part-of":   "opensoftwarefactory",
				"opensoftwarefactory/kind":    inst.Kind,
				"opensoftwarefactory/conn-id": inst.ID,
			}
		}
		if applyErr := m.secrets.ApplySecret(ctx, m.secretName(inst.ID), lbls, map[string]string(updated)); applyErr != nil {
			return nil, fmt.Errorf("persisting refreshed credentials: %w", applyErr)
		}
		m.mu.Lock()
		m.cached[inst.ID] = maps.Clone(updated)
		m.mu.Unlock()
		return updated, nil
	})
	if err != nil {
		return nil, err
	}
	out, ok := val.(domain.AuthMaterial)
	if !ok {
		return nil, fmt.Errorf("unexpected oauth refresh result %T", val)
	}
	return maps.Clone(out), nil
}

func (m *Manager) needsRefresh(mat domain.AuthMaterial) bool {
	if strings.TrimSpace(mat["refresh_token"]) == "" {
		return false
	}
	if strings.TrimSpace(mat["access_token"]) == "" {
		return true
	}
	rawExp := strings.TrimSpace(mat["expires_at"])
	if rawExp == "" {
		return false
	}
	exp, err := time.Parse(time.RFC3339, rawExp)
	if err != nil {
		return true
	}
	return !m.now().Add(m.skew).Before(exp)
}
