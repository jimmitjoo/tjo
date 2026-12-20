package auth

import (
	"context"
	"database/sql"
	"sync"
	"testing"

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
		// The race is PostgreSQL's; elsewhere a few rounds show the stores
		// still start together, without minutes of MySQL DDL.
		rounds := 5
		if d.Kind == testdb.KindPostgres {
			rounds = 30
		}
		for round := 0; round < rounds; round++ {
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

// On PostgreSQL the stores create a missing schema one instance at a time,
// under pglock.AuthSchema.
func TestStoresTakeTheSchemaLock(t *testing.T) {
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		if d.Kind != testdb.KindPostgres {
			t.Skip("only PostgreSQL migrations take the schema lock")
		}
		db := d.open(t, 0)
		testdb.SchemaLock(t, db, int64(pglock.AuthSchema), "tjo_reset_tokens", func(ctx context.Context) error {
			return migrateStores(ctx, db, d.dialect)
		})
	})
}
