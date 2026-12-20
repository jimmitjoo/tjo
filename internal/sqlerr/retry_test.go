package sqlerr

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

var errDeadlock = errors.New("Error 1213 (40001): Deadlock found when trying to get lock; try restarting transaction")
var errDenied = errors.New("ERROR: permission denied for schema public (SQLSTATE 42501)")

// A statement that loses to another session's DDL is tried again, and the
// first success ends it.
func TestRetryRepeatsATransientError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		err := Retry(context.Background(), func() error {
			calls++
			if calls < 3 {
				return errDeadlock
			}
			return nil
		})
		if err != nil || calls != 3 {
			t.Fatalf("got %v after %d calls, want nil after 3", err, calls)
		}
	})
}

// It gives up after a bound, with the last error, and waits only between
// tries: four waits, the last before the fifth try.
func TestRetryIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var last time.Time
		calls := 0
		err := Retry(context.Background(), func() error {
			calls++
			last = time.Now()
			return errDeadlock
		})
		if !errors.Is(err, errDeadlock) || calls != retryAttempts {
			t.Fatalf("got %v after %d calls, want the deadlock after %d", err, calls, retryAttempts)
		}
		if time.Since(last) != 0 {
			t.Errorf("waited %v after the last try", time.Since(last))
		}
		if waited := last.Sub(start); waited < 750*time.Millisecond || waited > 1125*time.Millisecond {
			t.Errorf("waited %v in all, want 50+100+200+400 ms plus at most half of jitter", waited)
		}
	})
}

// Anything else, such as a role that may not create tables, fails at once.
func TestRetryDoesNotRepeatOtherErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		err := Retry(context.Background(), func() error { calls++; return errDenied })
		if !errors.Is(err, errDenied) || calls != 1 {
			t.Fatalf("got %v after %d calls, want the error after 1", err, calls)
		}
	})
}

// A context that ends, before or while waiting, stops the retries.
func TestRetryStopsWhenTheContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		err := Retry(ctx, func() error {
			calls++
			cancel()
			return errDeadlock
		})
		if !errors.Is(err, context.Canceled) || calls != 1 {
			t.Fatalf("cancelled before waiting: got %v after %d calls, want context.Canceled after 1", err, calls)
		}

		ctx, cancel = context.WithCancel(context.Background())
		calls = 0
		go func() {
			time.Sleep(10 * time.Millisecond) // inside the bubble: no real wait
			cancel()
		}()
		err = Retry(ctx, func() error { calls++; return errDeadlock })
		if !errors.Is(err, context.Canceled) || calls != 1 {
			t.Fatalf("cancelled while waiting: got %v after %d calls, want context.Canceled after 1", err, calls)
		}
	})
}

type execer struct {
	calls   int
	results []error
	created *bool
}

func (e *execer) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	e.calls++
	err := e.results[0]
	if len(e.results) > 1 {
		e.results = e.results[1:]
	}
	if err == nil {
		*e.created = true
	}
	return nil, err
}

// A create that loses with a deadlock is tried again and the object made.
func TestEnsureRetriesALostCreate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		created := false
		q := &execer{results: []error{errDeadlock, nil}, created: &created}
		err := Ensure(context.Background(), q, "t", "CREATE TABLE t (id INT)", func() (bool, error) { return created, nil })
		if err != nil || !created || q.calls != 2 {
			t.Fatalf("got %v, created %v after %d creates; want the table after 2", err, created, q.calls)
		}
	})
}

// When the other instance's object shows up during the wait, it is found,
// not created a second time.
func TestEnsureLooksAgainBeforeRetrying(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		created := false
		q := &execer{results: []error{errDeadlock}, created: &created}
		looks := 0
		err := Ensure(context.Background(), q, "t", "CREATE INDEX t ON x (y)", func() (bool, error) {
			looks++
			return looks > 1, nil // the winner committed during the backoff
		})
		if err != nil || q.calls != 1 {
			t.Fatalf("got %v after %d creates, want nil after 1", err, q.calls)
		}
	})
}

// A look that loses is tried again too.
func TestEnsureRetriesALostLook(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		created := false
		q := &execer{results: []error{nil}, created: &created}
		looks := 0
		err := Ensure(context.Background(), q, "t", "CREATE TABLE t (id INT)", func() (bool, error) {
			looks++
			if looks == 1 {
				return false, errDeadlock
			}
			return created, nil
		})
		if err != nil || !created {
			t.Fatalf("got %v, created %v; want the table", err, created)
		}
	})
}

// A refused create is not tried again; when the object is there after all,
// it is no error, and otherwise the create's error is returned.
func TestEnsureDoesNotRetryARefusedCreate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		created := false
		q := &execer{results: []error{errDenied}, created: &created}
		err := Ensure(context.Background(), q, "t", "CREATE TABLE t (id INT)", func() (bool, error) { return false, nil })
		if !errors.Is(err, errDenied) || q.calls != 1 {
			t.Fatalf("got %v after %d creates, want the refusal after 1", err, q.calls)
		}
		var look *LookError
		if errors.As(err, &look) {
			t.Error("a refused create was reported as a failed look")
		}

		looks := 0
		err = Ensure(context.Background(), &execer{results: []error{errors.New("Error 1050: Table 't' already exists")}, created: &created}, "t", "CREATE TABLE t (id INT)", func() (bool, error) {
			looks++
			return looks > 1, nil
		})
		if err != nil {
			t.Fatalf("a create that lost to an object made meanwhile: %v", err)
		}
	})
}

// A look that fails for good is reported as one.
func TestEnsureReportsAFailedLook(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		created := false
		gone := errors.New("connection refused")
		err := Ensure(context.Background(), &execer{results: []error{nil}, created: &created}, "t", "CREATE TABLE t (id INT)", func() (bool, error) { return false, gone })
		var look *LookError
		if !errors.As(err, &look) || !errors.Is(err, gone) {
			t.Fatalf("got %v, want a LookError wrapping the cause", err)
		}
	})
}

// The hook's error stands in for the statement's.
func TestEnsureCallsTheCreateHook(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		CreateHook = func(name string) error {
			calls++
			if calls == 1 {
				return errDeadlock
			}
			return nil
		}
		t.Cleanup(func() { CreateHook = nil })
		created := false
		q := &execer{results: []error{nil}, created: &created}
		if err := Ensure(context.Background(), q, "t", "CREATE TABLE t (id INT)", func() (bool, error) { return created, nil }); err != nil {
			t.Fatal(err)
		}
		if calls != 2 || q.calls != 1 {
			t.Fatalf("hook called %d times and the statement %d, want 2 and 1", calls, q.calls)
		}
	})
}
