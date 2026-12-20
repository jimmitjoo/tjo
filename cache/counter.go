package cache

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gomodule/redigo/redis"

	"github.com/jimmitjoo/tjo/internal/sqlerr"
)

// Counter is an atomic counter that every instance on the same backend
// shares, such as the one a rate limit across instances counts with (#400).
// RedisCache and SQLCache are Counters.
type Counter interface {
	// Incr adds one to key and returns the new count. A key that does not
	// exist, or whose ttl has passed, starts again at 1 and expires ttl
	// from now; later increments do not move the expiry. ttl must be
	// positive.
	Incr(ctx context.Context, key string, ttl time.Duration) (int64, error)
	// ResetCounter removes key's count. A key that has none is no error.
	ResetCounter(ctx context.Context, key string) error
}

var (
	_ Counter = (*RedisCache)(nil)
	_ Counter = (*SQLCache)(nil)
)

var errCounterTTL = errors.New("cache: counter ttl must be positive")

// counterTTLms is ttl in whole milliseconds, at least one: a ttl below a
// millisecond is one, not no expiry.
func counterTTLms(ttl time.Duration) (int64, error) {
	if ttl <= 0 {
		return 0, errCounterTTL
	}
	return max(ttl.Milliseconds(), 1), nil
}

// redisIncrScript counts and sets the expiry on the first count, in one step
// so no counter is left without one. A counter that has none anyway (written
// by something else, or a PEXPIRE that failed) gets it on its next count.
var redisIncrScript = redis.NewScript(1, `local n = redis.call("INCR", KEYS[1])
if n == 1 or redis.call("PTTL", KEYS[1]) == -1 then redis.call("PEXPIRE", KEYS[1], ARGV[1]) end
return n`)

func (c *RedisCache) Incr(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	ms, err := counterTTLms(ttl)
	if err != nil {
		return 0, err
	}
	conn, err := c.Conn.GetContext(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	return redis.Int64(redisIncrScript.DoContext(ctx, conn, c.Prefix+key, ms))
}

func (c *RedisCache) ResetCounter(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := c.Conn.GetContext(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = redis.DoContext(conn, ctx, "DEL", c.Prefix+key)
	return err
}

// Incr is one statement, an upsert that returns the new count, so increments
// from any number of instances are each counted once. Its expiry is Unix
// milliseconds, so the counter is exact whatever the column precision.
//
// PostgreSQL and SQLite return the count with RETURNING. MySQL and MariaDB
// have no RETURNING here: the count is put through LAST_INSERT_ID(expr),
// which the statement's own result carries, so clientFoundRows does not
// matter. The assignments of ON DUPLICATE KEY UPDATE run left to right, and
// n is assigned before expires_at changes, so both see the old expiry.
//
// A deadlock between two instances inserting one new key (MySQL 1213), or a
// busy SQLite, is tried again: the statement did not apply.
func (c *SQLCache) Incr(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	ms, err := counterTTLms(ttl)
	if err != nil {
		return 0, err
	}
	stored := c.storedKey(c.Prefix + key)
	var n int64
	err = sqlerr.Retry(ctx, func() error {
		now := c.clock().UnixMilli()
		expires := now + ms
		if c.dialect == DialectMySQL {
			res, err := c.db.ExecContext(ctx,
				`INSERT INTO tjo_cache_counters (counter_key, n, expires_at) VALUES (?, LAST_INSERT_ID(1), ?)
				 ON DUPLICATE KEY UPDATE
				   n = LAST_INSERT_ID(IF(expires_at <= ?, 1, n + 1)),
				   expires_at = IF(expires_at <= ?, ?, expires_at)`,
				stored, expires, now, now, expires)
			if err != nil {
				return err
			}
			n, err = res.LastInsertId()
			return err
		}
		return c.db.QueryRowContext(ctx, c.rebind(
			`INSERT INTO tjo_cache_counters (counter_key, n, expires_at) VALUES (?, 1, ?)
			 ON CONFLICT (counter_key) DO UPDATE SET
			   n = CASE WHEN tjo_cache_counters.expires_at <= ? THEN 1 ELSE tjo_cache_counters.n + 1 END,
			   expires_at = CASE WHEN tjo_cache_counters.expires_at <= ? THEN ? ELSE tjo_cache_counters.expires_at END
			 RETURNING n`),
			stored, expires, now, now, expires).Scan(&n)
	})
	if err != nil {
		return 0, fmt.Errorf("cache: counting %q: %w", key, err)
	}
	return n, nil
}

func (c *SQLCache) ResetCounter(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := c.db.ExecContext(ctx, c.rebind(`DELETE FROM tjo_cache_counters WHERE counter_key = ?`),
		c.storedKey(c.Prefix+key))
	return err
}

// counterTable is tjo_cache_counters with key the MySQL key column type, or
// "" for TEXT on the other dialects.
func counterTable(key string) string {
	if key == "" {
		key = "TEXT"
	}
	return `CREATE TABLE IF NOT EXISTS tjo_cache_counters (
			counter_key ` + key + ` PRIMARY KEY,
			n           BIGINT NOT NULL,
			expires_at  BIGINT NOT NULL
		)`
}

// isMissingTable reports whether err says tjo_cache_counters does not exist,
// so that Sweep still sweeps the other tables on a schema Migrate could not
// add it to.
func (c *SQLCache) isMissingTable(err error) bool {
	msg := err.Error()
	switch c.dialect {
	case DialectPostgres:
		// pgx says the SQLSTATE; lib/pq, passed in directly, only the text.
		return strings.Contains(msg, "SQLSTATE 42P01") || strings.Contains(msg, "does not exist")
	case DialectMySQL:
		return strings.Contains(msg, "Error 1146")
	}
	return strings.Contains(msg, "no such table")
}
