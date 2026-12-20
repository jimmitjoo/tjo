package payments_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/internal/sqlkeys/sqlkeystest"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/payments"
)

// On MySQL and MariaDB the payment ids and idempotency keys are exact, and
// tables made before #444, in utf8mb4_bin, get the ALTER that converts them
// logged, with every DEFAULT and NULL kept.
func TestMigrateSaysHowToConvertOldPaymentTables(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		if e.Kind != testdb.KindMySQL {
			t.Skip("collations are a MySQL and MariaDB matter")
		}
		dsn := e.DSN(t)
		open := func(dsn string) *sql.DB {
			db, err := sql.Open("mysql", dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			return db
		}
		db, rows := open(dsn), open(testdb.MySQLRowsOnly(t, dsn))
		ctx := context.Background()
		migrate := func(db *sql.DB) func() error {
			return func() error {
				m, err := payments.NewManager(db, jobs.DialectMySQL)
				if err != nil {
					return err
				}
				return m.Migrate(ctx)
			}
		}
		k := func(name string, size int) sqlkeys.Column { return sqlkeys.Column{Name: name, Size: size} }
		d := func(name string) sqlkeys.Column { return sqlkeys.Column{Name: name, Size: 191, Default: "''"} }
		sqlkeystest.CheckOldTables(t, db, migrate(db), migrate(rows),
			sqlkeys.Table{Name: "tjo_payment_intents", Columns: []sqlkeys.Column{
				k("id", 191), k("provider", 64), k("provider_id", 191), d("provider_reference"),
				k("idempotency_key", 191), d("customer_id"), d("reference"), d("method_id")}},
			sqlkeys.Table{Name: "tjo_payment_refunds", Columns: []sqlkeys.Column{
				k("id", 191), k("intent_id", 191), k("provider", 64),
				{Name: "provider_refund_id", Size: 191, Null: true}, k("idempotency_key", 191)}},
			sqlkeys.Table{Name: "tjo_payment_methods", Columns: []sqlkeys.Column{
				k("id", 191), k("provider", 64), k("provider_method_id", 191), k("customer_id", 191)}})
	})
}
