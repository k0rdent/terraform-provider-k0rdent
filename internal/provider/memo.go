package provider

import "sync"

// See ADR 0013.
type memo[K comparable, V any] struct {
	mu   sync.Mutex
	seen map[K]V
}

func (m *memo[K, V]) get(key K, fetch func() (V, bool)) (V, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.seen[key]; ok {
		return v, true
	}
	v, ok := fetch()
	if !ok {
		return v, false
	}
	if m.seen == nil {
		m.seen = map[K]V{}
	}
	m.seen[key] = v
	return v, true
}
