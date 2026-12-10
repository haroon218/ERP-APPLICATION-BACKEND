// Package cache is a small TTL cache behind an interface (ADR-0004).
// The in-memory implementation serves a single API instance; a Redis implementation can replace it.
package cache

import (
	"strings"
	"sync"
	"time"
)

// Cache stores values for a limited time.
type Cache interface {
	Get(key string) (any, bool)
	Set(key string, value any, ttl time.Duration)
	Delete(key string)
	// DeletePrefix removes every key that starts with prefix (event-based invalidation).
	DeletePrefix(prefix string)
}

type entry struct {
	value   any
	expires time.Time
}

// Memory is an in-process Cache safe for concurrent use.
type Memory struct {
	mu    sync.RWMutex
	items map[string]entry
	max   int
	now   func() time.Time
}

// NewMemory returns a cache holding at most max entries (0 = 10,000).
func NewMemory(max int) *Memory {
	if max <= 0 {
		max = 10000
	}
	return &Memory{items: make(map[string]entry), max: max, now: time.Now}
}

// Get returns the value when present and not expired.
func (m *Memory) Get(key string) (any, bool) {
	m.mu.RLock()
	e, ok := m.items[key]
	m.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if m.now().After(e.expires) {
		m.Delete(key)
		return nil, false
	}
	return e.value, true
}

// Set stores value for ttl.
func (m *Memory) Set(key string, value any, ttl time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.items) >= m.max {
		m.evictLocked()
	}
	m.items[key] = entry{value: value, expires: m.now().Add(ttl)}
}

// evictLocked drops expired entries, then arbitrary ones until a tenth of the space is free.
func (m *Memory) evictLocked() {
	now := m.now()
	for k, e := range m.items {
		if now.After(e.expires) {
			delete(m.items, k)
		}
	}
	target := m.max - m.max/10
	for k := range m.items {
		if len(m.items) <= target {
			break
		}
		delete(m.items, k)
	}
}

// Delete removes one key.
func (m *Memory) Delete(key string) {
	m.mu.Lock()
	delete(m.items, key)
	m.mu.Unlock()
}

// DeletePrefix removes every key with the prefix.
func (m *Memory) DeletePrefix(prefix string) {
	m.mu.Lock()
	for k := range m.items {
		if strings.HasPrefix(k, prefix) {
			delete(m.items, k)
		}
	}
	m.mu.Unlock()
}
