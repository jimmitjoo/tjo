package flags_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/internal/sqlkeys/sqlkeystest"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
)

// On MySQL and MariaDB a flag name is an exact key, and a table made before
// #444, in utf8mb4_bin, gets the ALTER that converts it logged, never run.
func TestMigrateSaysHowToConvertAnOldFlagsTable(t *testing.T) {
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
			func() error { return newSet(t, db, jobs.DialectMySQL).Migrate(ctx) },
			func() error { return newSet(t, rows, jobs.DialectMySQL).Migrate(ctx) },
			sqlkeys.Table{Name: "tjo_flags", Columns: []sqlkeys.Column{{Name: "name", Size: 191}}})
	})
}
