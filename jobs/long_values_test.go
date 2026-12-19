package jobs

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"strings"
	"testing"
)

// eachSQLMode runs fn on every database, and on MySQL and MariaDB a second
// time with sql_mode empty, where a value too long for its column is cut off
// with a warning instead of refused.
func eachSQLMode(t *testing.T, fn func(t *testing.T, q *SQLQueue)) {
	eachSQLQueueWithMariaDB(t, func(t *testing.T, q *SQLQueue) {
		t.Run("strict", func(t *testing.T) { fn(t, q) })
		if q.dialect != DialectMySQL {
			return
		}
		t.Run("nonstrict", func(t *testing.T) {
			db, err := sql.Open("mysql", dsnOf(t, q.db)+"&sql_mode=%27%27")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			fn(t, NewSQLQueue(db, q.name, q.dialect))
		})
	})
}

// A value is stored whole or refused, never cut off (#352). On MySQL the
// payload and result columns were TEXT, 65,535 bytes, and Notify's INSERT
// IGNORE turned "data too long" into a warning even in strict mode.
func TestLargeValuesAreStoredWhole(t *testing.T) {
	big := strings.Repeat("x", 70_000)

	eachSQLMode(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		ws := NewWorkflows(q.db, q.dialect)
		if err := ws.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		t.Run("job payload", func(t *testing.T) {
			job := NewJob("render", q.name, map[string]interface{}{"doc": big})
			if err := q.Push(job); err != nil {
				t.Fatalf("Push with a %d-byte payload: %v", len(big), err)
			}
			got, err := q.TryPop(ctx, "w")
			if err != nil {
				t.Fatal(err)
			}
			if doc, _ := got.GetPayloadString("doc"); len(doc) != len(big) {
				t.Errorf("the payload came back with %d bytes, want %d", len(doc), len(big))
			}
		})

		t.Run("event payload", func(t *testing.T) {
			if err := ws.Notify(ctx, t.Name(), "document", big); err != nil {
				t.Fatalf("Notify with a %d-byte payload: %v", len(big), err)
			}
			got, err := WaitForEvent[string](ctx, ws.ForJob(t.Name()), "document")
			if err != nil {
				t.Fatalf("Notify returned nil and the event cannot be read back: %v", err)
			}
			if len(got) != len(big) {
				t.Errorf("the event came back with %d bytes, want %d", len(got), len(big))
			}
		})

		t.Run("step result", func(t *testing.T) {
			wf := ws.ForJob(t.Name())
			calls := 0
			for replay := range 3 {
				got, err := Step(ctx, wf, "render", func(context.Context) (string, error) {
					calls++
					return big, nil
				})
				if err != nil {
					t.Fatalf("replay %d: %v", replay, err)
				}
				if len(got) != len(big) {
					t.Fatalf("replay %d returned %d bytes, want %d", replay, len(got), len(big))
				}
			}
			if calls != 1 {
				t.Errorf("the step ran %d times over 3 replays, want once", calls)
			}
		})

		// A batch stores its callback jobs whole, payload included.
		t.Run("batch callback job", func(t *testing.T) {
			batches := NewBatches(q.db, q.dialect, q)
			if err := batches.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := batches.New("big-then").
				Add(NewJob("step", q.name, nil)).
				ThenJob(NewJob("render", q.name, map[string]interface{}{"doc": big})).
				Dispatch(ctx); err != nil {
				t.Fatalf("Dispatch with a %d-byte callback payload: %v", len(big), err)
			}
			step, err := q.TryPop(ctx, "w")
			if err != nil {
				t.Fatal(err)
			}
			if err := q.Complete(ctx, step); err != nil {
				t.Fatal(err)
			}
			then, err := q.TryPop(ctx, "w")
			if err != nil {
				t.Fatalf("the callback job was not enqueued: %v", err)
			}
			if doc, _ := then.GetPayloadString("doc"); len(doc) != len(big) {
				t.Errorf("the callback job came back with %d bytes, want %d", len(doc), len(big))
			}
		})
	})
}

