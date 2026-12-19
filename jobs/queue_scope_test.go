package jobs

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Regression (#369): Retry and Discard belong to a single queue, so a job id
// from another queue (or a missing / non-failed job) must fail without
// modifying the row, on every supported SQL dialect including MySQL/MariaDB
// with clientFoundRows=true.
func TestSQLQueueRetryDiscardScopedToQueue(t *testing.T) {
	eachSQLQueueWithMariaDB(t, func(t *testing.T, def *SQLQueue) {
		ctx := context.Background()
		billing := NewSQLQueue(def.db, "billing", def.dialect)

		failOn := func(q *SQLQueue, jobType string) *Job {
			t.Helper()
			job := NewJob(jobType, q.Name(), nil)
			job.MaxAttempts = 1
			if err := q.Push(job); err != nil {
				t.Fatalf("push %s on %s: %v", jobType, q.Name(), err)
			}
			claimed, err := q.TryPop(ctx, "w")
			if err != nil {
				t.Fatalf("pop %s on %s: %v", jobType, q.Name(), err)
			}
			if err := q.Fail(ctx, claimed, errors.New("boom")); err != nil {
				t.Fatalf("fail %s on %s: %v", jobType, q.Name(), err)
			}
			return job
		}

		billingRetry := failOn(billing, "charge-retry")
		billingDiscard := failOn(billing, "charge-discard")

		pending := NewJob("keep-pending", def.Name(), nil)
		if err := def.Push(pending); err != nil {
			t.Fatalf("push pending: %v", err)
		}

		if err := def.Retry(ctx, billingRetry.ID); err == nil {
			t.Fatalf("default.Retry succeeded on billing job %s", billingRetry.ID)
		} else if !strings.Contains(err.Error(), "is not a failed job") {
			t.Errorf("default.Retry error = %q, want 'is not a failed job'", err)
		}
		if got := billing.CountByStatus(JobStatusFailed); got != 2 {
			t.Fatalf("billing failed count = %d after cross-queue Retry, want 2", got)
		}
		if got := billing.CountByStatus(JobStatusPending); got != 0 {
			t.Fatalf("billing pending count = %d after cross-queue Retry, want 0", got)
		}

		if err := def.Discard(ctx, billingDiscard.ID); err == nil {
			t.Fatalf("default.Discard succeeded on billing job %s", billingDiscard.ID)
		} else if !strings.Contains(err.Error(), "is not a failed job") {
			t.Errorf("default.Discard error = %q, want 'is not a failed job'", err)
		}
		if got := billing.CountByStatus(JobStatusFailed); got != 2 {
			t.Fatalf("billing failed count = %d after cross-queue Discard, want 2", got)
		}

		// Non-failed and missing ids on the same queue must also be rejected.
		if err := def.Retry(ctx, pending.ID); err == nil {
			t.Fatalf("default.Retry succeeded on pending job %s", pending.ID)
		}
		if err := def.Discard(ctx, pending.ID); err == nil {
			t.Fatalf("default.Discard succeeded on pending job %s", pending.ID)
		}
		if got := def.CountByStatus(JobStatusPending); got != 1 {
			t.Fatalf("default pending count = %d after rejected Retry/Discard, want 1", got)
		}
		if err := def.Discard(ctx, "no-such-job-id"); err == nil {
			t.Fatal("default.Discard succeeded on unknown job id")
		}

		// The owning queue can still retry and discard its own failed jobs.
		if err := billing.Retry(ctx, billingRetry.ID); err != nil {
			t.Fatalf("billing.Retry(%s): %v", billingRetry.ID, err)
		}
		if err := billing.Discard(ctx, billingDiscard.ID); err != nil {
			t.Fatalf("billing.Discard(%s): %v", billingDiscard.ID, err)
		}
		if err := billing.Discard(ctx, billingDiscard.ID); err == nil {
			t.Fatalf("second billing.Discard(%s) succeeded, want error", billingDiscard.ID)
		}
		if got := billing.CountByStatus(JobStatusFailed); got != 0 {
			t.Fatalf("billing failed count = %d after own Retry+Discard, want 0", got)
		}
		popped, err := billing.TryPop(ctx, "w")
		if err != nil {
			t.Fatalf("billing.TryPop after Retry: %v", err)
		}
		if popped.ID != billingRetry.ID {
			t.Fatalf("billing popped %s, want %s", popped.ID, billingRetry.ID)
		}
	})
}
