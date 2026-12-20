package jobs

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/internal/pglock"
)

// holdSchemaLock is another instance in the middle of creating the schema:
// it holds key until the test commits or rolls back the transaction.
func holdSchemaLock(t *testing.T, db *sql.DB, key pglock.Key) *sql.Tx {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback() })
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock($1)`, int64(key)); err != nil {
		t.Fatal(err)
	}
	return tx
}

// waitForLockWaiter returns once a session waits for key, and fails the test
// when done reports first: the migration did not wait for the instance
// holding the lock.
func waitForLockWaiter(t *testing.T, db *sql.DB, key pglock.Key, done <-chan error) {
	t.Helper()
	// pg_locks shows a bigint advisory key as its two halves.
	hi, lo := int64(uint64(key)>>32), int64(uint32(uint64(key)))
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("Migrate finished without waiting for the instance creating the schema (error: %v)", err)
		default:
		}
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pg_locks
			WHERE locktype = 'advisory' AND NOT granted
			  AND classid::bigint = $1 AND objid::bigint = $2 AND objsubid = 1`, hi, lo).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
	}
	t.Fatal("Migrate neither waited for the schema lock nor finished")
}

func tableExists(t *testing.T, db *sql.DB, table string) bool {
	t.Helper()
	found, err := schemaHas(context.Background(), db, DialectPostgres, schemaObject{name: table})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// On PostgreSQL an instance that finds the schema missing waits for the one
// creating it, and then starts on what that one made, instead of racing it to
// CREATE TABLE IF NOT EXISTS and failing with 42710 (#486).
func TestMigrateWaitsForAnInstanceCreatingTheSchema(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		if q.dialect != DialectPostgres {
			t.Skip("CREATE TABLE IF NOT EXISTS races on PostgreSQL only")
		}
		t.Cleanup(func() { dropSchema(t, q.db) })
		dropSchema(t, q.db)

		other := holdSchemaLock(t, q.db, pglock.JobsSchema)
		done := make(chan error, 1)
		go func() { done <- migrateAll(q.db, q.dialect) }()
		waitForLockWaiter(t, q.db, pglock.JobsSchema, done)

		if tableExists(t, q.db, "tjo_jobs") {
			t.Error("Migrate created tjo_jobs while another instance held the schema lock")
		}
		if err := other.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("the waiting instance did not start: %v", err)
		}
		if !hasClaimIndex(t, q) {
			t.Error("the waiting instance started without the claim index")
		}
	})
}

// An instance that stops waiting, because its start is cancelled or times
// out, returns the context's error and leaves the lock free for the next.
func TestMigrateStopsWaitingWhenItsContextEnds(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		if q.dialect != DialectPostgres {
			t.Skip("only PostgreSQL migrations take the schema lock")
		}
		t.Cleanup(func() { dropSchema(t, q.db) })
		dropSchema(t, q.db)

		other := holdSchemaLock(t, q.db, pglock.JobsSchema)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- NewSQLQueue(q.db, "default", q.dialect).Migrate(ctx) }()
		waitForLockWaiter(t, q.db, pglock.JobsSchema, done)

		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
		if err := other.Rollback(); err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if err := migrateAllCtx(ctx, q.db, q.dialect); err != nil {
			t.Fatalf("the next instance could not start after a cancelled one: %v", err)
		}
	})
}

// A start on a complete schema takes no lock, so it does not wait behind
// another instance's migration, and a role that may not change the schema
// starts as before.
func TestMigrateOnACompleteSchemaTakesNoLock(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		if q.dialect != DialectPostgres {
			t.Skip("only PostgreSQL migrations take the schema lock")
		}
		t.Cleanup(func() { dropSchema(t, q.db) })
		if err := migrateAll(q.db, q.dialect); err != nil {
			t.Fatal(err)
		}
		app := asRowsOnlyRole(t, q)

		holdSchemaLock(t, q.db, pglock.JobsSchema)
		ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if err := migrateAllCtx(ctx, app, q.dialect); err != nil {
			t.Fatalf("a start on a complete schema waited for the lock or failed: %v", err)
		}
	})
}
