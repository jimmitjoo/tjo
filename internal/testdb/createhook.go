package testdb

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/jimmitjoo/tjo/internal/sqlerr"
)

// ErrDeadlock is how MySQL refuses a statement that lost to another session's
// DDL, as instances creating one schema together do (#508).
var ErrDeadlock = errors.New("Error 1213 (40001): Deadlock found when trying to get lock; try restarting transaction")

// FailCreate makes the first times creates of the schema object name fail
// with err, as if they had lost to another instance, for the rest of the
// test. It returns the number of creates of name tried so far. The test must
// not run in parallel.
func FailCreate(t *testing.T, name string, err error, times int) func() int {
	t.Helper()
	var tried atomic.Int32
	old := sqlerr.CreateHook
	sqlerr.CreateHook = func(n string) error {
		if old != nil {
			if err := old(n); err != nil {
				return err
			}
		}
		if n != name {
			return nil
		}
		if int(tried.Add(1)) <= times {
			return err
		}
		return nil
	}
	t.Cleanup(func() { sqlerr.CreateHook = old })
	return func() int { return int(tried.Load()) }
}
