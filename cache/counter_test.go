package cache

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/internal/testdb"
)

var (
	_ Counter = (*SQLCache)(nil)
	_ Counter = (*RedisCache)(nil)
)

func sqlDialectOf(kind testdb.Kind) Dialect {
	switch kind {
	case testdb.KindPostgres:
		return DialectPostgres
	case testdb.KindMySQL:
		return DialectMySQL
	}
	return DialectSQLite
}

type frozenClock struct{ at atomic.Pointer[time.Time] }

func newFrozenClock(t time.Time) *frozenClock {
	c := &frozenClock{}
	c.set(t)
	return c
}
func (c *frozenClock) set(t time.Time)     { c.at.Store(&t) }
func (c *frozenClock) now() time.Time      { return *c.at.Load() }
func (c *frozenClock) add(d time.Duration) { c.set(c.now().Add(d)) }

// counterCaches is two SQLCache instances, each with its own pool, on one
// new database of e: two application instances sharing one backend.
func counterCaches(t *testing.T, e testdb.Engine, clock *frozenClock) (*SQLCache, *SQLCache, *sql.DB) {
	t.Helper()
	dsn := e.DSN(t)
	var caches [2]*SQLCache
	var first *sql.DB
	for i := range caches {
		db, err := sql.Open(e.Driver, dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		if i == 0 {
			first = db
		}
		c := NewSQLCache(db, sqlDialectOf(e.Kind), "ctr:")
		c.SetClock(clock.now)
		if err := c.Migrate(context.Background()); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		caches[i] = c
	}
	return caches[0], caches[1], first
}

// Concurrent increments of one new key from two instances are each counted
// once: the counts are 1 to n with no gap and no repeat (#400).
func TestSQLCounterIncrIsAtomicAcrossInstances(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		a, b, _ := counterCaches(t, e, newFrozenClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)))
		const n = 50
		got := make([]int64, n)
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			c := a
			if i%2 == 1 {
				c = b
			}
			wg.Go(func() { got[i], errs[i] = c.Incr(context.Background(), "hits", time.Minute) })
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("Incr %d: %v", i, err)
			}
		}
		slices.Sort(got)
		for i, v := range got {
			if v != int64(i+1) {
				t.Fatalf("counts %v, want 1..%d each once", got, n)
			}
		}
	})
}

// A count lasts ttl from its first increment: later increments do not move
// the expiry, and once it has passed the count starts again at 1 (#400).
func TestSQLCounterExpiryAndReset(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		clock := newFrozenClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
		c, other, db := counterCaches(t, e, clock)
		ctx := context.Background()
		incr := func(cc *SQLCache, key string, want int64) {
			t.Helper()
			n, err := cc.Incr(ctx, key, 10*time.Second)
			if err != nil || n != want {
				t.Fatalf("Incr(%q) = %d, %v; want %d", key, n, err, want)
			}
		}
		incr(c, "k", 1)
		clock.add(5 * time.Second)
		incr(other, "k", 2)
		clock.add(4*time.Second + 999*time.Millisecond)
		incr(c, "k", 3) // 9.999 s after the first: still the same count
		clock.add(time.Millisecond)
		incr(c, "k", 1) // 10 s after the first, not 10 s after the last: a new count

		incr(c, "other", 1)
		if err := other.ResetCounter(ctx, "other"); err != nil {
			t.Fatal(err)
		}
		incr(c, "other", 1)
		if err := c.ResetCounter(ctx, "never-counted"); err != nil {
			t.Errorf("ResetCounter of a missing key: %v", err)
		}

		// A key longer than MySQL's key column is still one counter.
		long := strings.Repeat("ip-", 100)
		incr(c, long, 1)
		incr(other, long, 2)
		// Another prefix is another counter.
		elsewhere := NewSQLCache(db, sqlDialectOf(e.Kind), "elsewhere:")
		elsewhere.SetClock(clock.now)
		incr(elsewhere, "k", 1)

		if _, err := c.Incr(ctx, "k", 0); err == nil {
			t.Error("Incr with a ttl of 0 counted")
		}

		// Sweep removes the counters that have expired, and only those.
		clock.add(11 * time.Second)
		incr(c, "fresh", 1)
		if err := c.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		var rows int
		if err := db.QueryRow(`SELECT COUNT(*) FROM tjo_cache_counters`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 1 {
			t.Errorf("after Sweep %d counter rows, want only the fresh one", rows)
		}
	})
}

