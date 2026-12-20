package auth

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

var authTables = []string{"tjo_identities", "tjo_org_memberships", "tjo_org_invitations", "tjo_passkeys", "tjo_reset_tokens"}

// migrateStores is what an application using every SQL store runs on start.
func migrateStores(ctx context.Context, db *sql.DB, dialect Dialect) error {
	for _, m := range []interface{ Migrate(context.Context) error }{
		NewSQLResetStore(db, dialect),
		NewSQLIdentityStore(db, dialect),
		NewSQLPasskeyStore(db, dialect),
		NewSQLOrganizationStore(db, dialect),
	} {
		if err := m.Migrate(ctx); err != nil {
			return err
		}
	}
	return nil
}

func dropAuthTables(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, table := range authTables {
		if _, err := db.Exec("DROP TABLE IF EXISTS " + table); err != nil {
			t.Fatal(err)
		}
	}
}

// Several instances starting at once on a new database must all start: on
// PostgreSQL CREATE TABLE IF NOT EXISTS is not atomic, and the loser failed
// with 42710 (#486).
func TestStoresStartingTogetherOnANewDatabaseAllStart(t *testing.T) {
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		db := d.open(t, 0)
		for round := 0; round < 30; round++ {
			dropAuthTables(t, db)

			var wg sync.WaitGroup
			errs := make(chan error, 4)
			for i := 0; i < 4; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs <- migrateStores(context.Background(), db, d.dialect)
				}()
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				if err != nil {
					t.Fatalf("round %d: an instance failed to start: %v", round, err)
				}
			}
		}
	})
}

// On PostgreSQL an instance that finds a store's schema missing waits for
// the instance creating it, then starts on what that one made.
func TestStoresWaitForAnInstanceCreatingTheSchema(t *testing.T) {
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		if d.Kind != testdb.KindPostgres {
			t.Skip("only PostgreSQL migrations take the schema lock")
		}
		db := d.open(t, 0)

		other, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { other.Rollback() })
		if _, err := other.Exec(`SELECT pg_advisory_xact_lock($1)`, int64(pglock.AuthSchema)); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- migrateStores(ctx, db, d.dialect) }()

		// pg_locks shows a bigint advisory key as its two halves.
		key := uint64(pglock.AuthSchema)
		hi, lo := int64(key>>32), int64(uint32(key))
		for deadline := time.Now().Add(30 * time.Second); ; {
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
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("Migrate neither waited for the schema lock nor finished")
			}
		}

		var table sql.NullString
		if err := db.QueryRow(`SELECT to_regclass('tjo_reset_tokens')::text`).Scan(&table); err != nil {
			t.Fatal(err)
		}
		if table.Valid {
			t.Error("Migrate created tjo_reset_tokens while another instance held the schema lock")
		}

		// Cancelled while waiting, it says so, and leaves the lock free.
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
		if err := other.Commit(); err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if err := migrateStores(ctx, db, d.dialect); err != nil {
			t.Fatalf("the next instance could not start: %v", err)
		}
	})
}
