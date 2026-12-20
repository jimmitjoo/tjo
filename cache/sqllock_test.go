package cache

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

// A deadlock as go-sql-driver/mysql returns it. database/sql hands it to the
// caller as it is, unlike driver.ErrBadConn, which it retries on a fresh
// connection itself, so a failure injected here reaches Lock's own loop.
var deadlock = &mysql.MySQLError{
	Number:   1213,
	SQLState: [5]byte{'4', '0', '0', '0', '1'},
	Message:  "Deadlock found when trying to get lock; try restarting transaction",
}

// lockFaults lets a test fail Lock's statements on tjo_cache_locks, before or
// after they run, and counts them. write sees each upsert and decides whether
// to run it and what to answer; read runs before each read-back.
type lockFaults struct {
	write func(try int, run func() error) error
	read  func(try int) error
	// exec, when set, sees each upsert with the context the driver got, and
	// runs it on whichever context it chooses.
	exec func(ctx context.Context, run func(context.Context) error) error

	writes, reads, deletes, pauses atomic.Int32
}

type faultConnector struct {
	drv driver.Driver
	dsn string
	f   *lockFaults
}

func (c faultConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &faultConn{Conn: conn, f: c.f}, nil
}

func (c faultConnector) Driver() driver.Driver { return c.drv }

type faultConn struct {
	driver.Conn
	f *lockFaults
}

func (c *faultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	var res driver.Result
	run := func() (err error) {
		res, err = c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
		return err
	}
	switch {
	case strings.Contains(query, "INTO tjo_cache_locks"):
		try := int(c.f.writes.Add(1))
		if c.f.exec != nil {
			return nil, c.f.exec(ctx, func(ctx context.Context) error {
				_, err := c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
				return err
			})
		}
		if c.f.write != nil {
			err := c.f.write(try, run)
			return res, err
		}
	case strings.HasPrefix(query, "DELETE FROM tjo_cache_locks"):
		c.f.deletes.Add(1)
	}
	err := run()
	return res, err
}

