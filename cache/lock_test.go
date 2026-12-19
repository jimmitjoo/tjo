package cache

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jimmitjoo/tjo/internal/testdb"
	_ "modernc.org/sqlite"
)

func sqliteCache(t *testing.T) *SQLCache {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "cache.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	c := NewSQLCache(db, DialectSQLite, "test_sql:")
	if err := c.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c
}

func eachSQLCache(t *testing.T, fn func(t *testing.T, c *SQLCache)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		fn(t, sqliteCache(t))
	})

	if dsn := os.Getenv("TJO_TEST_POSTGRES_DSN"); dsn != "" {
		t.Run("postgres", func(t *testing.T) {
			db := testdb.Open(t, "pgx", dsn)

			prefix := fmt.Sprintf("pg_%d:", time.Now().UnixNano())
			c := NewSQLCache(db, DialectPostgres, prefix)
			if err := c.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			fn(t, c)
		})
	}

	if dsn := os.Getenv("TJO_TEST_MYSQL_DSN"); dsn != "" {
		// clientFoundRows=true makes MySQL count matched rows instead of
		// changed ones (AGENTS.md item 2); the lock must not depend on which.
		for _, v := range []struct{ name, dsn string }{
			{"mysql", dsn},
			{"mysql-foundrows", withFoundRows(t, dsn)},
		} {
			t.Run(v.name, func(t *testing.T) {
				db := testdb.Open(t, "mysql", v.dsn)

				prefix := fmt.Sprintf("my_%d:", time.Now().UnixNano())
				c := NewSQLCache(db, DialectMySQL, prefix)
				if err := c.Migrate(context.Background()); err != nil {
					t.Fatal(err)
				}
				fn(t, c)
			})
		}
	}

	if dsn := os.Getenv("TJO_TEST_MARIADB_DSN"); dsn != "" {
		t.Run("mariadb", func(t *testing.T) {
			db := testdb.Open(t, "mysql", dsn)

			prefix := fmt.Sprintf("maria_%d:", time.Now().UnixNano())
			c := NewSQLCache(db, DialectMySQL, prefix)
			if err := c.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			fn(t, c)
		})
	}
}

func withFoundRows(t *testing.T, dsn string) string {
	t.Helper()
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("parse mysql DSN: %v", err)
	}
	cfg.ClientFoundRows = true
	return cfg.FormatDSN()
}

func eachLocker(t *testing.T, fn func(t *testing.T, l Locker)) {
	t.Helper()

	t.Run("redis", func(t *testing.T) {
		fn(t, &testRedisCache)
	})

	eachSQLCache(t, func(t *testing.T, c *SQLCache) {
		fn(t, c)
	})
}

func TestLockExclusiveUnderContention(t *testing.T) {
	eachLocker(t, func(t *testing.T, l Locker) {
		ctx := context.Background()
		const workers = 16
		const rounds = 10

		for round := 0; round < rounds; round++ {
			key := fmt.Sprintf("contend-%d-%d", time.Now().UnixNano(), round)
			var (
				wg      sync.WaitGroup
				winners atomic.Int32
				mu      sync.Mutex
				held    *Lock
			)
			start := make(chan struct{})
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					lk, err := l.Lock(ctx, key, 5*time.Second)
					if err == nil {
						winners.Add(1)
						mu.Lock()
						held = lk
						mu.Unlock()
						return
					}
					if !errors.Is(err, ErrLockNotAcquired) {
						t.Errorf("unexpected Lock error: %v", err)
					}
				}()
			}
			close(start)
			wg.Wait()

			if got := winners.Load(); got != 1 {
				t.Fatalf("round %d: %d workers acquired the same lock, want exactly 1", round, got)
			}
			if err := held.Release(ctx); err != nil {
				t.Fatalf("round %d: Release: %v", round, err)
			}
		}
	})
}

