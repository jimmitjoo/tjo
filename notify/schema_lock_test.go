package notify_test

import (
	"context"
	"testing"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/notify"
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
		testdb.SchemaLock(t, db, int64(pglock.NotifySchema), "tjo_notifications", func(ctx context.Context) error {
			app := &tjo.Tjo{Data: &tjo.DataService{}, Config: &config.Config{}}
			app.Data.DB.Pool = db
			app.Config.Database.Type = "postgres"
			return notify.New(app).Migrate(ctx)
		})
	})
}