func (c *faultConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.HasPrefix(query, "SELECT ") && strings.Contains(query, "FROM tjo_cache_locks") {
		try := int(c.f.reads.Add(1))
		if c.f.read != nil {
			if err := c.f.read(try); err != nil {
				return nil, err
			}
		}
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

// faultyLockCache is an SQLite SQLCache whose lock statements f can fail,
// with backoff counted instead of slept, and a plain handle on the same file
// for the test to look at and change rows behind Lock's back.
func faultyLockCache(t *testing.T) (*SQLCache, *lockFaults, *sql.DB) {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "locks.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	side, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = side.Close() })

	f := &lockFaults{}
	db := sql.OpenDB(faultConnector{drv: side.Driver(), dsn: dsn, f: f})
	t.Cleanup(func() { _ = db.Close() })

	c := NewSQLCache(db, DialectSQLite, "faulty:")
	c.pause = func(context.Context) error {
		f.pauses.Add(1)
		return nil
	}
	if err := c.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c, f, side
}

// lockRow returns the owner of key's row, or "" when there is none.
func lockRow(t *testing.T, side *sql.DB, key string) string {
	t.Helper()
	var owner string
	err := side.QueryRow(`SELECT owner FROM tjo_cache_locks WHERE lock_key = ?`, "faulty:"+key).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return owner
}

func TestSQLLockRetriesATransientWrite(t *testing.T) {
	c, f, side := faultyLockCache(t)
	f.write = func(try int, run func() error) error {
		if try == 1 {
			return deadlock
		}
		return run()
	}

	lk, err := c.Lock(context.Background(), "k", time.Minute)
	if err != nil {
		t.Fatalf("Lock after one deadlock = %v, want the lock", err)
	}
	if got := f.writes.Load(); got != 2 {
		t.Errorf("writes = %d, want 2", got)
	}
	if got := f.pauses.Load(); got != 1 {
		t.Errorf("backoffs = %d, want 1", got)
	}
	if got := lockRow(t, side, "k"); got != lk.Token() {
		t.Errorf("row owner = %q, want the lock's token %q", got, lk.Token())
	}
}

// The upsert applies and its answer is lost. The next try finds our token
// in the row, so the lock is ours and is not left to wait out its TTL.
func TestSQLLockLostWriteAnswerIsAcquired(t *testing.T) {
	c, f, side := faultyLockCache(t)
	f.write = func(try int, run func() error) error {
		if err := run(); err != nil || try > 1 {
			return err
		}
		return deadlock
	}

	lk, err := c.Lock(context.Background(), "k", time.Minute)
	if err != nil {
		t.Fatalf("Lock after a lost answer = %v, want the lock", err)
	}
	if got := lockRow(t, side, "k"); got != lk.Token() {
		t.Errorf("row owner = %q, want the lock's token %q", got, lk.Token())
	}
	if _, err := c.Lock(context.Background(), "k", time.Minute); !errors.Is(err, ErrLockNotAcquired) {
		t.Errorf("second Lock = %v, want ErrLockNotAcquired", err)
	}
}

// Every upsert applies and every answer is lost: Lock gives up after its
// budget and deletes the row it may have written.
func TestSQLLockEveryWriteAnswerLostLeavesNoRow(t *testing.T) {
	c, f, side := faultyLockCache(t)
	f.write = func(_ int, run func() error) error {
		if err := run(); err != nil {
			return err
		}
		return deadlock
	}

	if _, err := c.Lock(context.Background(), "k", time.Minute); !errors.Is(err, deadlock) {
		t.Fatalf("Lock = %v, want the deadlock", err)
	}
	if got := f.writes.Load(); got != lockTries {
		t.Errorf("writes = %d, want %d", got, lockTries)
	}
	if got := f.pauses.Load(); got != lockTries-1 {
		t.Errorf("backoffs = %d, want %d", got, lockTries-1)
	}
	if got := lockRow(t, side, "k"); got != "" {
		t.Errorf("row owned by %q left behind, want none", got)
	}
}

// The holder releases between our upsert, which left its row alone, and our
// read-back. No row is "not ours", not an error.
func TestSQLLockRowGoneBeforeReadBackIsNotAcquired(t *testing.T) {
	c, f, side := faultyLockCache(t)
	if _, err := side.Exec(`INSERT INTO tjo_cache_locks (lock_key, owner, expires_at) VALUES (?, ?, ?)`,
		"faulty:k", "other", time.Now().UTC().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	f.read = func(int) error {
		_, err := side.Exec(`DELETE FROM tjo_cache_locks WHERE lock_key = ?`, "faulty:k")
		return err
	}

	if _, err := c.Lock(context.Background(), "k", time.Minute); !errors.Is(err, ErrLockNotAcquired) {
		t.Fatalf("Lock = %v, want ErrLockNotAcquired", err)
	}
	if got := f.reads.Load(); got != 1 {
		t.Errorf("read-backs = %d, want 1", got)
	}
}

// The upsert applies every time and the read-back fails every time: Lock
// returns the error and deletes the row with its token.
func TestSQLLockReadBackFailingEveryTryLeavesNoRow(t *testing.T) {
	c, f, side := faultyLockCache(t)
	f.read = func(int) error { return deadlock }

	if _, err := c.Lock(context.Background(), "k", time.Minute); !errors.Is(err, deadlock) {
		t.Fatalf("Lock = %v, want the deadlock", err)
	}
	if got := f.reads.Load(); got != lockTries {
		t.Errorf("read-backs = %d, want %d", got, lockTries)
	}
	if got := f.deletes.Load(); got != 1 {
		t.Errorf("deletes = %d, want 1", got)
	}
	if got := lockRow(t, side, "k"); got != "" {
		t.Errorf("row owned by %q left behind, want none", got)
	}
}

// A read-back that fails for good after the upsert applied still takes the
// row it may have written with it.
func TestSQLLockReadBackFailingForGoodLeavesNoRow(t *testing.T) {
	c, f, side := faultyLockCache(t)
	gone := errors.New("disk I/O error (10)")
	f.read = func(int) error { return gone }

	if _, err := c.Lock(context.Background(), "k", time.Minute); !errors.Is(err, gone) {
		t.Fatalf("Lock = %v, want %v", err, gone)
	}
	if got := f.reads.Load(); got != 1 {
		t.Errorf("read-backs = %d, want 1", got)
	}
	if got := lockRow(t, side, "k"); got != "" {
		t.Errorf("row owned by %q left behind, want none", got)
	}
}

// A database that is down answers at once: one try, no backoff, and no
// clean-up for a write that never applied.
func TestSQLLockNonTransientErrorTriesOnce(t *testing.T) {
	c, f, _ := faultyLockCache(t)
	down := errors.New("dial tcp 127.0.0.1:3306: connect: connection refused")
	f.write = func(int, func() error) error { return down }

	if _, err := c.Lock(context.Background(), "k", time.Minute); !errors.Is(err, down) {
		t.Fatalf("Lock = %v, want %v", err, down)
	}
	if got := f.writes.Load(); got != 1 {
		t.Errorf("writes = %d, want 1", got)
	}
	if got := f.pauses.Load(); got != 0 {
		t.Errorf("backoffs = %d, want 0", got)
	}
	if got := f.deletes.Load(); got != 0 {
		t.Errorf("deletes = %d, want 0", got)
	}
}

// The caller's context ends while the upsert runs: the database may have
// applied it, and the answer is the context's error. Lock returns that error
// and deletes the row with its token, on a context of its own, which deletes
// nothing if the write never applied. Treated as a write that never applied, the row stayed, a
// lock nobody holds a token for, until its TTL: an idempotency request that
// lost its lock could then not take the key back and stored nothing (#616).
func TestSQLLockWriteCutOffByTheContextLeavesNoRow(t *testing.T) {
	for _, cut := range []error{context.DeadlineExceeded, context.Canceled} {
		t.Run(cut.Error(), func(t *testing.T) {
			c, f, side := faultyLockCache(t)
			ctx, end := endCallerContext(t, cut)
			f.write = func(try int, run func() error) error {
				if err := run(); err != nil || try > 1 {
					return err
				}
				return end()
			}

			if _, err := c.Lock(ctx, "k", time.Minute); !errors.Is(err, cut) {
				t.Fatalf("Lock = %v, want %v", err, cut)
			}
			if got := f.writes.Load(); got != 1 {
				t.Errorf("writes = %d, want 1: the context has ended, so there is no retry", got)
			}
			if got := lockRow(t, side, "k"); got != "" {
				t.Errorf("row owned by %q left behind, want none", got)
			}
			if _, err := c.Lock(context.Background(), "k", time.Minute); err != nil {
				t.Errorf("the next Lock = %v, want the lock", err)
			}
		})
	}
}

// The caller's context ends while the upsert is on its way. A driver told to
// give up answers with the context's error at once, but PostgreSQL finishes
// the statement anyway and commits it later: then a clean-up run straight
// after found no row to delete, and the row came after it, a lock nobody
// held a token for (#616). So Lock does not hand the write the caller's
// context: it waits for the answer and gives the lock back.
func TestSQLLockWriteTheCallerGaveUpOnLeavesNoRow(t *testing.T) {
	for _, how := range []error{context.DeadlineExceeded, context.Canceled} {
		t.Run(how.Error(), func(t *testing.T) {
			c, f, side := faultyLockCache(t)
			ctx, end := endCallerContext(t, how)
			committed := make(chan struct{})
			f.exec = func(execCtx context.Context, run func(context.Context) error) error {
				_ = end()
				if execCtx.Err() == nil {
					return run(execCtx)
				}
				go func() {
					defer close(committed)
					time.Sleep(50 * time.Millisecond)
					_ = run(context.Background())
				}()
				return execCtx.Err()
			}

			if _, err := c.Lock(ctx, "k", time.Minute); !errors.Is(err, how) {
				t.Fatalf("Lock = %v, want %v", err, how)
			}
			select {
			case <-committed:
			case <-time.After(200 * time.Millisecond):
			}
			if got := lockRow(t, side, "k"); got != "" {
				t.Errorf("row owned by %q left behind, want none", got)
			}
		})
	}
}

// The real backoff gives up as soon as the caller's context ends.
func TestSQLLockStopsRetryingWhenContextEnds(t *testing.T) {
	c, f, _ := faultyLockCache(t)
	c.pause = nil
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.write = func(int, func() error) error {
		cancel()
		return deadlock
	}

	if _, err := c.Lock(ctx, "k", time.Minute); err == nil {
		t.Fatal("Lock succeeded, want an error")
	}
	if got := f.writes.Load(); got != 1 {
		t.Errorf("writes = %d, want 1", got)
	}
}

func sqlDialect(kind testdb.Kind) Dialect {
	switch kind {
	case testdb.KindPostgres:
		return DialectPostgres
	case testdb.KindMySQL:
		return DialectMySQL
	default:
		return DialectSQLite
	}
}

// Regression (#282): MySQL and MariaDB report changed rows rather than matched
// rows unless clientFoundRows=true is set. Under a frozen clock (or any Extend
// whose new expiry equals the stored one), UPDATE reports 0 rows affected even
// though the holder still owns the unexpired lock.
func TestSQLLockExtendWithUnchangedExpirySucceeds(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		c := NewSQLCache(db, sqlDialect(e.Kind), "extend282:")
		ctx := context.Background()
		if err := c.Migrate(ctx); err != nil {
			t.Fatalf("Migrate: %v", err)
		}

		// Use non-zero nanoseconds so DATETIME(6) truncation on MySQL/MariaDB
		// is exercised alongside the exact same frozen timestamp.
		base := time.Date(2026, 6, 1, 12, 0, 0, 123456789, time.UTC)
		var now atomic.Pointer[time.Time]
		set := func(ts time.Time) { now.Store(&ts) }
		set(base)
		c.SetClock(func() time.Time { return *now.Load() })

		lk, err := c.Lock(ctx, "k", 10*time.Second)
		if err != nil {
			t.Fatalf("Lock: %v", err)
		}

		// Extend twice under a frozen clock with the same TTL.
		for i := 1; i <= 2; i++ {
			if err := lk.Extend(ctx, 10*time.Second); err != nil {
				t.Fatalf("frozen Extend #%d = %v, want nil", i, err)
			}
		}

		// Advance clock by 1s and extend with 9s so now+newTTL lands on the
		// exact stored expiry even though the clock moved.
		set(base.Add(time.Second))
		if err := lk.Extend(ctx, 9*time.Second); err != nil {
			t.Fatalf("matching-expiry Extend = %v, want nil", err)
		}

		// Another caller still sees the lock held.
		if _, err := c.Lock(ctx, "k", 10*time.Second); !errors.Is(err, ErrLockNotAcquired) {
			t.Fatalf("competing Lock while held = %v, want ErrLockNotAcquired", err)
		}

		// Extending to a later expiry then repeating at the same frozen instant
		// must both succeed and actually keep the lock alive until the new expiry.
		if err := lk.Extend(ctx, 20*time.Second); err != nil {
			t.Fatalf("longer Extend = %v, want nil", err)
		}
		if err := lk.Extend(ctx, 20*time.Second); err != nil {
			t.Fatalf("repeated longer Extend = %v, want nil", err)
		}
		set(base.Add(15 * time.Second))
		if _, err := c.Lock(ctx, "k", 10*time.Second); !errors.Is(err, ErrLockNotAcquired) {
			t.Fatalf("competing Lock before new expiry = %v, want ErrLockNotAcquired", err)
		}

		// Once expired, Extend MUST fail with ErrLockNotHeld even on MySQL.
		set(base.Add(21 * time.Second))
		if err := lk.Extend(ctx, 10*time.Second); !errors.Is(err, ErrLockNotHeld) {
			t.Fatalf("expired Extend = %v, want ErrLockNotHeld", err)
		}

		// A new holder takes over; stale holder's Extend still returns
		// ErrLockNotHeld and leaves the new holder's lock intact.
		fresh, err := c.Lock(ctx, "k", 10*time.Second)
		if err != nil {
			t.Fatalf("re-acquire after expiry: %v", err)
		}
		if err := lk.Extend(ctx, 10*time.Second); !errors.Is(err, ErrLockNotHeld) {
			t.Fatalf("stale Extend after takeover = %v, want ErrLockNotHeld", err)
		}
		if err := fresh.Release(ctx); err != nil {
			t.Fatalf("fresh Release: %v", err)
		}

		// Released lock cannot be extended.
		if err := fresh.Extend(ctx, 10*time.Second); !errors.Is(err, ErrLockNotHeld) {
			t.Fatalf("released Extend = %v, want ErrLockNotHeld", err)
		}
	})
}

// When the MySQL/MariaDB ownership check fails with a database error after a
// 0-row UPDATE, Extend returns that error instead of misreporting ErrLockNotHeld.
func TestSQLLockExtendMySQLCheckPropagatesDBError(t *testing.T) {
	c, f, side := faultyLockCache(t)
	// Reuse the SQLite fault harness while forcing DialectMySQL on the Extend
	// check path (same standard SQL syntax for UPDATE and SELECT 1).
	c.dialect = DialectMySQL
	ctx := context.Background()

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	c.SetClock(func() time.Time { return base })

	// Insert a live lock row directly and construct a matching Lock handle via
	// Lock() after temporarily switching back for the upsert.
	c.dialect = DialectSQLite
	lk, err := c.Lock(ctx, "k", 10*time.Second)
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	c.dialect = DialectMySQL

	// Delete the row behind Extend's back so UPDATE affects 0 rows on SQLite,
	// triggering the DialectMySQL fallback SELECT, and fail that SELECT.
	if _, err := side.Exec(`DELETE FROM tjo_cache_locks WHERE lock_key = ?`, "faulty:k"); err != nil {
		t.Fatal(err)
	}
	dbErr := errors.New("connection reset by peer")
	f.read = func(int) error { return dbErr }

	if err := lk.Extend(ctx, 10*time.Second); !errors.Is(err, dbErr) {
		t.Fatalf("Extend with failing ownership SELECT = %v, want %v", err, dbErr)
	}
}
