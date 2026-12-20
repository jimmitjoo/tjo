package webhook_test

import (
	"context"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/webhook"
)

// An instance whose create loses to another instance's DDL (MySQL's 1213,
// when several start together on a new database) tries again and starts
// (#508).
func TestMigrateRetriesACreateThatLostToAnotherInstance(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		tried := testdb.FailCreate(t, "tjo_inbound_webhooks", testdb.ErrDeadlock, 1)
		migrate := func(ctx context.Context) error {
			in, err := webhook.NewInbound(db, map[testdb.Kind]jobs.Dialect{testdb.KindPostgres: jobs.DialectPostgres, testdb.KindMySQL: jobs.DialectMySQL, testdb.KindSQLite: jobs.DialectSQLite}[e.Kind], jobs.NewJobManager(jobs.DefaultManagerConfig()))
			if err != nil {
				return err
			}
			return in.Migrate(ctx)
		}
		if err := migrate(context.Background()); err != nil {
			t.Fatalf("a create that lost once kept the instance from starting: %v", err)
		}
		if got := tried(); got != 2 {
			t.Errorf("tjo_inbound_webhooks was created %d times, want the lost try and one more", got)
		}
	})
}

func TestOutboundMigrateRetriesACreateThatLostToAnotherInstance(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		tried := testdb.FailCreate(t, "tjo_webhook_deliveries", testdb.ErrDeadlock, 1)
		out, err := webhook.NewOutbound(db, map[testdb.Kind]jobs.Dialect{testdb.KindPostgres: jobs.DialectPostgres, testdb.KindMySQL: jobs.DialectMySQL, testdb.KindSQLite: jobs.DialectSQLite}[e.Kind], jobs.NewJobManager(jobs.DefaultManagerConfig()))
		if err != nil {
			t.Fatal(err)
		}
		if err := out.Migrate(context.Background()); err != nil {
			t.Fatalf("a create that lost once kept the instance from starting: %v", err)
		}
		if got := tried(); got != 2 {
			t.Errorf("tjo_webhook_deliveries was created %d times, want 2", got)
		}
	})
}