func TestLockFencingPreventsStaleReleaseOrExtend(t *testing.T) {
	eachLocker(t, func(t *testing.T, l Locker) {
		ctx := context.Background()
		key := fmt.Sprintf("fence-%d", time.Now().UnixNano())

		stale, err := l.Lock(ctx, key, 80*time.Millisecond)
		if err != nil {
			t.Fatalf("initial Lock: %v", err)
		}
		if stale.Token() == "" {
			t.Fatal("Lock returned empty owner token")
		}

		// Wait for TTL expiry.
		if testMiniRedis != nil && l == &testRedisCache {
			testMiniRedis.FastForward(200 * time.Millisecond)
		} else {
			time.Sleep(150 * time.Millisecond)
		}

		fresh, err := l.Lock(ctx, key, 5*time.Second)
		if err != nil {
			t.Fatalf("re-acquire after expiry: %v", err)
		}
		defer func() { _ = fresh.Release(ctx) }()

		// Stale holder must not be able to release or extend the new holder's lock.
		if err := stale.Release(ctx); !errors.Is(err, ErrLockNotHeld) {
			t.Errorf("stale Release = %v, want ErrLockNotHeld", err)
		}
		if err := stale.Extend(ctx, 5*time.Second); !errors.Is(err, ErrLockNotHeld) {
			t.Errorf("stale Extend = %v, want ErrLockNotHeld", err)
		}

		// Third caller must still see the lock held by fresh.
		if _, err := l.Lock(ctx, key, 5*time.Second); !errors.Is(err, ErrLockNotAcquired) {
			t.Errorf("third Lock after stale Release = %v, want ErrLockNotAcquired", err)
		}

		// Fresh holder can still extend and release.
		if err := fresh.Extend(ctx, 10*time.Second); err != nil {
			t.Errorf("fresh Extend = %v, want nil", err)
		}
	})
}

func TestLockExpiredTakeoverUnderContention(t *testing.T) {
	eachLocker(t, func(t *testing.T, l Locker) {
		ctx := context.Background()
		const workers = 16
		const rounds = 5

		for round := 0; round < rounds; round++ {
			key := fmt.Sprintf("takeover-%d-%d", time.Now().UnixNano(), round)
			stale, err := l.Lock(ctx, key, 60*time.Millisecond)
			if err != nil {
				t.Fatalf("round %d: initial Lock: %v", round, err)
			}

			if testMiniRedis != nil && l == &testRedisCache {
				testMiniRedis.FastForward(150 * time.Millisecond)
			} else {
				time.Sleep(100 * time.Millisecond)
			}

			var (
				wg      sync.WaitGroup
				winners atomic.Int32
				mu      sync.Mutex
				held    *Lock
			)
			start := make(chan struct{})
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					lk, err := l.Lock(ctx, key, 5*time.Second)
					if err == nil {
						winners.Add(1)
						mu.Lock()
						held = lk
						mu.Unlock()
						return
					}
					if !errors.Is(err, ErrLockNotAcquired) {
						t.Errorf("unexpected Lock error: %v", err)
					}
				}()
			}
			close(start)
			wg.Wait()

			if got := winners.Load(); got != 1 {
				t.Fatalf("round %d: %d workers took over expired lock, want exactly 1", round, got)
			}
			if err := stale.Release(ctx); !errors.Is(err, ErrLockNotHeld) {
				t.Fatalf("round %d: stale Release = %v, want ErrLockNotHeld", round, err)
			}
			if err := held.Release(ctx); err != nil {
				t.Fatalf("round %d: Release: %v", round, err)
			}
		}
	})
}

func TestLockRejectsNonPositiveTTL(t *testing.T) {
	eachLocker(t, func(t *testing.T, l Locker) {
		if _, err := l.Lock(context.Background(), "bad-ttl", 0); err == nil {
			t.Error("Lock with 0 TTL succeeded, want error")
		}
		if _, err := l.Lock(context.Background(), "bad-ttl", -time.Second); err == nil {
			t.Error("Lock with negative TTL succeeded, want error")
		}
	})
}

