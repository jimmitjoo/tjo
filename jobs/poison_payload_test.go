package jobs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

func corruptPayload(t *testing.T, q *SQLQueue, id, raw string) {
	t.Helper()
	if _, err := q.db.ExecContext(context.Background(), q.rebind(
		`UPDATE tjo_jobs SET payload = ? WHERE id = ?`), raw, id); err != nil {
		t.Fatalf("corrupt payload of %s: %v", id, err)
	}
}

// #364: a row whose payload cannot be decoded as a JSON object must be marked
// failed with the decode error in last_error instead of blocking every job
// behind it on the queue.
func TestUndecodablePayloadIsMarkedFailedAndDoesNotBlockQueue(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()

		t.Run("array and truncated JSON ahead of a valid job", func(t *testing.T) {
			badArray := NewJob("import", q.name, nil).WithPriority(PriorityHigh)
			badTrunc := NewJob("import", q.name, nil).WithPriority(PriorityHigh)
			if err := q.Push(badArray); err != nil {
				t.Fatal(err)
			}
			if err := q.Push(badTrunc); err != nil {
				t.Fatal(err)
			}
			corruptPayload(t, q, badArray.ID, `["not","an","object"]`)
			corruptPayload(t, q, badTrunc.ID, `{"rows":"cut-short`)

			good := NewJob("welcome-mail", q.name, map[string]any{"to": "ada@example.com"})
			if err := q.Push(good); err != nil {
				t.Fatal(err)
			}

			got, err := q.TryPop(ctx, "w1")
			if err != nil {
				t.Fatalf("TryPop returned error instead of failing poison rows and returning good job: %v", err)
			}
			if got.ID != good.ID {
				t.Fatalf("TryPop returned job %s, want %s", got.ID, good.ID)
			}
			if err := q.Complete(ctx, got); err != nil {
				t.Fatal(err)
			}

			for _, id := range []string{badArray.ID, badTrunc.ID} {
				var status string
				var attempts int
				var lastError, uniqueKey, lockedBy sql.NullString
				if err := q.db.QueryRowContext(ctx, q.rebind(
					`SELECT status, attempts, last_error, unique_key, locked_by FROM tjo_jobs WHERE id = ?`), id).
					Scan(&status, &attempts, &lastError, &uniqueKey, &lockedBy); err != nil {
					t.Fatal(err)
				}
				if status != string(JobStatusFailed) {
					t.Errorf("bad job %s status = %q, want %q", id, status, JobStatusFailed)
				}
				if attempts != 1 {
					t.Errorf("bad job %s attempts = %d, want 1", id, attempts)
				}
				if !lastError.Valid || lastError.String == "" {
					t.Errorf("bad job %s last_error = %+v, want non-empty decode error", id, lastError)
				}
				if uniqueKey.Valid {
					t.Errorf("bad job %s unique_key = %q, want NULL", id, uniqueKey.String)
				}
				if lockedBy.Valid {
					t.Errorf("bad job %s locked_by = %q, want NULL", id, lockedBy.String)
				}
			}
		})

		t.Run("queue with only a poison row returns ErrNoJob", func(t *testing.T) {
			bad := NewJob("only-bad", q.name, nil)
			if err := q.Push(bad); err != nil {
				t.Fatal(err)
			}
			corruptPayload(t, q, bad.ID, `12345`)

			got, err := q.TryPop(ctx, "w1")
			if !errors.Is(err, ErrNoJob) || got != nil {
				t.Fatalf("TryPop = (%v, %v), want (nil, ErrNoJob)", got, err)
			}
			var status string
			if err := q.db.QueryRowContext(ctx, q.rebind(`SELECT status FROM tjo_jobs WHERE id = ?`), bad.ID).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if status != string(JobStatusFailed) {
				t.Errorf("bad job status = %q, want %q", status, JobStatusFailed)
			}
		})

		t.Run("unique key is freed after poison row fails", func(t *testing.T) {
			bad := NewJob("sync", q.name, nil).WithUniqueKey("sync:acct-1")
			if err := q.Push(bad); err != nil {
				t.Fatal(err)
			}
			corruptPayload(t, q, bad.ID, `["bad"]`)

			if _, err := q.TryPop(ctx, "w1"); !errors.Is(err, ErrNoJob) {
				t.Fatalf("TryPop = %v, want ErrNoJob", err)
			}

			replacement := NewJob("sync", q.name, map[string]any{"ok": true}).WithUniqueKey("sync:acct-1")
			if err := q.Push(replacement); err != nil {
				t.Fatalf("Push with freed unique key failed: %v", err)
			}
			got, err := q.TryPop(ctx, "w1")
			if err != nil {
				t.Fatalf("TryPop replacement: %v", err)
			}
			if got.ID != replacement.ID {
				t.Fatalf("got job %s, want %s", got.ID, replacement.ID)
			}
			if err := q.Complete(ctx, got); err != nil {
				t.Fatal(err)
			}
		})

		t.Run("raw payload secrets do not leak into last_error or logs", func(t *testing.T) {
			var logBuf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			const secret = "super-secret-payload-value-999"
			bad := NewJob("secret-job", q.name, nil)
			if err := q.Push(bad); err != nil {
				t.Fatal(err)
			}
			// Array payload causes UnmarshalTypeError; truncated JSON causes unexpected EOF.
			corruptPayload(t, q, bad.ID, `["`+secret+`"]`)

			if _, err := q.TryPop(ctx, "w1"); !errors.Is(err, ErrNoJob) {
				t.Fatalf("TryPop = %v, want ErrNoJob", err)
			}

			var lastError string
			if err := q.db.QueryRowContext(ctx, q.rebind(`SELECT last_error FROM tjo_jobs WHERE id = ?`), bad.ID).Scan(&lastError); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(lastError, secret) {
				t.Errorf("last_error leaked payload secret: %q", lastError)
			}
			if strings.Contains(logBuf.String(), secret) {
				t.Errorf("slog output leaked payload secret: %q", logBuf.String())
			}
			if !strings.Contains(logBuf.String(), "undecodable payload, marked failed") {
				t.Errorf("expected poison payload log entry, got %q", logBuf.String())
			}
		})

		t.Run("Peek remains read-only on a poison row", func(t *testing.T) {
			bad := NewJob("peek-bad", q.name, nil)
			if err := q.Push(bad); err != nil {
				t.Fatal(err)
			}
			corruptPayload(t, q, bad.ID, `[]`)

			if _, err := q.Peek(); err == nil {
				t.Fatal("Peek succeeded on corrupt payload, want decode error")
			}
			var status string
			if err := q.db.QueryRowContext(ctx, q.rebind(`SELECT status FROM tjo_jobs WHERE id = ?`), bad.ID).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if status != string(JobStatusPending) {
				t.Errorf("Peek mutated status to %q, want %q", status, JobStatusPending)
			}
			// Clean up via TryPop so later subtests see an empty queue.
			if _, err := q.TryPop(ctx, "w1"); !errors.Is(err, ErrNoJob) {
				t.Fatalf("cleanup TryPop = %v, want ErrNoJob", err)
			}
		})

		t.Run("poison row inside a batch settles the batch", func(t *testing.T) {
			batches := NewBatches(q.db, q.dialect, q)
			if err := batches.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			q.SetBatches(batches)
			t.Cleanup(func() { q.SetBatches(nil) })

			var caught bool
			b, err := batches.New("poison-batch").
				Add(
					NewJob("step", q.name, map[string]any{"i": 1}),
					NewJob("step", q.name, map[string]any{"i": 2}),
				).
				Catch(func(_ context.Context, _ *Batch, _ error) error {
					caught = true
					return nil
				}).
				Dispatch(ctx)
			if err != nil {
				t.Fatal(err)
			}

			// Corrupt the first batch job's payload.
			var firstID string
			if err := q.db.QueryRowContext(ctx, q.rebind(
				`SELECT id FROM tjo_jobs WHERE batch_id = ? ORDER BY created_at ASC LIMIT 1`), b.ID).Scan(&firstID); err != nil {
				t.Fatal(err)
			}
			corruptPayload(t, q, firstID, `["bad-batch-item"]`)

			// TryPop fails the poison batch job and returns the second valid one.
			good, err := q.TryPop(ctx, "w1")
			if err != nil {
				t.Fatalf("TryPop batch: %v", err)
			}
			if good.ID == firstID {
				t.Fatal("TryPop returned the corrupted batch job")
			}
			if err := q.Complete(ctx, good); err != nil {
				t.Fatal(err)
			}

			gotBatch, err := batches.Find(ctx, b.ID)
			if err != nil {
				t.Fatal(err)
			}
			if gotBatch.PendingJobs != 0 || gotBatch.FailedJobs != 1 || gotBatch.FinishedAt == nil {
				t.Fatalf("batch not settled cleanly after poison job: %+v", gotBatch)
			}
			if !caught {
				t.Error("batch Catch callback did not run for poison payload failure")
			}
		})

		t.Run("drain cap yields ErrNoJob after maxPoisonPerPop rows", func(t *testing.T) {
			var logBuf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			const extra = 5
			totalPoison := maxPoisonPerPop + extra
			tx, err := q.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			for range totalPoison {
				j := NewJob("flood", q.name, nil).WithPriority(PriorityHigh)
				if err := q.PushTx(ctx, tx, j); err != nil {
					_ = tx.Rollback()
					t.Fatal(err)
				}
			}
			if _, err := tx.ExecContext(ctx, q.rebind(`UPDATE tjo_jobs SET payload = ? WHERE type = ?`), `[]`, "flood"); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			good := NewJob("survivor", q.name, map[string]any{"ok": true}).WithPriority(PriorityLow)
			if err := q.Push(good); err != nil {
				t.Fatal(err)
			}

			// First TryPop hits the cap (100), logs, and yields ErrNoJob.
			got, err := q.TryPop(ctx, "w1")
			if !errors.Is(err, ErrNoJob) || got != nil {
				t.Fatalf("first TryPop = (%v, %v), want (nil, ErrNoJob) at drain cap", got, err)
			}
			if !strings.Contains(logBuf.String(), "hit poison-payload limit in TryPop") {
				t.Errorf("expected drain-cap log message, got %q", logBuf.String())
			}

			// Second TryPop drains the remaining 5 poison rows and returns the survivor.
			got, err = q.TryPop(ctx, "w1")
			if err != nil {
				t.Fatalf("second TryPop: %v", err)
			}
			if got.ID != good.ID {
				t.Fatalf("second TryPop returned %s, want %s", got.ID, good.ID)
			}
			if err := q.Complete(ctx, got); err != nil {
				t.Fatal(err)
			}
		})

		t.Run("concurrent workers racing on poison and valid job", func(t *testing.T) {
			bad := NewJob("race-bad", q.name, nil).WithPriority(PriorityHigh)
			good := NewJob("race-good", q.name, map[string]any{"ok": true}).WithPriority(PriorityNormal)
			if err := q.Push(bad); err != nil {
				t.Fatal(err)
			}
			corruptPayload(t, q, bad.ID, `[]`)
			if err := q.Push(good); err != nil {
				t.Fatal(err)
			}

			start := make(chan struct{})
			type outcome struct {
				job *Job
				err error
			}
			results := make([]outcome, 2)
			var wg sync.WaitGroup
			for i := range 2 {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					j, err := q.TryPop(ctx, "worker")
					results[idx] = outcome{j, err}
				}(i)
			}
			close(start)
			wg.Wait()

			var popped []*Job
			for _, r := range results {
				if r.err == nil && r.job != nil {
					popped = append(popped, r.job)
				} else if !errors.Is(r.err, ErrNoJob) {
					t.Fatalf("unexpected worker error: %v", r.err)
				}
			}
			if len(popped) != 1 || popped[0].ID != good.ID {
				t.Fatalf("popped = %+v, want exactly [%s]", popped, good.ID)
			}
			if err := q.Complete(ctx, popped[0]); err != nil {
				t.Fatal(err)
			}
			var status string
			if err := q.db.QueryRowContext(ctx, q.rebind(`SELECT status FROM tjo_jobs WHERE id = ?`), bad.ID).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if status != string(JobStatusFailed) {
				t.Errorf("bad job status = %q, want %q", status, JobStatusFailed)
			}
		})
	})
}
