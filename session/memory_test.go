package session

import (
	"bytes"
	"context"
	"runtime/pprof"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gomodule/redigo/redis"
)

// goroutinesIn counts the goroutines running function. By name, and not by
// runtime.NumGoroutine, because other tests leave goroutines of their own.
//
// It waits first. A goroutine that has been created and not yet scheduled is
// in the profile without the frame this looks for.
func goroutinesIn(t *testing.T, function string) int {
	t.Helper()
	time.Sleep(50 * time.Millisecond)
	var buf bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&buf, 2); err != nil {
		t.Fatal(err)
	}
	return strings.Count(buf.String(), function+"(")
}

const scsSweep = "memstore.(*MemStore).startCleanup"

// TestInitSessionStartsNoGoroutineItCannotStop covers the sixth goroutine each
// tjotest application left behind (issue #96).
//
// scs.New() builds an in-memory store whose sweep runs in a goroutine, for
// every session type: the Redis and SQL branches then replace the store and
// orphan it. scs has a StopCleanup for it, and it cannot be used. The
// goroutine assigns the stop channel itself, after it has started, and
// StopCleanup reads that field from the caller's goroutine, so the race
// detector reports every call and an early one does nothing at all.
func TestInitSessionStartsNoGoroutineItCannotStop(t *testing.T) {
	kinds := map[string]Session{
		"cookie": {SessionType: "cookie"},
		"redis":  {SessionType: "redis", RedisPool: &redis.Pool{}},
	}

	for name, kind := range kinds {
		// The first manager in a process may start what every later one
		// shares.
		if _, err := kind.InitSession(); err != nil {
			t.Fatal(err)
		}
		before := goroutinesIn(t, scsSweep)

		for i := 0; i < 5; i++ {
			if _, err := kind.InitSession(); err != nil {
				t.Fatal(err)
			}
		}
		if got := goroutinesIn(t, scsSweep); got != before {
			t.Errorf("%s: five session managers started %d sweeps nothing can stop", name, got-before)
		}
	}
}

// TestStopEndsTheMemoryStoreSweep: the store InitSession now builds for
// SESSION_TYPE=cookie sweeps from a goroutine too, and that one stops.
func TestStopEndsTheMemoryStoreSweep(t *testing.T) {
	const sweep = "session.(*memoryStore).sweep"
	before := goroutinesIn(t, sweep)

	cookie := Session{SessionType: "cookie"}
	for i := 0; i < 5; i++ {
		manager, err := cookie.InitSession()
		if err != nil {
			t.Fatal(err)
		}
		if got := goroutinesIn(t, sweep); got != before+1 {
			t.Fatalf("%d sweeps running, want %d: this test no longer measures the store InitSession builds", got, before+1)
		}

		Stop(manager)
		Stop(manager) // Shutdown may run twice; the second must not block or panic.

		if got := goroutinesIn(t, sweep); got != before {
			t.Fatalf("%d sweeps still running after Stop, want %d", got, before)
		}
	}

	// A store this package cannot stop safely is left alone, not asserted on.
	redisBacked, err := (&Session{SessionType: "redis", RedisPool: &redis.Pool{}}).InitSession()
	if err != nil {
		t.Fatal(err)
	}
	Stop(redisBacked)
	Stop(nil)
}

// TestMemoryStore is the contract scs holds a store to, plus the sweep.
func TestMemoryStore(t *testing.T) {
	store := newMemoryStore(5 * time.Millisecond)
	defer store.StopCleanup()

	if _, found, err := store.Find("missing"); found || err != nil {
		t.Errorf("Find of an unknown token: found=%v err=%v", found, err)
	}

	if err := store.Commit("live", []byte("a"), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit("live", []byte("b"), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if data, found, _ := store.Find("live"); !found || string(data) != "b" {
		t.Errorf("Find after two commits: %q, found=%v, want the second", data, found)
	}

	// Expired is gone to a reader at once, whether or not the sweep has run.
	if err := store.Commit("expired", []byte("x"), time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := store.Find("expired"); found {
		t.Error("Find returned a session past its expiry")
	}

	// And the sweep removes it, or a server's memory grows with every visitor
	// who never comes back.
	deadline := time.Now().Add(2 * time.Second)
	for store.len() != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("%d sessions held, want only the live one", store.len())
		}
		time.Sleep(5 * time.Millisecond)
	}

	if err := store.Delete("live"); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := store.Find("live"); found {
		t.Error("Find returned a deleted session")
	}
	if err := store.Delete("live"); err != nil {
		t.Errorf("Delete of a token that is not there: %v", err)
	}
}

// TestSessionManagersDoNotShareAStore: every manager is a copy of one
// prototype, and must not inherit its store.
func TestSessionManagersDoNotShareAStore(t *testing.T) {
	cookie := Session{SessionType: "cookie"}
	first, err := cookie.InitSession()
	if err != nil {
		t.Fatal(err)
	}
	second, err := cookie.InitSession()
	if err != nil {
		t.Fatal(err)
	}
	defer Stop(first)
	defer Stop(second)

	if err := first.Store.Commit("token", []byte("a"), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := second.Store.Find("token"); found {
		t.Error("a session committed to one application's store was found in another's")
	}
	if first.Cookie.Path != "/" || first.Codec == nil || first.ErrorFunc == nil {
		t.Errorf("the copy lost scs's defaults: %+v", first)
	}
}

func (m *memoryStore) len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.items)
}

// TestIterateWorksOnTheMemoryStore: scs's own in-memory store can list its
// sessions, and SessionManager.Iterate panics on a store that cannot ("type
// ... does not support iteration"). An application on SESSION_TYPE=cookie
// that walks its sessions, to sign a user out everywhere, must still be able
// to after the store was replaced.
func TestIterateWorksOnTheMemoryStore(t *testing.T) {
	manager, err := (&Session{SessionType: "cookie"}).InitSession()
	if err != nil {
		t.Fatal(err)
	}
	defer Stop(manager)

	// Two live sessions, written the way a request writes them.
	for _, user := range []string{"ada", "grace"} {
		ctx, err := manager.Load(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		manager.Put(ctx, "user", user)
		if _, _, err := manager.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// And one that has expired and not been swept yet.
	if err := manager.Store.Commit("stale", []byte("x"), time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	var users []string
	err = manager.Iterate(context.Background(), func(ctx context.Context) error {
		users = append(users, manager.GetString(ctx, "user"))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	sort.Strings(users)
	if strings.Join(users, ",") != "ada,grace" {
		t.Errorf("Iterate visited %q, want the two live sessions", users)
	}
}
