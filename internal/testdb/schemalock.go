package testdb

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// SchemaLock checks, on PostgreSQL, that migrate creates a missing schema
// under the advisory lock key, as package pglock does (#486). db must not
// have the schema yet; table is one of the tables migrate creates. It checks
// that migrate:
//
//   - waits for another session holding key, and creates nothing meanwhile;
//   - stops waiting when its context ends, with context.Canceled, and leaves
//     the lock free;
//   - starts once the other session commits;
//   - on the complete schema it made, does not take the lock at all.
func SchemaLock(t *testing.T, db *sql.DB, key int64, table string, migrate func(context.Context) error) {
	t.Helper()

	other := holdLock(t, db, key)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- migrate(ctx) }()
	waitForLockWaiter(t, db, key, done)
	var found sql.NullString
	if err := db.QueryRow(`SELECT to_regclass($1)::text`, table).Scan(&found); err != nil {
		t.Fatal(err)
	}
	if found.Valid {
		t.Errorf("Migrate created %s while another instance held the schema lock", table)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled while waiting for the schema lock: got %v, want context.Canceled", err)
	}
	if err := other.Rollback(); err != nil {
		t.Fatal(err)
	}

	other = holdLock(t, db, key)
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	go func() { done <- migrate(ctx) }()
	waitForLockWaiter(t, db, key, done)
	if err := other.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("Migrate did not start once the other instance was done: %v", err)
	}

	holdLock(t, db, key)
	if err := migrate(ctx); err != nil {
		t.Fatalf("Migrate on a complete schema waited for the lock or failed: %v", err)
	}
}

// holdLock is another instance in the middle of creating the schema: it
// holds key until the caller commits or rolls back.
func holdLock(t *testing.T, db *sql.DB, key int64) *sql.Tx {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback() })
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock($1)`, key); err != nil {
		t.Fatal(err)
	}
	return tx
}

// waitForLockWaiter returns once a session waits for key, and fails the test
// when done reports first: migrate did not wait for the lock.
func waitForLockWaiter(t *testing.T, db *sql.DB, key int64, done <-chan error) {
	t.Helper()
	// pg_locks shows a bigint advisory key as its two halves.
	hi, lo := int64(uint64(key)>>32), int64(uint32(uint64(key)))
	deadline := time.Now().Add(30 * time.Second)
	for {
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
		if time.Now().After(deadline) {
			t.Fatal("Migrate neither waited for the schema lock nor finished")
		}
	}
}
