package payments_test

import (
	"context"
	"testing"

	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/payments"
)

// On PostgreSQL a missing schema is created one instance at a time, under the
// package's advisory lock, so instances starting together on a new database
// all start (#486).
func TestMigrateTakesTheSchemaLock(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		if e.Kind != testdb.KindPostgres {
			t.Skip("only PostgreSQL migrations take the schema lock")
		}
		db := e.Open(t)
		testdb.SchemaLock(t, db, int64(pglock.PaymentsSchema), "tjo_payment_intents", func(ctx context.Context) error {
			m, err := payments.NewManager(db, jobs.DialectPostgres)
			if err != nil {
				return err
			}
			return m.Migrate(ctx)
		})
	})
}
