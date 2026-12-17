package jobs

import (
	"context"
	"errors"
	"testing"
)

// TestWorkflowOnAQueueThatCannotParkIsRefused covers issue #98. A workflow on
// MemoryQueue was lost at its first Sleep, because Pop had removed the job and
// there was no row to reschedule; the worker could only log that afterwards.
// Enqueue now refuses it up front.
func TestWorkflowOnAQueueThatCannotParkIsRefused(t *testing.T) {
	manager := NewJobManager(nil)

	if err := manager.RegisterWorkflow("onboard", func(ctx context.Context, job *Job) error { return nil }); err != nil {
		t.Fatal(err)
	}

	err := manager.Enqueue(NewJob("onboard", "", nil))
	if !errors.Is(err, ErrCannotPark) {
		t.Fatalf("Enqueue = %v, want ErrCannotPark", err)
	}

	// An ordinary job on the same queue is fine.
	if err := manager.Enqueue(NewJob("plain", "", nil)); err != nil {
		t.Fatalf("Enqueue of an ordinary job: %v", err)
	}
}
