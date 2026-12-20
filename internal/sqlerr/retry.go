package sqlerr

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"time"
)

// retryAttempts bounds Retry: the four waits between them add up to under a
// second.
const retryAttempts = 5

// Retry runs fn until it succeeds, fails with an error that is not
// Transient, or has been tried retryAttempts times, and returns its last
// error. Between tries it waits 50 ms, doubling, with up to half again of
// jitter so instances that collided do not collide again; it returns ctx's
// error when ctx ends first.
//
// It is for statements that can lose to another session doing the same at
// the same moment, such as instances creating one schema together on MySQL
// (1213, #508). Transient errors say the statement did not apply, so trying
// it again is safe.
func Retry(ctx context.Context, fn func() error) error {
	wait := 50 * time.Millisecond
	for n := 1; ; n++ {
		err := fn()
		if err == nil || !Transient(err) || n == retryAttempts {
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		t := time.NewTimer(wait + rand.N(wait/2+1))
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		wait *= 2
	}
}

// Execer runs a schema statement: a *sql.DB, or the locked transaction
// pglock.Do gives on PostgreSQL.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// CreateHook, when set, runs before every create Ensure makes, and an error
// it returns stands in for the statement's. It lets a test make a create lose
// to another instance deterministically, which live databases do only now
// and then (#508). It is nil outside tests; a test that sets it restores it
// in t.Cleanup and does not run in parallel.
var CreateHook func(name string) error

// LookError is a failure to find out whether a schema object exists, as
// opposed to a failure to create it.
type LookError struct{ Err error }

func (e *LookError) Error() string { return e.Err.Error() }
func (e *LookError) Unwrap() error { return e.Err }

// Ensure makes the schema object name exist: it looks with has and, when the
// object is missing, runs ddl on q. Both are tried again while their error is
// Transient, so an instance that loses to another one creating the same
// schema finds that one's object, or creates it once the other has finished.
// A create that still fails is looked for once more, because the usual cause
// is another instance that has just made it (MySQL's 1050 and 1061).
//
// It returns nil when the object exists, a *LookError when looking failed,
// and otherwise the create's error.
func Ensure(ctx context.Context, q Execer, name, ddl string, has func() (bool, error)) error {
	err := Retry(ctx, func() error {
		exists, err := has()
		if err != nil {
			return &LookError{err}
		}
		if exists {
			return nil
		}
		if CreateHook != nil {
			if err := CreateHook(name); err != nil {
				return err
			}
		}
		_, err = q.ExecContext(ctx, ddl)
		return err
	})
	var look *LookError
	if err == nil || errors.As(err, &look) {
		return err
	}
	if exists, lookErr := has(); lookErr == nil && exists {
		return nil
	}
	return err
}
