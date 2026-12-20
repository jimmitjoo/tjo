package flags_test

import (
	"context"
	"testing"

	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
)

// On PostgreSQL a missing schema is created one instance at a time, under
// the package's advisory lock, so instances starting together on a new
// database all start (#486).
func TestMigrateTakesTheSchemaLock(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		if e.Kind != testdb.KindPostgres {
			t.Skip("only PostgreSQL migrations take the schema lock")
		}
		db := e.Open(t)
		testdb.SchemaLock(t, db, int64(pglock.FlagsSchema), "tjo_flags", func(ctx context.Context) error {
			return newSet(t, db, jobs.DialectPostgres).Migrate(ctx)
		})
	})
}

// An instance whose create loses to another instance's DDL tries again and
// starts (#508), and a second Migrate changes nothing.
func TestMigrateRetriesACreateThatLostToAnotherInstance(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		tried := testdb.FailCreate(t, "tjo_flags", testdb.ErrDeadlock, 1)
		s := newSet(t, db, dialects[e.Kind])
		if err := s.Migrate(context.Background()); err != nil {
			t.Fatalf("a create that lost once kept the instance from starting: %v", err)
		}
		if got := tried(); got != 2 {
			t.Errorf("tjo_flags was created %d times, want the lost try and one more", got)
		}
		if err := s.Migrate(context.Background()); err != nil {
			t.Errorf("a second Migrate: %v", err)
		}
	})
}