// Callers locking and releasing one key at the same time. A holder's DELETE
// racing other callers' INSERT is what deadlocks InnoDB (#417): every caller
// must still get the lock or ErrLockNotAcquired, never another error, and
// never two at once.
func TestLockChurnOnlyEverNotAcquired(t *testing.T) {
	eachLocker(t, func(t *testing.T, l Locker) {
		ctx := context.Background()
		const workers = 16
		const tries = 30
		key := fmt.Sprintf("churn-%d", time.Now().UnixNano())

		var (
			wg       sync.WaitGroup
			holding  atomic.Int32
			acquired atomic.Int32
		)
		start := make(chan struct{})
		for w := 0; w < workers; w++ {
			wg.Go(func() {
				<-start
				for i := 0; i < tries; i++ {
					lk, err := l.Lock(ctx, key, 5*time.Second)
					if errors.Is(err, ErrLockNotAcquired) {
						continue
					}
					if err != nil {
						t.Errorf("Lock: %v", err)
						return
					}
					if n := holding.Add(1); n != 1 {
						t.Errorf("%d callers hold the lock at once", n)
					}
					acquired.Add(1)
					holding.Add(-1)
					if err := lk.Release(ctx); err != nil {
						t.Errorf("Release: %v", err)
						return
					}
				}
			})
		}
		close(start)
		wg.Wait()

		if acquired.Load() == 0 {
			t.Fatal("no caller ever acquired the lock")
		}
	})
}

// A Lock whose answer comes back after its TTL has run out still wrote its own
// row: the row holds its token, and no one has taken it over. Lock used to read
// that row back against a fresh clock, found it expired, and reported the key
// held by someone else, with its own row left behind (#448). On a loaded CI
// runner a 60 ms TTL was enough.
func TestSQLLockSlowerThanItsTTLIsStillOurs(t *testing.T) {
	eachSQLCache(t, func(t *testing.T, c *SQLCache) {
		ctx := context.Background()
		var calls atomic.Int64
		start := time.Now().UTC().Truncate(time.Millisecond)
		// Every reading of the clock is 100 ms after the last one: the
		// write and the read-back of one Lock are a TTL apart.
		c.SetClock(func() time.Time {
			return start.Add(time.Duration(calls.Add(1)) * 100 * time.Millisecond)
		})
		key := fmt.Sprintf("slow-%d", time.Now().UnixNano())

		lk, err := c.Lock(ctx, key, 60*time.Millisecond)
		if err != nil {
			t.Fatalf("Lock = %v, want the lock its own row says it has", err)
		}
		if err := lk.Release(ctx); err != nil {
			t.Fatalf("Release = %v", err)
		}
	})
}

// On the application clock, which SetClock moves without sleeping: a live
// row stays its holder's, and a row at its expiry goes to the next caller.
func TestSQLLockTakesOverOnlyAnExpiredRow(t *testing.T) {
	eachSQLCache(t, func(t *testing.T, c *SQLCache) {
		ctx := context.Background()
		var now atomic.Pointer[time.Time]
		set := func(t time.Time) { now.Store(&t) }
		set(time.Now().UTC().Truncate(time.Millisecond))
		c.SetClock(func() time.Time { return *now.Load() })
		key := fmt.Sprintf("takeover-clock-%d", time.Now().UnixNano())

		first, err := c.Lock(ctx, key, time.Minute)
		if err != nil {
			t.Fatalf("first Lock: %v", err)
		}

		set(now.Load().Add(time.Minute - time.Millisecond))
		if _, err := c.Lock(ctx, key, time.Minute); !errors.Is(err, ErrLockNotAcquired) {
			t.Fatalf("Lock on a live row = %v, want ErrLockNotAcquired", err)
		}

		set(now.Load().Add(time.Millisecond))
		second, err := c.Lock(ctx, key, time.Minute)
		if err != nil {
			t.Fatalf("Lock on an expired row = %v, want the lock", err)
		}
		if err := first.Release(ctx); !errors.Is(err, ErrLockNotHeld) {
			t.Errorf("expired holder's Release = %v, want ErrLockNotHeld", err)
		}
		if err := second.Release(ctx); err != nil {
			t.Errorf("new holder's Release = %v", err)
		}
	})
}
