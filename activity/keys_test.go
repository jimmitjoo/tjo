package activity_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/jimmitjoo/tjo/activity"
	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/internal/sqlkeys/sqlkeystest"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

// On MySQL and MariaDB the subject columns were utf8mb4_bin, which ignores
// trailing spaces: order "A-1 " had order "A-1"'s history (#444).
func TestSubjectIDsATrailingSpaceApartHaveTheirOwnHistory(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		log, db := newLog(t, e)
		ctx := context.Background()
		if err := log.Record(ctx, db, activity.Entry{Action: "order.paid", Subject: "order", SubjectID: "A-1"}); err != nil {
			t.Fatal(err)
		}
		got, err := log.For(ctx, "order", "A-1 ", 10)
		if err != nil || len(got) != 0 {
			t.Errorf(`For("A-1 ") = %d entries (%v), want none: they are "A-1"'s`, len(got), err)
		}
	})
}

// A table made before #444, in utf8mb4_bin, gets the ALTER that converts it
// logged, never run.
func TestMigrateSaysHowToConvertAnOldActivityTable(t *testing.T) {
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
			func() error { return activity.New(db, "mysql").Migrate(ctx) },
			func() error { return activity.New(rows, "mysql").Migrate(ctx) },
			sqlkeys.Table{Name: "tjo_activity", Columns: []sqlkeys.Column{{Name: "subject", Size: 191}, {Name: "subject_id", Size: 191}}})
	})
}
