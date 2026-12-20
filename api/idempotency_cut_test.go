package api

import (
	"context"
	"database/sql/driver"
	"strings"
	"sync/atomic"

	"github.com/gomodule/redigo/redis"
)

// cutLockConn is a Redis connection on which, once cut is set, the next SET
// NX (a lock) is applied and answered with context.DeadlineExceeded.
type cutLockConn struct {
	redis.Conn
	cut *atomic.Bool
}

func (c *cutLockConn) DoContext(ctx context.Context, cmd string, args ...any) (any, error) {
	reply, err := c.Conn.(redis.ConnWithContext).DoContext(ctx, cmd, args...)
	if strings.EqualFold(cmd, "SET") && takesLock(args) && c.cut.CompareAndSwap(true, false) {
		return nil, context.DeadlineExceeded
	}
	return reply, err
}

// takesLock reports whether SET's arguments make it a lock: NX.
func takesLock(args []any) bool {
	for _, a := range args {
		if s, ok := a.(string); ok && strings.EqualFold(s, "NX") {
			return true
		}
	}
	return false
}

func (c *cutLockConn) ReceiveContext(ctx context.Context) (any, error) {
	return c.Conn.(redis.ConnWithContext).ReceiveContext(ctx)
}

// cutLockConnector opens connections on which, once cut is set, the next
// write to tjo_cache_locks that takes a lock is applied and answered with
// context.DeadlineExceeded.
type cutLockConnector struct {
	drv driver.Driver
	dsn string
	cut *atomic.Bool
}

func (c cutLockConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &cutLockSQLConn{Conn: conn, cut: c.cut}, nil
}

func (c cutLockConnector) Driver() driver.Driver { return c.drv }

type cutLockSQLConn struct {
	driver.Conn
	cut *atomic.Bool
}

func (c *cutLockSQLConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	res, err := c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
	return cutLockResult(c.cut, query, res, err)
}

// cutLockResult answers a write that took a lock with
// context.DeadlineExceeded once cut is set, after the write was applied.
func cutLockResult(cut *atomic.Bool, query string, res driver.Result, err error) (driver.Result, error) {
	if err == nil && strings.Contains(query, "INTO tjo_cache_locks") && cut.CompareAndSwap(true, false) {
		return nil, context.DeadlineExceeded
	}
	return res, err
}

func (c *cutLockSQLConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

// PrepareContext prepares statements that cut as ExecContext does. The MySQL
// driver answers ExecContext with driver.ErrSkip for a statement with
// arguments, and database/sql then prepares it instead, so a cut that only
// ExecContext made never landed on MySQL or MariaDB.
func (c *cutLockSQLConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	var st driver.Stmt
	var err error
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		st, err = p.PrepareContext(ctx, query)
	} else {
		st, err = c.Conn.Prepare(query)
	}
	if err != nil {
		return nil, err
	}
	return &cutLockStmt{Stmt: st, query: query, cut: c.cut}, nil
}

type cutLockStmt struct {
	driver.Stmt
	query string
	cut   *atomic.Bool
}

func (s *cutLockStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	res, err := s.Stmt.(driver.StmtExecContext).ExecContext(ctx, args)
	return cutLockResult(s.cut, s.query, res, err)
}

func (s *cutLockStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
}

func (c *cutLockSQLConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}
