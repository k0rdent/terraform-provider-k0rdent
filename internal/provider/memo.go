package provider

import "sync"

// memo is what this provider process read, by key, so a plan with many
// resources reads each once. A failed read isn't kept, so the next caller asks
// again.
type memo[K comparable, V any] struct {
	mu   sync.Mutex
	seen map[K]V
}

// get is key's value, from fetch the first time it succeeds.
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
