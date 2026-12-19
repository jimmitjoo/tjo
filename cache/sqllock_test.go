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
	if strings.HasPrefix(query, "SELECT owner") && strings.Contains(query, "FROM tjo_cache_locks") {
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
