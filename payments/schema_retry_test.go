package payments_test

import (
	"context"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/payments"
)

// A create, or an upgrade's ALTER TABLE, that loses to another instance's
// DDL (MySQL's 1213) is tried again (#508).
func TestMigrateRetriesACreateThatLostToAnotherInstance(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		db := e.Open(t)
		if e.Kind == testdb.KindSQLite {
			db.SetMaxOpenConns(1)
		}
		mgr, err := payments.NewManager(db, paymentsDialect(e.Kind))
		if err != nil {
			t.Fatal(err)
		}

		tried := testdb.FailCreate(t, "tjo_payment_refunds", testdb.ErrDeadlock, 1)
		if err := mgr.Migrate(ctx); err != nil {
			t.Fatalf("a create that lost once kept the instance from starting: %v", err)
		}
		if got := tried(); got != 2 {
			t.Errorf("tjo_payment_refunds was created %d times, want 2", got)
		}

		// An older table without a column added since: the upgrade's ALTER
		// loses once and is tried again.
		if _, err := db.Exec(`ALTER TABLE tjo_payment_refunds DROP COLUMN provider_attempts`); err != nil {
			t.Fatal(err)
		}
		tried = testdb.FailCreate(t, "tjo_payment_refunds.provider_attempts", testdb.ErrDeadlock, 1)
		if err := mgr.Migrate(ctx); err != nil {
			t.Fatalf("an upgrade whose ALTER lost once kept the instance from starting: %v", err)
		}
		if got := tried(); got != 2 {
			t.Errorf("provider_attempts was added %d times, want 2", got)
		}
		if _, err := db.Exec(`SELECT provider_attempts FROM tjo_payment_refunds`); err != nil {
			t.Errorf("the column was not added: %v", err)
		}
	})
}
