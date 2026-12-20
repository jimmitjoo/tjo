# Cache and Distributed Locks

Package `cache` provides a context-aware `cache.Cache` interface with Redis,
SQL (`CACHE=database`), and Badger backends, single-flight `cache.Remember`,
and atomic token-fenced distributed locks (`cache.Locker`) on both Redis and
SQL databases.

## Configuring a cache backend

Set `CACHE` in `.env` (see [Configuration](configuration.md)):

- `CACHE=database`: stores entries in `tjo_cache` and locks in `tjo_cache_locks`
  on SQLite, PostgreSQL, MySQL, or MariaDB with no extra infrastructure.
- `CACHE=redis`: stores entries and Lua-fenced locks in Redis.
- `CACHE=badger`: local embedded disk cache (no distributed locks).

When constructing a SQL cache directly, call `Migrate` once at startup:

```go
package cacheguide

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/jimmitjoo/tjo/cache"
)

func setupSQLCache(ctx context.Context, db *sql.DB) (*cache.SQLCache, error) {
	c := cache.NewSQLCache(db, cache.DialectPostgres, "app:")
	if err := c.Migrate(ctx); err != nil {
		return nil, err
	}
	return c, nil
}
```

## Reading, writing, and `Remember`

Every cache method takes `context.Context` as its first argument, and cache
misses return `cache.ErrNotFound`. Use `cache.Remember[T]` to deduplicate
concurrent cold-cache loads (single-flight): one loader runs per cold key,
individual caller cancellation does not abort sibling waiters, and loader
errors are never cached.

```go
func loadExchangeRate(ctx context.Context, c cache.Cache, pair string, fetch func(context.Context) (float64, error)) (float64, error) {
	rate, err := cache.GetTyped[float64](ctx, c, "fx:"+pair)
	if err == nil {
		return rate, nil
	}
	if !errors.Is(err, cache.ErrNotFound) {
		return 0, err
	}
	return cache.Remember(ctx, c, "fx:"+pair, 5*time.Minute, fetch)
}
```

## Atomic distributed locks

`RedisCache` and `SQLCache` both implement `cache.Locker`. Every lock carries a
unique owner token so `Extend` and `Release` are fenced: if a lock expires and
another worker acquires it, the stale caller receives `cache.ErrLockNotHeld`
and never releases or extends the new holder's lock.

A `Lock` that returns an error leaves no lock of its own behind, so the key
is never held until its TTL by a token nobody has. When the context ends
while the lock is being written, `Lock` waits up to a second more for the
store's answer; if it got the lock, it gives it back and returns the
context's error. When an answer is lost all the same (the store did not
answer in time, or the connection broke), `Lock` deletes the key if it holds
its own token.

```go
func runExclusive(ctx context.Context, locker cache.Locker, key string, work func(context.Context) error) error {
	lk, err := locker.Lock(ctx, key, 30*time.Second)
	if errors.Is(err, cache.ErrLockNotAcquired) {
		return nil // another worker already holds the key
	}
	if err != nil {
		return err
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = lk.Release(releaseCtx)
	}()

	if err := lk.Extend(ctx, 30*time.Second); err != nil {
		return err
	}
	return work(ctx)
}
```

See also [Scheduling](scheduling.md) (`OnOneInstance` / `WithoutOverlapping`)
and [Idempotency](idempotency.md), both of which build on `cache.Locker`.
