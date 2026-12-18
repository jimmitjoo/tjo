package cache

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestSQLCacheCRUDAndExpiry(t *testing.T) {
	eachSQLCache(t, func(t *testing.T, c *SQLCache) {
		ctx := context.Background()

		has, err := c.Has(ctx, "missing")
		if err != nil || has {
			t.Fatalf("Has(missing) = (%v, %v), want (false, nil)", has, err)
		}
		if _, err := c.Get(ctx, "missing"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get(missing) err = %v, want ErrNotFound", err)
		}

		if err := c.Set(ctx, "k1", "v1"); err != nil {
			t.Fatalf("Set: %v", err)
		}
		has, err = c.Has(ctx, "k1")
		if err != nil || !has {
			t.Fatalf("Has(k1) = (%v, %v), want (true, nil)", has, err)
		}
		got, err := GetTyped[string](ctx, c, "k1")
		if err != nil || got != "v1" {
			t.Fatalf("GetTyped(k1) = (%q, %v), want (v1, nil)", got, err)
		}

		// Overwrite existing key.
		if err := c.Set(ctx, "k1", "v2"); err != nil {
			t.Fatalf("Set overwrite: %v", err)
		}
		got, err = GetTyped[string](ctx, c, "k1")
		if err != nil || got != "v2" {
			t.Fatalf("GetTyped(k1) after overwrite = (%q, %v), want (v2, nil)", got, err)
		}

		// Expiry hides key immediately on read even before sweep, and Sweep removes it.
		base := time.Now().UTC()
		c.now = func() time.Time { return base }
		if err := c.Set(ctx, "short", "soon-gone", 1); err != nil {
			t.Fatalf("Set TTL: %v", err)
		}
		c.now = func() time.Time { return base.Add(2 * time.Second) }
		if _, err := c.Get(ctx, "short"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expired Get err = %v, want ErrNotFound", err)
		}
		if has, err := c.Has(ctx, "short"); err != nil || has {
			t.Fatalf("expired Has = (%v, %v), want (false, nil)", has, err)
		}
		// Sweep is not scoped to a prefix: with the clock two seconds ahead it
		// deletes every lock in tjo_cache_locks that expires within two
		// seconds. On a shared PostgreSQL or MySQL database that includes the
		// live locks of other packages' tests running at the same time (the
		// api idempotency tests lost theirs in CI, #232), so sweep only the
		// test's own SQLite file.
		if c.dialect == DialectSQLite {
			if err := c.Sweep(ctx); err != nil {
				t.Fatalf("Sweep: %v", err)
			}
		}
		c.now = nil

		// EmptyByMatch & Forget & Flush.
		if err := c.Set(ctx, "foo:1", "a"); err != nil {
			t.Fatal(err)
		}
		if err := c.Set(ctx, "foo:2", "b"); err != nil {
			t.Fatal(err)
		}
		if err := c.Set(ctx, "bar:1", "c"); err != nil {
			t.Fatal(err)
		}
		if err := c.EmptyByMatch(ctx, "foo:*"); err != nil {
			t.Fatalf("EmptyByMatch: %v", err)
		}
		if has, _ := c.Has(ctx, "foo:1"); has {
			t.Error("foo:1 survived EmptyByMatch")
		}
		if has, _ := c.Has(ctx, "bar:1"); !has {
			t.Error("bar:1 was deleted by EmptyByMatch(foo:*)")
		}
		if err := c.Forget(ctx, "bar:1"); err != nil {
			t.Fatal(err)
		}
		if has, _ := c.Has(ctx, "bar:1"); has {
			t.Error("bar:1 survived Forget")
		}
		if err := c.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if has, _ := c.Has(ctx, "k1"); has {
			t.Error("k1 survived Flush")
		}
	})
}

func TestSQLCacheStartAndStopCleanup(t *testing.T) {
	c := sqliteCache(t)
	c.StartCleanup(10 * time.Millisecond)
	time.Sleep(35 * time.Millisecond)
	c.StopCleanup()
	// Calling StopCleanup twice is safe.
	c.StopCleanup()
}

func TestSQLCacheConcurrentMigrate(t *testing.T) {
	eachSQLCache(t, func(t *testing.T, c *SQLCache) {
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- c.Migrate(context.Background())
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent Migrate failed: %v", err)
			}
		}
	})
}
