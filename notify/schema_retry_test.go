package notify_test

import (
	"context"
	"testing"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/notify"
)

// An instance whose create loses to another instance's DDL (MySQL's 1213,
// when several start together on a new database) tries again and starts
// (#508).
func TestMigrateRetriesACreateThatLostToAnotherInstance(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		tried := testdb.FailCreate(t, "tjo_notifications", testdb.ErrDeadlock, 1)
		migrate := func(ctx context.Context) error {
			app := &tjo.Tjo{Data: &tjo.DataService{}, Config: &config.Config{}}
			app.Data.DB.Pool = db
			app.Config.Database.Type = map[testdb.Kind]string{testdb.KindPostgres: "postgres", testdb.KindMySQL: "mysql", testdb.KindSQLite: "sqlite"}[e.Kind]
			return notify.New(app).Migrate(ctx)
		}
		if err := migrate(context.Background()); err != nil {
			t.Fatalf("a create that lost once kept the instance from starting: %v", err)
		}
		if got := tried(); got != 2 {
			t.Errorf("tjo_notifications was created %d times, want the lost try and one more", got)
		}
	})
}
