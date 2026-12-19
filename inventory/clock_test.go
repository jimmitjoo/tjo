package inventory_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/inventory"
	"github.com/jimmitjoo/tjo/jobs"
)

// docs/inventory.md wires the store with store.SetClock(app.Clock), and an
// application's Clock is nil unless a test set it (tjotest does). Nil must
// mean time.Now, not a panic at the first reservation in production (#316).
func TestSetClockNilMeansTimeNow(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "inv.db")+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()

	s := inventory.New(db, jobs.DialectSQLite)
	var productionClock func() time.Time // what app.Clock is outside tjotest
	s.SetClock(productionClock)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.SetStock(ctx, "shirt-m", 10); err != nil {
		t.Fatal(err)
	}

	noPanic(t, "Reserve", func() error {
		return s.Reserve(ctx, "order-1", []inventory.Item{{SKU: "shirt-m", Quantity: 1}}, 15*time.Minute)
	})
	noPanic(t, "ReleaseExpired", func() error { _, err := s.ReleaseExpired(ctx); return err })
}

func noPanic(t *testing.T, what string, fn func() error) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("%s panicked with a nil clock: %v", what, r)
		}
	}()
	if err := fn(); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}
