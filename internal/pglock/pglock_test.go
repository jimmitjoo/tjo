package pglock

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
)

// The derivation is pinned: a new binary that took another lock than the old
// one beside it during a deploy would race it again.
func TestKeyForIsStable(t *testing.T) {
	if got, want := KeyFor("tjo:schema:jobs"), Key(0x13e6b08cf4f6244d); got != want {
		t.Errorf("KeyFor changed: got %#x, want %#x", int64(got), int64(want))
	}
}

func TestKeysAreDistinct(t *testing.T) {
	if len(declared) < 10 {
		t.Fatalf("%d keys declared, want every package's", len(declared))
	}
	seen := map[Key]string{}
	for name, k := range declared {
		if other, ok := seen[k]; ok {
			t.Errorf("%s and %s are the same lock", name, other)
		}
		seen[k] = name
	}
}

// onPostgres runs fn on testdb's PostgreSQL, the only database with advisory
// locks.
func onPostgres(t *testing.T, fn func(t *testing.T, db *sql.DB)) {
	t.Helper()
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		if e.Kind != testdb.KindPostgres {
			t.Skip("advisory locks are PostgreSQL's")
		}
		db, err := sql.Open(e.Driver, e.DSN(t))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		fn(t, db)
	})
}

// A refused statement is rolled back alone: what came before it is
// committed, and the transaction goes on.
func TestARefusedStatementDoesNotAbortTheRest(t *testing.T) {
	onPostgres(t, func(t *testing.T, db *sql.DB) {
		ctx := context.Background()

		err := Do(ctx, db, KeyFor("tjo:test:savepoints"), func(q Querier) error {
			if _, err := q.ExecContext(ctx, `CREATE TABLE pglock_kept (id INT)`); err != nil {
				return err
			}
			if _, err := q.ExecContext(ctx, `CREATE TABLE pglock_kept (id INT)`); err == nil {
				return errors.New("creating the table twice succeeded")
			}
			var n int
			return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM pglock_kept`).Scan(&n)
		})
		if err != nil {
			t.Fatalf("the transaction did not survive a refused statement: %v", err)
		}
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pglock_kept`).Scan(&n); err != nil {
			t.Fatalf("the table created before the refused statement was not committed: %v", err)
		}
	})
}

// When fn fails, nothing it did is kept, and the lock is free again.
func TestAFailedRunCommitsNothingAndFreesTheLock(t *testing.T) {
	onPostgres(t, func(t *testing.T, db *sql.DB) {
		ctx := context.Background()
		key := KeyFor("tjo:test:failed")

		failed := errors.New("failed")
		err := Do(ctx, db, key, func(q Querier) error {
			if _, err := q.ExecContext(ctx, `CREATE TABLE pglock_dropped (id INT)`); err != nil {
				return err
			}
			return failed
		})
		if !errors.Is(err, failed) {
			t.Fatalf("got %v, want fn's error", err)
		}
		var found sql.NullString
		if err := db.QueryRow(`SELECT to_regclass('pglock_dropped')::text`).Scan(&found); err != nil {
			t.Fatal(err)
		}
		if found.Valid {
			t.Error("a failed run left its table behind")
		}
		var free bool
		if err := db.QueryRow(`SELECT pg_try_advisory_lock($1)`, int64(key)).Scan(&free); err != nil {
			t.Fatal(err)
		}
		if !free {
			t.Error("a failed run left the lock held")
		}
	})
}
