package payments_test

import (
	"context"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/payments"
)

// Issue #303: FakeDriver numbered its IDs sequentially from 1 per instance,
// so a second process (or a second FakeDriver instance) against the same
// database collided on the unique provider-ID indexes for intents, refunds,
// and saved payment methods.
func TestFakeDriverTwoInstancesShareDatabaseWithoutIDCollision(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		var dialect jobs.Dialect
		switch e.Kind {
		case testdb.KindPostgres:
			dialect = jobs.DialectPostgres
		case testdb.KindMySQL:
			dialect = jobs.DialectMySQL
		default:
			dialect = jobs.DialectSQLite
		}
		ctx := context.Background()

		newProcess := func(t *testing.T) *payments.Manager {
			t.Helper()
			mgr, err := payments.NewManager(db, dialect)
			if err != nil {
				t.Fatal(err)
			}
			if err := mgr.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			if err := mgr.RegisterDriver(payments.NewFakeDriver(payments.WithFakeAutoSucceed(true))); err != nil {
				t.Fatal(err)
			}
			return mgr
		}

		// First process against the shared database.
		mgr1 := newProcess(t)
		in1, err := mgr1.CreateIntent(ctx, "fake", payments.CreateIntentRequest{
			Reference: "order:first",
			Amount:    money.New(500, "SEK"),
		})
		if err != nil {
			t.Fatalf("process 1 CreateIntent: %v", err)
		}
		re1, err := mgr1.Refund(ctx, in1.ID, payments.RefundRequest{IdempotencyKey: "ref-1"})
		if err != nil {
			t.Fatalf("process 1 Refund: %v", err)
		}
		cus1, err := mgr1.CreateCustomer(ctx, "fake", payments.CreateCustomerRequest{Email: "a@example.com"})
		if err != nil {
			t.Fatalf("process 1 CreateCustomer: %v", err)
		}
		pm1, err := mgr1.SaveMethod(ctx, "fake", payments.SaveMethodRequest{CustomerID: cus1})
		if err != nil {
			t.Fatalf("process 1 SaveMethod: %v", err)
		}

		// Second process against the same database with a fresh FakeDriver.
		mgr2 := newProcess(t)
		in2, err := mgr2.CreateIntent(ctx, "fake", payments.CreateIntentRequest{
			Reference: "order:second",
			Amount:    money.New(700, "SEK"),
		})
		if err != nil {
			t.Fatalf("process 2 CreateIntent: %v", err)
		}
		if in2.ProviderID == in1.ProviderID {
			t.Fatalf("intent provider IDs collided: %q", in2.ProviderID)
		}
		re2, err := mgr2.Refund(ctx, in2.ID, payments.RefundRequest{IdempotencyKey: "ref-2"})
		if err != nil {
			t.Fatalf("process 2 Refund: %v", err)
		}
		if re2.ProviderRefundID == re1.ProviderRefundID {
			t.Fatalf("refund provider IDs collided: %q", re2.ProviderRefundID)
		}
		cus2, err := mgr2.CreateCustomer(ctx, "fake", payments.CreateCustomerRequest{Email: "b@example.com"})
		if err != nil {
			t.Fatalf("process 2 CreateCustomer: %v", err)
		}
		if cus2 == cus1 {
			t.Fatalf("customer IDs collided across FakeDriver instances: %q", cus2)
		}
		pm2, err := mgr2.SaveMethod(ctx, "fake", payments.SaveMethodRequest{CustomerID: cus2})
		if err != nil {
			t.Fatalf("process 2 SaveMethod: %v", err)
		}
		if pm2.ProviderMethodID == pm1.ProviderMethodID {
			t.Fatalf("saved method provider IDs collided: %q", pm2.ProviderMethodID)
		}

		// Both intents remain readable in the shared database.
		got1, err := mgr2.GetIntent(ctx, in1.ID)
		if err != nil {
			t.Fatalf("GetIntent(in1): %v", err)
		}
		got2, err := mgr2.GetIntent(ctx, in2.ID)
		if err != nil {
			t.Fatalf("GetIntent(in2): %v", err)
		}
		if got1.ProviderID != in1.ProviderID || got2.ProviderID != in2.ProviderID {
			t.Fatalf("unexpected persisted provider IDs: got1=%q got2=%q", got1.ProviderID, got2.ProviderID)
		}
	})
}
