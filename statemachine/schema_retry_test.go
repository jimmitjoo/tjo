package statemachine_test

import (
	"context"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/statemachine"
)

// An instance whose create loses to another instance's DDL (MySQL's 1213,
// when several start together on a new database) tries again and starts
// (#508).
func TestMigrateRetriesACreateThatLostToAnotherInstance(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		tried := testdb.FailCreate(t, "tjo_state_history", testdb.ErrDeadlock, 1)
		migrate := func(ctx context.Context) error {
			return statemachine.MigrateHistory(ctx, db, map[testdb.Kind]jobs.Dialect{testdb.KindPostgres: jobs.DialectPostgres, testdb.KindMySQL: jobs.DialectMySQL, testdb.KindSQLite: jobs.DialectSQLite}[e.Kind])
		}
		if err := migrate(context.Background()); err != nil {
			t.Fatalf("a create that lost once kept the instance from starting: %v", err)
		}
		if got := tried(); got != 2 {
			t.Errorf("tjo_state_history was created %d times, want the lost try and one more", got)
		}
	})
}
