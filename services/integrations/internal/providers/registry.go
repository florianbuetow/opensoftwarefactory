// Package providers registers and resolves all supported integration connector implementations.
package providers

import (
	"sort"
	"sync"
)

import "opensoftwarefactory/integrations/internal/domain"

// Registry maps connector kind names to Provider implementations.
type Registry struct {
	providers map[string]domain.Provider
	mu        sync.RWMutex
}

// NewRegistry builds an empty provider registry.
func NewRegistry() *Registry {
	return &Registry{providers: map[string]domain.Provider{}}
}

// Register registers one provider by its Kind().
func (r *Registry) Register(p domain.Provider) {
	if p == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.providers[p.Kind()] = p
}

// Get returns the provider for a connector kind.
func (r *Registry) Get(kind string) (domain.Provider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[kind]
	return p, ok
}

// Metadata returns sorted provider descriptors for the Connectors UI and validation.
func (r *Registry) Metadata() []domain.ProviderMetadata {
	r.mu.RLock()
	defer r.mu.RUnlock()
	kinds := make([]string, 0, len(r.providers))
	for k := range r.providers {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	out := make([]domain.ProviderMetadata, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, r.providers[k].Metadata())
	}
	return out
}
