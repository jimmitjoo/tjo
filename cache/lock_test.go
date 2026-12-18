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

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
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
			db, err := sql.Open("pgx", dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })

			prefix := fmt.Sprintf("pg_%d:", time.Now().UnixNano())
			c := NewSQLCache(db, DialectPostgres, prefix)
			if err := c.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = c.Flush(context.Background())
				_, _ = db.Exec(`DELETE FROM tjo_cache_locks WHERE lock_key LIKE $1`, prefix+"%")
			})
			fn(t, c)
		})
	}

	if dsn := os.Getenv("TJO_TEST_MYSQL_DSN"); dsn != "" {
		t.Run("mysql", func(t *testing.T) {
			db, err := sql.Open("mysql", dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })

			prefix := fmt.Sprintf("my_%d:", time.Now().UnixNano())
			c := NewSQLCache(db, DialectMySQL, prefix)
			if err := c.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = c.Flush(context.Background())
				_, _ = db.Exec(`DELETE FROM tjo_cache_locks WHERE lock_key LIKE ?`, prefix+"%")
			})
			fn(t, c)
		})
	}

	if dsn := os.Getenv("TJO_TEST_MARIADB_DSN"); dsn != "" {
		t.Run("mariadb", func(t *testing.T) {
			db, err := sql.Open("mysql", dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })

			prefix := fmt.Sprintf("maria_%d:", time.Now().UnixNano())
			c := NewSQLCache(db, DialectMySQL, prefix)
			if err := c.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = c.Flush(context.Background())
				_, _ = db.Exec(`DELETE FROM tjo_cache_locks WHERE lock_key LIKE ?`, prefix+"%")
			})
			fn(t, c)
		})
	}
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
