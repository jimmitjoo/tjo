package cache

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/sqlerr"
	"github.com/jimmitjoo/tjo/internal/sqlkeys"
)

// Dialect selects the SQL syntax and placeholder style for SQLCache.
type Dialect int

const (
	DialectPostgres Dialect = iota
	DialectMySQL
	DialectSQLite
)

// SQLCache stores cache entries and atomic distributed locks in an SQL
// database (SQLite, PostgreSQL or MySQL/MariaDB), so applications without
// Redis can still use caching, Remember and distributed locks.
type SQLCache struct {
	db      *sql.DB
	dialect Dialect
	Prefix  string

	// now replaces time.Now in tests.
	now func() time.Time
	// pause replaces Lock's backoff between tries in tests.
	pause func(context.Context) error

	cleanupMu   sync.Mutex
	cleanupStop context.CancelFunc
	cleanupDone chan struct{}
}

var (
	_ Cache  = (*SQLCache)(nil)
	_ Locker = (*SQLCache)(nil)
)

// NewSQLCache creates a database-backed cache. Call Migrate once before use.
func NewSQLCache(db *sql.DB, dialect Dialect, prefix string) *SQLCache {
	return &SQLCache{
		db:      db,
		dialect: dialect,
		Prefix:  prefix,
	}
}

// SetClock replaces time.Now for expiry, as the application's Clock does.
// Call it before the cache is used.
func (c *SQLCache) SetClock(now func() time.Time) { c.now = now }

func (c *SQLCache) clock() time.Time {
	if c.now != nil {
		return c.now().UTC()
	}
	return time.Now().UTC()
}

