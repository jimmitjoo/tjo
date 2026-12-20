package webhook_test

import (
	"context"
	"testing"

	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/webhook"
)

// On PostgreSQL a missing schema is created one instance at a time, under the
// package's advisory lock, so instances starting together on a new database
// all start (#486).
func TestMigrateTakesTheSchemaLock(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		if e.Kind != testdb.KindPostgres {
			t.Skip("only PostgreSQL migrations take the schema lock")
		}
		db := e.Open(t)
		testdb.SchemaLock(t, db, int64(pglock.WebhookSchema), "tjo_inbound_webhooks", func(ctx context.Context) error {
			in, err := webhook.NewInbound(db, jobs.DialectPostgres, jobs.NewJobManager(jobs.DefaultManagerConfig()))
			if err != nil {
				return err
			}
			return in.Migrate(ctx)
		})
	})
}

func TestOutboundMigrateTakesTheSchemaLock(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		if e.Kind != testdb.KindPostgres {
			t.Skip("only PostgreSQL migrations take the schema lock")
		}
		db := e.Open(t)
		testdb.SchemaLock(t, db, int64(pglock.WebhookSchema), "tjo_webhook_endpoints", func(ctx context.Context) error {
			out, err := webhook.NewOutbound(db, jobs.DialectPostgres, jobs.NewJobManager(jobs.DefaultManagerConfig()))
			if err != nil {
				return err
			}
			return out.Migrate(ctx)
		})
	})
}
