package inventory

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/jimmitjoo/tjo/jobs"
)

// A panic in a transaction's work used to leave the transaction open: inTx
// rolled back only on a returned error. The HTTP recoverer catches the panic,
// so the connection and its locks stayed held; a sweep on a background
// context never let go of them (#316).
func TestAPanicInATransactionRollsItBack(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "inv.db")+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1) // a leaked transaction then holds the only connection
	t.Cleanup(func() { db.Close() })
	s := New(db, jobs.DialectSQLite)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	func() {
		defer func() { _ = recover() }()
		_ = s.inTx(context.Background(), func(tx *sql.Tx) error {
			if _, err := tx.Exec(`INSERT INTO tjo_inventory (sku, on_hand) VALUES ('held', 1)`); err != nil {
				t.Errorf("insert: %v", err)
			}
			panic("boom")
		})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.SetStock(ctx, "next", 1); err != nil {
		t.Fatalf("after a panic in a transaction the next write failed: %v (the transaction was left open)", err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tjo_inventory WHERE sku = 'held'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("the panicking transaction's insert was kept")
	}
}
