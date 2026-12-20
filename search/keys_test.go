package search_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/internal/sqlkeys/sqlkeystest"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/search"
)

// On MySQL and MariaDB the search key columns are exact, and tables made
// before #444, in utf8mb4_bin, get the ALTER that converts them logged.
func TestMigrateSaysHowToConvertOldSearchTables(t *testing.T) {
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
				d, err := search.NewSQL(db, jobs.DialectMySQL)
				if err != nil {
					return err
				}
				return d.Migrate(ctx)
			}
		}
		col := func(name string, size int) sqlkeys.Column { return sqlkeys.Column{Name: name, Size: size} }
		sqlkeystest.CheckOldTables(t, db, migrate(db), migrate(rows),
			sqlkeys.Table{Name: "tjo_search_documents", Columns: []sqlkeys.Column{col("index_name", 64), col("doc_id", 191)}},
			sqlkeys.Table{Name: "tjo_search_facets", Columns: []sqlkeys.Column{col("index_name", 64), col("doc_id", 191), col("name", 64), col("value", 191)}})
	})
}
