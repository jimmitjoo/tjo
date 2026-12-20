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
	if err == nil && strings.Contains(query, "INTO tjo_cache_locks") && c.cut.CompareAndSwap(true, false) {
		return nil, context.DeadlineExceeded
	}
	return res, err
}

func (c *cutLockSQLConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func (c *cutLockSQLConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return p.PrepareContext(ctx, query)
	}
	return c.Conn.Prepare(query)
}

func (c *cutLockSQLConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}
