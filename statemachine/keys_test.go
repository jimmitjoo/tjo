package statemachine_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/internal/sqlkeys/sqlkeystest"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/statemachine"
)

// On MySQL and MariaDB entity_id is an exact key, and a history table made
// before #444, in utf8mb4_bin, gets the ALTER that converts it logged.
func TestMigrateHistorySaysHowToConvertAnOldTable(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		if e.Kind != testdb.KindMySQL {
			t.Skip("collations are a MySQL and MariaDB matter")
		}
		dsn := e.DSN(t)
		db, err := sql.Open("mysql", dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		rows, err := sql.Open("mysql", testdb.MySQLRowsOnly(t, dsn))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rows.Close() })
		ctx := context.Background()
		sqlkeystest.CheckOldTables(t, db,
			func() error { return statemachine.MigrateHistory(ctx, db, jobs.DialectMySQL) },
			func() error { return statemachine.MigrateHistory(ctx, rows, jobs.DialectMySQL) },
			sqlkeys.Table{Name: "tjo_state_history", Columns: []sqlkeys.Column{{Name: "entity_id", Size: 191}}})
	})
}
