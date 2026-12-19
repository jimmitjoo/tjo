package jobs

import (
	"context"
	"errors"
	"testing"
)

// A panic after the handler, in ProcessJob's own bookkeeping or in an event
// listener, was recovered nowhere: it killed the process, left the row
// claimed, and the next instance to claim it crashed the same way (#350).
// It is that job's failure now, and the worker goes on to the next one.
func TestAPanicAfterTheHandlerFailsTheJobNotTheWorker(t *testing.T) {
	q := sqliteQueue(t)
	proc := NewJobProcessor(DefaultRetryConfig())
	proc.RegisterHandlerFunc("boom", func(context.Context, *Job) error { return errors.New("downstream 503") })
	proc.RegisterHandlerFunc("ok", func(context.Context, *Job) error { return nil })
	proc.AddEventListener(EventListenerFunc(func(e *JobEvent) {
		if e.Type == EventJobRetrying {
			panic("a listener with a bug")
		}
	}))

	failing := NewJob("boom", "default", nil).WithMaxAttempts(5)
	if err := q.Push(failing); err != nil {
		t.Fatal(err)
	}
	w := NewWorker("panic-test", q, proc)

	var panicked any
	func() {
		defer func() { panicked = recover() }()
		w.processNextJob()
	}()
	if panicked != nil {
		t.Fatalf("the worker panicked: %v", panicked)
	}
	if status, attempts, _ := jobRow(t, q, failing.ID); status != "pending" || attempts != 1 {
		t.Fatalf("the job is %s after %d attempts, want pending (a retry) after 1", status, attempts)
	}

	next := NewJob("ok", "default", nil)
	if err := q.Push(next); err != nil {
		t.Fatal(err)
	}
	// The failed job is not due yet, so the next claim is this one.
	w.processNextJob()
	if status, _, _ := jobRow(t, q, next.ID); status != "completed" {
		t.Fatalf("the next job is %s, want completed", status)
	}
}
