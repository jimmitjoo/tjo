package sqlerr

import (
	"context"
	"errors"
	"testing"
	"time"
)

func noWait(t *testing.T) {
	t.Helper()
	old := retryWait
	retryWait = func(int) time.Duration { return 0 }
	t.Cleanup(func() { retryWait = old })
}

var deadlock = errors.New("Error 1213 (40001): Deadlock found when trying to get lock; try restarting transaction")

// A statement that loses to another session's DDL is tried again, and the
// first success ends it.
func TestRetryRepeatsATransientError(t *testing.T) {
	noWait(t)
	calls := 0
	err := Retry(context.Background(), func() error {
		calls++
		if calls < 3 {
			return deadlock
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("got %v after %d calls, want nil after 3", err, calls)
	}
}

// It gives up after a bound, with the last error.
func TestRetryIsBounded(t *testing.T) {
	noWait(t)
	calls := 0
	err := Retry(context.Background(), func() error { calls++; return deadlock })
	if !errors.Is(err, deadlock) || calls != retryAttempts {
		t.Fatalf("got %v after %d calls, want the deadlock after %d", err, calls, retryAttempts)
	}
}

// Anything else, such as a role that may not create tables, fails at once.
func TestRetryDoesNotRepeatOtherErrors(t *testing.T) {
	noWait(t)
	denied := errors.New("ERROR: permission denied for schema public (SQLSTATE 42501)")
	calls := 0
	err := Retry(context.Background(), func() error { calls++; return denied })
	if !errors.Is(err, denied) || calls != 1 {
		t.Fatalf("got %v after %d calls, want the error after 1", err, calls)
	}
}

// A context that ends while waiting stops the retries.
func TestRetryStopsWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	err := Retry(ctx, func() error {
		calls++
		cancel()
		return deadlock
	})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("got %v after %d calls, want context.Canceled after 1", err, calls)
	}
}