func (c *SQLCache) rebind(query string) string {
	if c.dialect != DialectPostgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, r := range query {
		if r == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

type cacheSchemaObject struct {
	name    string
	indexOn string   // the table, when this is an index
	keysOn  string   // the table, when this is the binary collation of keys
	keys    []string // those key columns
	// optional is a table Migrate may fail to create and still succeed.
	optional bool
	ddl      string
}

// A MySQL key column is sqlkeys.Type(collation, mysqlKeyChars): exact, so
// a key is the bytes it was given, as on PostgreSQL and SQLite. The server's
// default collation ignores case and accents (#354), and utf8mb4_bin, which
// came next, trailing spaces (#444).

// mysqlKeyChars is how many characters a key column holds. MySQL counts
// characters, not bytes. The TEXT key columns of PostgreSQL and SQLite hold
// any key.
const mysqlKeyChars = 191

// hashed starts, after Prefix, the stored key of a key that is too long for
// its column. The prefix is kept, so that Flush and EmptyByMatch still find
// the row by it.
const hashed = "sha256:"

// storedKey is the key of full's row. On MySQL a key longer than the column
// is stored under its hash, and so is a key that starts with hashed: a key
// that spells out another key's hash would otherwise be that key.
func (c *SQLCache) storedKey(full string) string {
	if c.dialect != DialectMySQL ||
		utf8.RuneCountInString(full) <= mysqlKeyChars && !strings.HasPrefix(full, c.Prefix+hashed) {
		return full
	}
	sum := sha256.Sum256([]byte(full))
	return c.Prefix + hashed + hex.EncodeToString(sum[:])
}

// exactKeys is a table's key columns being exact, which MySQL tables made
// before #354 (the server's default collation) and before #444 (utf8mb4_bin)
// are not. Other dialects compare bytes already.
//
// Migrate says the ALTER TABLE that converts them and never runs it.
// Changing a column's collation rebuilds the table with ALGORITHM=COPY, which
// blocks every write to it until the copy is done; tjo_cache can be large,
// and Migrate runs at start. The ALTER cannot collide: keys equal byte for
// byte were one key under the older collation too.
func exactKeys(table, collation string, columns ...string) cacheSchemaObject {
	cols := make([]sqlkeys.Column, len(columns))
	for i, column := range columns {
		cols[i] = sqlkeys.Column{Name: column, Size: mysqlKeyChars}
	}
	return cacheSchemaObject{
		name:   table + " key collation",
		keysOn: table,
		keys:   columns,
		ddl:    sqlkeys.Modify(table, collation, cols...),
	}
}

// Migrate creates tjo_cache, tjo_cache_locks, tjo_cache_counters and their
// expiry indexes if they do not already exist. Safe for concurrent startups
// and rows-only roles when the schema already exists.
func (c *SQLCache) Migrate(ctx context.Context) error {
	var cacheTable, lockTable, collation, key string
	switch c.dialect {
	case DialectPostgres:
		cacheTable = `CREATE TABLE IF NOT EXISTS tjo_cache (
			cache_key  TEXT PRIMARY KEY,
			value      BYTEA NOT NULL,
			expires_at TIMESTAMPTZ
		)`
		lockTable = `CREATE TABLE IF NOT EXISTS tjo_cache_locks (
			lock_key   TEXT PRIMARY KEY,
			owner      TEXT NOT NULL,
			expires_at TIMESTAMPTZ NOT NULL
		)`
	case DialectMySQL:
		var err error
		if collation, err = sqlkeys.Collation(ctx, c.db); err != nil {
			return fmt.Errorf("cache: migrate: %w", err)
		}
		key = sqlkeys.Type(collation, mysqlKeyChars)
		cacheTable = `CREATE TABLE IF NOT EXISTS tjo_cache (
			cache_key  ` + key + ` PRIMARY KEY,
			value      LONGBLOB NOT NULL,
			expires_at DATETIME(6) NULL
		)`
		lockTable = `CREATE TABLE IF NOT EXISTS tjo_cache_locks (
			lock_key   ` + key + ` PRIMARY KEY,
			owner      ` + key + ` NOT NULL,
			expires_at DATETIME(6) NOT NULL
		)`
	default:
		cacheTable = `CREATE TABLE IF NOT EXISTS tjo_cache (
			cache_key  TEXT PRIMARY KEY,
			value      BLOB NOT NULL,
			expires_at DATETIME
		)`
		lockTable = `CREATE TABLE IF NOT EXISTS tjo_cache_locks (
			lock_key   TEXT PRIMARY KEY,
			owner      TEXT NOT NULL,
			expires_at DATETIME NOT NULL
		)`
	}

	objects := []cacheSchemaObject{
		{name: "tjo_cache", ddl: cacheTable},
		exactKeys("tjo_cache", collation, "cache_key"),
		{name: "tjo_cache_expires", indexOn: "tjo_cache", ddl: `CREATE INDEX tjo_cache_expires ON tjo_cache (expires_at)`},
		{name: "tjo_cache_locks", ddl: lockTable},
		exactKeys("tjo_cache_locks", collation, "lock_key", "owner"),
		{name: "tjo_cache_locks_expires", indexOn: "tjo_cache_locks", ddl: `CREATE INDEX tjo_cache_locks_expires ON tjo_cache_locks (expires_at)`},
		// Counters (#400) came after the other two tables, so a role that
		// may only read and write rows, on a schema made before them, still
		// starts: Migrate says the DDL and goes on, and only Incr fails.
		{name: "tjo_cache_counters", optional: true, ddl: counterTable(key)},
		exactKeys("tjo_cache_counters", collation, "counter_key"),
		{name: "tjo_cache_counters_expires", indexOn: "tjo_cache_counters", ddl: `CREATE INDEX tjo_cache_counters_expires ON tjo_cache_counters (expires_at)`},
	}

	if c.dialect != DialectPostgres {
		return c.ensureObjects(ctx, c.db, objects)
	}
	// Looking again is not enough on PostgreSQL: the loser of the race failed
	// with 42710 and did not find the winner's table (#486). So what is
	// missing is created one instance at a time.
	return pglock.Ensure(ctx, c.db, pglock.CacheSchema, func(q pglock.Querier) bool {
		for _, o := range objects {
			if ok, err := c.schemaHas(ctx, q, o); err != nil || !ok {
				return true
			}
		}
		return false
	}, func(q pglock.Querier) error { return c.ensureObjects(ctx, q, objects) })
}

func (c *SQLCache) ensureObjects(ctx context.Context, q pglock.Querier, objects []cacheSchemaObject) error {
	for _, o := range objects {
		if o.keysOn != "" {
			// Said, never run: see exactKeys.
			exists, err := c.schemaHas(ctx, q, o)
			if err != nil {
				return fmt.Errorf("cache: migrate: looking for %s: %w", o.name, err)
			}
			if !exists {
				slog.Warn("cache: the key columns of this table ignore case and accents, or trailing spaces, so different keys can be taken for one; run the ddl once, at a quiet moment",
					"table", o.keysOn, "ddl", o.ddl)
			}
			continue
		}
		// Looking and creating are tried again when they lose to another
		// instance's DDL: MySQL's 1213 (#508).
		if failed := sqlerr.Ensure(ctx, q, o.name, o.ddl, func() (bool, error) { return c.schemaHas(ctx, q, o) }); failed != nil {
			var look *sqlerr.LookError
			if errors.As(failed, &look) {
				return fmt.Errorf("cache: migrate: looking for %s: %w", o.name, look.Err)
			}
			if o.optional {
				slog.Warn("cache: could not create table; counters (Incr) fail until it exists. Run the ddl once as a role that may create tables",
					"table", o.name, "error", failed, "ddl", o.ddl)
				continue
			}
			if o.indexOn != "" {
				slog.Warn("cache: could not create index; expiry sweeps will scan the table",
					"index", o.name, "table", o.indexOn, "error", failed, "ddl", o.ddl)
				continue
			}
			return fmt.Errorf("cache: migrate: %w\nRun this once as a role that may create tables:\n%s", failed, o.ddl)
		}
	}
	return nil
}

func (c *SQLCache) schemaHas(ctx context.Context, q pglock.Querier, o cacheSchemaObject) (bool, error) {
	var (
		query string
		args  []any
		want  = 1
	)
	switch {
	case o.keysOn != "" && c.dialect != DialectMySQL:
		return true, nil
	case o.keysOn != "":
		bad, err := sqlkeys.Inexact(ctx, q, o.keysOn, o.keys...)
		if errors.Is(err, sqlkeys.ErrNoTable) {
			// The optional counters table a rows-only role could not
			// create: its own object says so.
			return true, nil
		}
		return len(bad) == 0, err
	case c.dialect == DialectPostgres:
		query, args = `SELECT COUNT(*) FROM (SELECT to_regclass($1) AS rel) found WHERE rel IS NOT NULL`, []any{o.name}
	case c.dialect == DialectMySQL && o.indexOn != "":
		query = `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`
		args = []any{o.indexOn, o.name}
	case c.dialect == DialectMySQL:
		query = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`
		args = []any{o.name}
	case o.indexOn != "":
		query, args = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, []any{o.name}
	default:
		query, args = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, []any{o.name}
	}

	var n int
	if err := q.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return false, err
	}
	return n >= want, nil
}

// Has is Get without the value, so that the two agree on which row is key's
// (#354).
func (c *SQLCache) Has(ctx context.Context, key string) (bool, error) {
	_, err := c.Get(ctx, key)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (c *SQLCache) Get(ctx context.Context, key string) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fullKey := c.Prefix + key
	var raw []byte
	err := c.db.QueryRowContext(ctx, c.rebind(
		`SELECT value FROM tjo_cache WHERE cache_key = ? AND (expires_at IS NULL OR expires_at > ?)`),
		c.storedKey(fullKey), c.clock()).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	decoded, err := Decode(string(raw))
	if err != nil {
		return nil, err
	}
	// The row can be another key's: on a MySQL table made before #354, one
	// that differs only in case or accents. It holds no value under ours, and
	// that is a miss, never the other key's value.
	value, ok := decoded[fullKey]
	if !ok {
		return nil, ErrNotFound
	}
	return value, nil
}

func (c *SQLCache) Set(ctx context.Context, key string, value any, ttl ...int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fullKey := c.Prefix + key
	encoded, err := Encode(Entry{fullKey: value})
	if err != nil {
		return err
	}

	var expiresAt any
	if len(ttl) > 0 && ttl[0] > 0 {
		expiresAt = c.clock().Add(time.Duration(ttl[0]) * time.Second)
	}

	var query string
	switch c.dialect {
	case DialectMySQL:
		query = `INSERT INTO tjo_cache (cache_key, value, expires_at) VALUES (?, ?, ?)
		         ON DUPLICATE KEY UPDATE value = VALUES(value), expires_at = VALUES(expires_at)`
	default:
		query = `INSERT INTO tjo_cache (cache_key, value, expires_at) VALUES (?, ?, ?)
		         ON CONFLICT (cache_key) DO UPDATE SET value = excluded.value, expires_at = excluded.expires_at`
	}

	_, err = c.db.ExecContext(ctx, c.rebind(query), c.storedKey(fullKey), encoded, expiresAt)
	return err
}

func (c *SQLCache) Forget(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := c.db.ExecContext(ctx, c.rebind(`DELETE FROM tjo_cache WHERE cache_key = ?`), c.storedKey(c.Prefix+key))
	return err
}

func (c *SQLCache) EmptyByMatch(ctx context.Context, pattern string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	toDelete, err := c.matching(ctx, c.Prefix+pattern)
	if err != nil {
		return err
	}
	for _, k := range toDelete {
		if _, err := c.db.ExecContext(ctx, c.rebind(`DELETE FROM tjo_cache WHERE cache_key = ?`), k); err != nil {
			return err
		}
	}
	return nil
}

// matching returns the stored keys of the rows whose key matches pattern. A
// hashed row's key does not show the key, and an invalidation that missed it
// would leave the stale value it was meant to remove. So those rows alone are
// read, and matched by the key their entry holds.
func (c *SQLCache) matching(ctx context.Context, pattern string) ([]string, error) {
	query := `SELECT cache_key, CASE WHEN cache_key LIKE ? ESCAPE '!' THEN value END FROM tjo_cache`
	args := []any{escapeLikePrefix(c.Prefix+hashed) + "%"}
	if c.Prefix != "" {
		query += ` WHERE cache_key LIKE ? ESCAPE '!'`
		args = append(args, escapeLikePrefix(c.Prefix)+"%")
	}
	rows, err := c.db.QueryContext(ctx, c.rebind(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var found []string
	for rows.Next() {
		var (
			stored string
			raw    []byte
		)
		if err := rows.Scan(&stored, &raw); err != nil {
			return nil, err
		}
		key, err := rowKey(stored, raw)
		if err != nil {
			return nil, err
		}
		matched, err := path.Match(pattern, key)
		if err != nil {
			return nil, err
		}
		if matched {
			found = append(found, stored)
		}
	}
	return found, rows.Err()
}

// rowKey is the key a row was set for: its stored key, or, when its value
// was read because the row is hashed, the one key of its entry.
func rowKey(stored string, raw []byte) (string, error) {
	if raw == nil {
		return stored, nil
	}
	entry, err := Decode(string(raw))
	if err != nil {
		return "", err
	}
	for key := range entry {
		return key, nil
	}
	return stored, nil
}

func (c *SQLCache) Flush(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.Prefix != "" {
		_, err := c.db.ExecContext(ctx, c.rebind(`DELETE FROM tjo_cache WHERE cache_key LIKE ? ESCAPE '!'`), escapeLikePrefix(c.Prefix)+"%")
		return err
	}
	_, err := c.db.ExecContext(ctx, `DELETE FROM tjo_cache`)
	return err
}

// Lock atomically acquires a token-fenced lock in tjo_cache_locks for ttl.
// If another holder owns an unexpired lock on key, Lock returns ErrLockNotAcquired.
// It returns another error only when the database could not answer: the
// context ended, the error was not a transient one such as a deadlock, or
// every one of a few quick tries failed.
//
// Expiry is evaluated against the application clock (time.Now().UTC()), matching
// the SQL job queue. Keep lock TTLs well above expected clock skew when running
// multiple application instances.
func (c *SQLCache) Lock(ctx context.Context, key string, ttl time.Duration) (*Lock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ttl <= 0 {
		return nil, errors.New("cache: lock ttl must be positive")
	}
	token, err := newLockToken()
	if err != nil {
		return nil, err
	}

	stored := c.storedKey(c.Prefix + key)
	if err := c.acquire(ctx, stored, token, ttl); err != nil {
		return nil, err
	}

	return &Lock{
		key:   key,
		token: token,
		release: func(rctx context.Context, _, tok string) error {
			if err := rctx.Err(); err != nil {
				return err
			}
			res, err := c.db.ExecContext(rctx, c.rebind(
				`DELETE FROM tjo_cache_locks WHERE lock_key = ? AND owner = ?`),
				stored, tok)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				return ErrLockNotHeld
			}
			return nil
		},
		extend: func(ectx context.Context, _, tok string, newTTL time.Duration) error {
			if err := ectx.Err(); err != nil {
				return err
			}
			if newTTL <= 0 {
				return errors.New("cache: lock ttl must be positive")
			}
			now := c.clock()
			res, err := c.db.ExecContext(ectx, c.rebind(
				`UPDATE tjo_cache_locks SET expires_at = ? WHERE lock_key = ? AND owner = ? AND expires_at > ?`),
				now.Add(newTTL), stored, tok, now)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				if c.dialect != DialectMySQL {
					return ErrLockNotHeld
				}
				// MySQL and MariaDB report changed rows rather than matched
				// rows unless clientFoundRows=true is set, so an Extend whose
				// new expires_at equals the stored one (for instance under a
				// frozen test clock) returns 0 rows affected even while held.
				// Confirm ownership before reporting the lock as lost (#282).
				var held int
				err = c.db.QueryRowContext(ectx,
					`SELECT 1 FROM tjo_cache_locks WHERE lock_key = ? AND owner = ? AND expires_at > ?`,
					stored, tok, now).Scan(&held)
				if errors.Is(err, sql.ErrNoRows) {
					return ErrLockNotHeld
				}
				return err
			}
			return nil
		},
	}, nil
}

// lockTries bounds Lock's tries. Lock sits on the request path (the
// idempotency middleware), so a database that keeps failing must cost little
// more than one try.
const lockTries = 3

// acquire takes the lock row stored for token, or returns ErrLockNotAcquired
// when another token holds a live row. A deadlock, lock wait timeout,
// serialization failure or busy database is retried, as InnoDB raises them
// when callers race on one key and a holder releases it (#417); any other
// error returns at once.
//
// When acquire returns an error after a write that may have applied, it
// deletes the row if it holds our token, so the lock does not wait out its
// TTL with nobody to release it. Its statements run on lockWriteContext, so a
// caller whose context ends while one runs still learns what it did: a lock
// taken for a caller that has gone is deleted, and the caller gets its
// context's error.
func (c *SQLCache) acquire(ctx context.Context, stored, token string, ttl time.Duration) error {
	wctx, stop := lockWriteContext(ctx)
	defer stop()
	mayHaveWritten := false
	for try := 1; ; try++ {
		wrote, err := c.tryAcquireSQLLock(wctx, stored, token, ttl)
		mayHaveWritten = mayHaveWritten || wrote
		if err == nil && ctx.Err() != nil {
			c.deleteOwnLock(ctx, stored, token)
			return ctx.Err()
		}
		if err == nil || errors.Is(err, ErrLockNotAcquired) {
			return err
		}
		if !sqlerr.Transient(err) || try == lockTries || c.backoff(ctx) != nil {
			if mayHaveWritten {
				c.deleteOwnLock(ctx, stored, token)
			}
			return err
		}
	}
}

// tryAcquireSQLLock writes the row for token, inserting it or taking over an
// expired one in one statement, then reads it back: the lock is ours if and
// only if the row holds our token. The token is random, so the row answers
// whatever the driver reported for the write, and a retry after a lost answer
// finds our own token there. wrote reports whether the write may have
// applied: after a transient error, or when its context ended while it ran
// (lockWriteContext's extra time ran out too), since the database may commit
// it after the driver gave up waiting. Reported as not written, that row was
// a lock nobody held a token for, until its TTL (#616).
//
// The read-back does not look at the clock. The TTL runs from the write, as
// the row says; another caller can take an expired row over, and then it no
// longer holds our token. Comparing expires_at with the time of the read-back
// instead reported a Lock whose answer came after its TTL as held by someone
// else, with its own row left in the table (#448).
func (c *SQLCache) tryAcquireSQLLock(ctx context.Context, stored, token string, ttl time.Duration) (wrote bool, err error) {
	now := c.clock()
	query, args := c.lockUpsert(stored, token, now, now.Add(ttl))
	if _, err := c.db.ExecContext(ctx, query, args...); err != nil {
		cut := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
		return cut || sqlerr.Transient(err), err
	}

	var owner string
	err = c.db.QueryRowContext(ctx, c.rebind(
		`SELECT owner FROM tjo_cache_locks WHERE lock_key = ?`), stored).Scan(&owner)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// Released by its holder or swept since the write: not ours.
		return true, ErrLockNotAcquired
	case err != nil:
		return true, err
	case owner != token:
		return true, ErrLockNotAcquired
	}
	return true, nil
}

// lockUpsert inserts the row, or takes it over when it has expired. MySQL
// and MariaDB have no WHERE on ON DUPLICATE KEY UPDATE, so each column keeps
// its value unless the old expires_at has passed. owner is assigned first:
// the assignments run left to right, so both conditions read the old
// expires_at. The values are passed again rather than through VALUES(), which
// MySQL 8.0.20 deprecates and whose replacement MariaDB does not have.
func (c *SQLCache) lockUpsert(stored, token string, now, expiresAt time.Time) (string, []any) {
	if c.dialect == DialectMySQL {
		return `INSERT INTO tjo_cache_locks (lock_key, owner, expires_at) VALUES (?, ?, ?)
			ON DUPLICATE KEY UPDATE
				owner = IF(expires_at <= ?, ?, owner),
				expires_at = IF(expires_at <= ?, ?, expires_at)`,
			[]any{stored, token, expiresAt, now, token, now, expiresAt}
	}
	return c.rebind(`INSERT INTO tjo_cache_locks (lock_key, owner, expires_at) VALUES (?, ?, ?)
		ON CONFLICT (lock_key) DO UPDATE SET owner = excluded.owner, expires_at = excluded.expires_at
		WHERE tjo_cache_locks.expires_at <= ?`),
		[]any{stored, token, expiresAt, now}
}

// backoff waits 5 to 25 ms before the next try, jittered so that callers who
// collided do not collide again in step, or returns early when ctx ends.
func (c *SQLCache) backoff(ctx context.Context) error {
	if c.pause != nil {
		return c.pause(ctx)
	}
	t := time.NewTimer(5*time.Millisecond + rand.N(20*time.Millisecond))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// deleteOwnLock is best effort: the caller's context may be what ended, and
// if the delete fails too the row expires after its TTL.
func (c *SQLCache) deleteOwnLock(ctx context.Context, stored, token string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockCleanupTimeout)
	defer cancel()
	_, _ = c.db.ExecContext(ctx, c.rebind(
		`DELETE FROM tjo_cache_locks WHERE lock_key = ? AND owner = ?`), stored, token)
}

// Sweep deletes expired rows from tjo_cache, tjo_cache_locks and
// tjo_cache_counters.
func (c *SQLCache) Sweep(ctx context.Context) error {
	now := c.clock()
	if _, err := c.db.ExecContext(ctx, c.rebind(
		`DELETE FROM tjo_cache WHERE expires_at IS NOT NULL AND expires_at <= ?`), now); err != nil {
		return err
	}
	if _, err := c.db.ExecContext(ctx, c.rebind(
		`DELETE FROM tjo_cache_locks WHERE expires_at <= ?`), now); err != nil {
		return err
	}
	if _, err := c.db.ExecContext(ctx, c.rebind(
		`DELETE FROM tjo_cache_counters WHERE expires_at <= ?`), now.UnixMilli()); err != nil && !c.isMissingTable(err) {
		return err
	}
	return nil
}

// StartCleanup runs periodic expiry sweeps until StopCleanup is called.
func (c *SQLCache) StartCleanup(interval time.Duration) {
	if interval <= 0 {
		return
	}
	c.cleanupMu.Lock()
	defer c.cleanupMu.Unlock()
	if c.cleanupStop != nil {
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	c.cleanupStop = cancel
	c.cleanupDone = done

	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := c.Sweep(ctx); err != nil && ctx.Err() == nil {
					slog.Warn("cache: could not delete expired entries", "error", err)
				}
			}
		}
	}()
}

// StopCleanup stops the background expiry sweep and waits for it to exit.
// Safe to call when StartCleanup was never called, or more than once.
func (c *SQLCache) StopCleanup() {
	c.cleanupMu.Lock()
	cancel := c.cleanupStop
	done := c.cleanupDone
	c.cleanupStop = nil
	c.cleanupDone = nil
	c.cleanupMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func escapeLikePrefix(s string) string {
	r := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")
	return r.Replace(s)
}
