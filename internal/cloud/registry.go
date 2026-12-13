package cloud

import (
	"context"
	"sort"
	"sync"
)

// Registry holds all registered cloud device providers and coordinates their
// lifecycle hooks (Watch, StopAll, Decorations, NeedsReverseRelay).
type Registry struct {
	mu        sync.RWMutex
	providers map[string]Provider
}

// NewRegistry returns an empty provider registry.
func NewRegistry() *Registry {
	return &Registry{providers: map[string]Provider{}}
}

// Register adds or replaces a provider under its Meta().ID.
func (r *Registry) Register(p Provider) {
	if r == nil || p == nil {
		return
	}
	id := p.Meta().ID
	if id == "" {
		return
	}
	r.mu.Lock()
	r.providers[id] = p
	r.mu.Unlock()
}

// Get returns the provider with id, if registered.
func (r *Registry) Get(id string) (Provider, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	p, ok := r.providers[id]
	r.mu.RUnlock()
	return p, ok
}

// List returns every registered provider's metadata, sorted by ID.
func (r *Registry) List() []ProviderMeta {
	all := r.All()
	out := make([]ProviderMeta, 0, len(all))
	for _, p := range all {
		out = append(out, p.Meta())
	}
	return out
}

// All returns every registered provider, sorted by ID.
func (r *Registry) All() []Provider {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	ids := make([]string, 0, len(r.providers))
	for id := range r.providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]Provider, 0, len(ids))
	for _, id := range ids {
		out = append(out, r.providers[id])
	}
	r.mu.RUnlock()
	return out
}

// WatchAll launches each registered provider's Watch loop in its own goroutine.
func (r *Registry) WatchAll(ctx context.Context) {
	for _, p := range r.All() {
		go p.Watch(ctx)
	}
}

// StopAll ends billed sessions across every registered provider concurrently,
// returning once all finish or ctx expires.
func (r *Registry) StopAll(ctx context.Context) {
	all := r.All()
	if len(all) == 0 {
		return
	}
	var wg sync.WaitGroup
	for _, p := range all {
		wg.Add(1)
		go func(p Provider) {
			defer wg.Done()
			p.StopAll(ctx)
		}(p)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// NeedsReverseRelay reports whether any provider holding targetID requires
// loupe-relay in place of `adb reverse`.
func (r *Registry) NeedsReverseRelay(targetID string) bool {
	for _, p := range r.All() {
		if rc, ok := p.(ReverseRelayChecker); ok && rc.NeedsReverseRelay(targetID) {
			return true
		}
	}
	return false
}
