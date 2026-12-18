package session

import (
	"sync"
	"time"

	"github.com/alexedwards/scs/v2"
)

// The in-memory store behind SESSION_TYPE=cookie, and the one session manager
// every other is copied from. Both exist because of a goroutine scs starts and
// gives no safe way to stop.
//
// scs.New() builds a memstore, whose sweep of expired sessions runs in a
// goroutine, for every manager, including the ones whose store is replaced by
// Redis or SQL a few lines later. memstore has a StopCleanup, and it cannot be
// called: the goroutine assigns the stop channel itself once it is running,
// and StopCleanup reads that field from the caller's goroutine. The race
// detector reports every call, and a call that wins the race finds nil and
// does nothing. The MySQL and PostgreSQL stores are built the same way.
//
// One goroutine per application is nothing in a server. A test binary that
// builds an application per test collects them by the hundred (issue #96).

// prototype is the one scs.New() of the process. Its store, and that store's
// goroutine, are never used: newManager replaces the store in every copy.
var prototype = sync.OnceValue(scs.New)

// newManager returns a session manager with scs's defaults and no store.
//
// The copies share the prototype's context key, which scs uses to find a
// request's session data. That is only a problem for a request that passes
// through two of these managers, and an application has one.
func newManager() *scs.SessionManager {
	manager := *prototype()
	manager.Store = nil
	return &manager
}

type stoppableStore interface {
	StopCleanup()
}

// Stop ends the background work of a manager InitSession built. It is safe to
// call more than once, and is a no-op for stores without a cleanup goroutine
// (such as Redis).
func Stop(manager *scs.SessionManager) {
	if manager == nil {
		return
	}
	if store, ok := manager.Store.(stoppableStore); ok {
		store.StopCleanup()
	}
}

// memoryStore keeps sessions in the process. Session data does not survive a
// restart and is not shared between replicas.
type memoryStore struct {
	mu    sync.RWMutex
	items map[string]memoryItem

	// stop is made by the constructor, before the sweep starts, which is the
	// whole difference from scs's memstore.
	stop     chan struct{}
	stopOnce sync.Once
}

type memoryItem struct {
	data   []byte
	expiry time.Time
}

// newMemoryStore returns a store that removes expired sessions every interval.
func newMemoryStore(interval time.Duration) *memoryStore {
	m := &memoryStore{
		items: make(map[string]memoryItem),
		stop:  make(chan struct{}),
	}
	go m.sweep(interval)
	return m
}

// Find returns the data for token. An expired session is not found, whether
// or not the sweep has reached it.
func (m *memoryStore) Find(token string) ([]byte, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	item, found := m.items[token]
	if !found || time.Now().After(item.expiry) {
		return nil, false, nil
	}
	return item.data, true, nil
}

// Commit stores data for token until expiry, replacing what was there.
func (m *memoryStore) Commit(token string, data []byte, expiry time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.items[token] = memoryItem{data: data, expiry: expiry}
	return nil
}

// Delete removes token. A token that is not there is not an error.
func (m *memoryStore) Delete(token string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.items, token)
	return nil
}

// All returns every session that has not expired. SessionManager.Iterate
// needs it, and panics on a store without one; scs's own in-memory store has
// it, so an application that iterated its sessions has to still be able to.
func (m *memoryStore) All() (map[string][]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	now := time.Now()
	all := make(map[string][]byte, len(m.items))
	for token, item := range m.items {
		if !now.After(item.expiry) {
			all[token] = item.data
		}
	}
	return all, nil
}

// StopCleanup ends the sweep. The store keeps working without it.
func (m *memoryStore) StopCleanup() {
	m.stopOnce.Do(func() { close(m.stop) })
}

func (m *memoryStore) sweep(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			now := time.Now()
			m.mu.Lock()
			for token, item := range m.items {
				if now.After(item.expiry) {
					delete(m.items, token)
				}
			}
			m.mu.Unlock()
		case <-m.stop:
			return
		}
	}
}
