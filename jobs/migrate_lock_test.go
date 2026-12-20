package jobs

import (
	"context"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

// On PostgreSQL an instance that finds the schema missing waits for the one
// creating it, and then starts on what that one made, instead of racing it to
// CREATE TABLE IF NOT EXISTS and failing with 42710 (#486).
func TestMigrateTakesTheSchemaLock(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		if q.dialect != DialectPostgres {
			t.Skip("only PostgreSQL migrations take the schema lock")
		}
		t.Cleanup(func() { dropSchema(t, q.db) })
		dropSchema(t, q.db)

		testdb.SchemaLock(t, q.db, int64(pglock.JobsSchema), "tjo_jobs", func(ctx context.Context) error {
			return migrateAllCtx(ctx, q.db, q.dialect)
		})
		if !hasClaimIndex(t, q) {
			t.Error("Migrate started without the claim index")
		}
	})
}

// A role that may not change the schema starts on a complete schema while
// another instance holds the lock: it takes none.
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

		other, err := q.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer other.Rollback()
		if _, err := other.Exec(`SELECT pg_advisory_xact_lock($1)`, int64(pglock.JobsSchema)); err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if err := migrateAllCtx(ctx, app, q.dialect); err != nil {
			t.Fatalf("a start on a complete schema waited for the lock or failed: %v", err)
		}
	})
}
