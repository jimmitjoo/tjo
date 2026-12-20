package webhook_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/internal/sqlkeys/sqlkeystest"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/webhook"
)

// On MySQL and MariaDB the webhook key columns are exact, and tables made
// before #444, in utf8mb4_bin, get the ALTER that converts them logged.
func TestMigrateSaysHowToConvertOldWebhookTables(t *testing.T) {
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
		db := open(dsn)
		rows := open(testdb.MySQLRowsOnly(t, dsn))
		jm := jobs.NewJobManager(jobs.DefaultManagerConfig())
		ctx := context.Background()
		migrate := func(db *sql.DB) func() error {
			return func() error {
				in, err := webhook.NewInbound(db, jobs.DialectMySQL, jm)
				if err != nil {
					return err
				}
				if err := in.Migrate(ctx); err != nil {
					return err
				}
				out, err := webhook.NewOutbound(db, jobs.DialectMySQL, jm)
				if err != nil {
					return err
				}
				return out.Migrate(ctx)
			}
		}
		key := func(name string) sqlkeys.Column { return sqlkeys.Column{Name: name, Size: 191} }
		sqlkeystest.CheckOldTables(t, db, migrate(db), migrate(rows),
			sqlkeys.Table{Name: "tjo_inbound_webhooks", Columns: []sqlkeys.Column{key("provider"), key("provider_event_id")}},
			sqlkeys.Table{Name: "tjo_webhook_endpoints", Columns: []sqlkeys.Column{key("id"), key("subscriber_id")}},
			sqlkeys.Table{Name: "tjo_webhook_deliveries", Columns: []sqlkeys.Column{key("id"), key("endpoint_id"), key("subscriber_id")}})
	})
}