// A step or an event is found again by the name it was given, however long
// (#352). On MySQL the name column is VARCHAR(191): Notify's INSERT IGNORE cut
// a longer name off, so the workflow waiting on the whole name waited for
// ever, and a step's checkpoint was refused or cut off, so the step ran again
// on every replay.
func TestLongNamesAreFoundAgain(t *testing.T) {
	long := "approved:" + strings.Repeat("k", 200)

	eachSQLMode(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		ws := NewWorkflows(q.db, q.dialect)
		if err := ws.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		t.Run("event name", func(t *testing.T) {
			if err := ws.Notify(ctx, t.Name(), long, "yes"); err != nil {
				t.Fatalf("Notify with a %d-byte name: %v", len(long), err)
			}
			got, err := WaitForEvent[string](ctx, ws.ForJob(t.Name()), long)
			if _, parked := IsParked(err); parked {
				t.Fatalf("the workflow waiting on the %d-byte name does not see the event", len(long))
			}
			if err != nil || got != "yes" {
				t.Fatalf("WaitForEvent = %q, %v", got, err)
			}
		})

		t.Run("step name", func(t *testing.T) {
			wf := ws.ForJob(t.Name())
			calls := 0
			for replay := range 3 {
				if _, err := Step(ctx, wf, long, func(context.Context) (int, error) {
					calls++
					return 1, nil
				}); err != nil {
					t.Fatalf("replay %d: %v", replay, err)
				}
			}
			if calls != 1 {
				t.Errorf("the step with a %d-byte name ran %d times over 3 replays, want once", len(long), calls)
			}
		})

		t.Run("names that share their first 191 bytes", func(t *testing.T) {
			if err := ws.Notify(ctx, t.Name(), long+"-a", "a"); err != nil {
				t.Fatal(err)
			}
			if err := ws.Notify(ctx, t.Name(), long+"-b", "b"); err != nil {
				t.Fatal(err)
			}
			got, err := WaitForEvent[string](ctx, ws.ForJob(t.Name()), long+"-b")
			if err != nil || got != "b" {
				t.Errorf("WaitForEvent(…-b) = %q, %v; want the event sent under that name", got, err)
			}
		})
	})
}

// A key longer than a MySQL key column is stored as its SHA-256. A key that
// is itself written as such a hash must then not become the long one: the
// short key "sha256:<hex of the long key>" and the long key are two keys.
func TestAKeyThatLooksLikeAHashIsNotTheLongKey(t *testing.T) {
	long := "report:" + strings.Repeat("r", 200)
	sum := sha256.Sum256([]byte(long))
	lookalike := "sha256:" + hex.EncodeToString(sum[:])

	eachSQLQueueWithMariaDB(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()

		t.Run("unique keys", func(t *testing.T) {
			a := NewJob("sync", q.name, nil).WithUniqueKey(long)
			b := NewJob("sync", q.name, nil).WithUniqueKey(lookalike)
			if err := q.Push(a); err != nil {
				t.Fatal(err)
			}
			if err := q.Push(b); err != nil {
				t.Fatal(err)
			}
			if b.Deduplicated {
				t.Errorf("unique key %q was deduplicated against a %d-byte key", lookalike, len(long))
			}
		})

		t.Run("step names", func(t *testing.T) {
			ws := NewWorkflows(q.db, q.dialect)
			if err := ws.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			wf := ws.ForJob(t.Name())
			var ran []string
			for _, name := range []string{long, lookalike} {
				if _, err := Step(ctx, wf, name, func(context.Context) (string, error) {
					ran = append(ran, name)
					return name, nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if len(ran) != 2 {
				t.Errorf("%d of 2 steps ran: the step named %q got the checkpoint of the long one", len(ran), lookalike)
			}
		})
	})
}
