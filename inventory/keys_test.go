package inventory_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/internal/sqlkeys/sqlkeystest"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/inventory"
	"github.com/jimmitjoo/tjo/jobs"
)

// On MySQL and MariaDB the SKU was utf8mb4_bin, which ignores trailing
// spaces: stock set for "shirt " was the stock of "shirt" (#444).
func TestSKUsATrailingSpaceApartAreTwoProducts(t *testing.T) {
	eachDB(t, func(t *testing.T, s *inventory.Store, _ *sql.DB) {
		ctx := context.Background()
		base := sku(t)
		if err := s.SetStock(ctx, base, 5); err != nil {
			t.Fatal(err)
		}
		if err := s.SetStock(ctx, base+" ", 2); err != nil {
			t.Fatal(err)
		}
		if n, err := s.OnHand(ctx, base); err != nil || n != 5 {
			t.Errorf("OnHand(%q) = %d, %v, want 5", base, n, err)
		}
	})
}

// A table made before #444, in utf8mb4_bin, gets the ALTER that converts it
// logged, never run.
func TestMigrateSaysHowToConvertOldInventoryTables(t *testing.T) {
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
			func() error { return inventory.New(db, jobs.DialectMySQL).Migrate(ctx) },
			func() error { return inventory.New(rows, jobs.DialectMySQL).Migrate(ctx) },
			sqlkeys.Table{Name: "tjo_inventory", Columns: []sqlkeys.Column{{Name: "sku", Size: 191}}},
			sqlkeys.Table{Name: "tjo_inventory_reservations", Columns: []sqlkeys.Column{{Name: "reference", Size: 191}, {Name: "sku", Size: 191}}})
	})
}