func TestRedisCounter(t *testing.T) {
	ctx := context.Background()
	c := &testRedisCache
	key := "ctr-" + time.Now().Format("150405.000000000")
	for want := int64(1); want <= 3; want++ {
		if n, err := c.Incr(ctx, key, 10*time.Second); err != nil || n != want {
			t.Fatalf("Incr = %d, %v; want %d", n, err, want)
		}
	}
	// The expiry is set by the first increment only.
	testMiniRedis.FastForward(6 * time.Second)
	if n, _ := c.Incr(ctx, key, 10*time.Second); n != 4 {
		t.Fatalf("Incr after 6 s = %d, want 4", n)
	}
	testMiniRedis.FastForward(4 * time.Second)
	if n, _ := c.Incr(ctx, key, 10*time.Second); n != 1 {
		t.Fatalf("Incr 10 s after the first = %d, want a new count", n)
	}

	// A sub-millisecond ttl is a millisecond, not no expiry.
	sub := key + "-sub"
	if _, err := c.Incr(ctx, sub, time.Microsecond); err != nil {
		t.Fatal(err)
	}
	if ttl := testMiniRedis.TTL(c.Prefix + sub); ttl <= 0 {
		t.Errorf("a sub-millisecond ttl left the key with ttl %v", ttl)
	}

	// A counter that lost its expiry (written by something else) gets one.
	healed := key + "-healed"
	if err := testMiniRedis.Set(c.Prefix+healed, "7"); err != nil {
		t.Fatal(err)
	}
	if n, err := c.Incr(ctx, healed, 10*time.Second); err != nil || n != 8 {
		t.Fatalf("Incr of a key without expiry = %d, %v", n, err)
	}
	if ttl := testMiniRedis.TTL(c.Prefix + healed); ttl <= 0 {
		t.Errorf("a counter without expiry kept none: ttl %v", ttl)
	}

	if err := c.ResetCounter(ctx, key); err != nil {
		t.Fatal(err)
	}
	if n, _ := c.Incr(ctx, key, 10*time.Second); n != 1 {
		t.Errorf("Incr after ResetCounter = %d, want 1", n)
	}
	if _, err := c.Incr(ctx, key, -time.Second); err == nil {
		t.Error("Incr with a negative ttl counted")
	}

	// Concurrent increments are each counted once.
	conc := key + "-conc"
	var wg sync.WaitGroup
	got := make([]int64, 50)
	for i := range got {
		wg.Go(func() { got[i], _ = c.Incr(ctx, conc, time.Minute) })
	}
	wg.Wait()
	slices.Sort(got)
	for i, v := range got {
		if v != int64(i+1) {
			t.Fatalf("concurrent counts %v", got)
		}
	}
}

// Sweep still sweeps on a schema without tjo_cache_counters, which Migrate
// leaves out for a role that may not create tables.
func TestSQLSweepWithoutTheCounterTable(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		clock := newFrozenClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
		c, _, db := counterCaches(t, e, clock)
		ctx := context.Background()
		if err := c.Set(ctx, "old", "v", 1); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`DROP TABLE tjo_cache_counters`); err != nil {
			t.Fatal(err)
		}
		clock.add(time.Hour)
		if err := c.Sweep(ctx); err != nil {
			t.Fatalf("Sweep without the counter table: %v", err)
		}
		if ok, _ := c.Has(ctx, "old"); ok {
			t.Error("Sweep stopped before tjo_cache")
		}
		if _, err := c.Incr(ctx, "k", time.Minute); err == nil {
			t.Error("Incr without its table succeeded")
		}
	})
}
