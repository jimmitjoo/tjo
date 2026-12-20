// Package sqlkeystest checks a store's MySQL key columns from its own tests
// (#444): that Migrate on a table an older version made says the ALTER that
// converts it, runs none, and that the ALTER gives the columns the store's
// new tables have, NULL and DEFAULT included.
package sqlkeystest

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/internal/sqlkeys"
)

// columnShape is what a column is, apart from its collation.
type columnShape struct{ Type, Nullable, Default string }

func shapes(t *testing.T, db *sql.DB, tables []sqlkeys.Table) map[string]columnShape {
	t.Helper()
	got := map[string]columnShape{}
	for _, tb := range tables {
		for _, c := range tb.Columns {
			var s columnShape
			var def sql.NullString
			if err := db.QueryRow(`SELECT LOWER(column_type), is_nullable, column_default FROM information_schema.columns
				WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`, tb.Name, c.Name).Scan(&s.Type, &s.Nullable, &def); err != nil {
				t.Fatalf("%s.%s: %v", tb.Name, c.Name, err)
			}
			s.Default = def.String
			if !def.Valid {
				s.Default = "<none>"
			}
			got[tb.Name+"."+c.Name] = s
		}
	}
	return got
}

// MigrateSaying runs migrate and returns the ddl it logged, by table.
func MigrateSaying(t *testing.T, migrate func() error) (map[string]string, error) {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	err := migrate()
	slog.SetDefault(old)
	said := map[string]string{}
	for _, line := range bytes.Split(buf.Bytes(), []byte("\n")) {
		var rec struct{ Msg, Table, DDL string }
		if json.Unmarshal(line, &rec) == nil && strings.Contains(rec.Msg, "key columns of this table") {
			said[rec.Table] = rec.DDL
		}
	}
	return said, err
}

// CheckOldTables runs on a MySQL or MariaDB db: migrate makes the store's
// tables, which must be exact; then each is set back to v0.23's utf8mb4_bin.
// tables is the store's key columns, written out in the test rather than read
// from the code under test. migrateAs is migrate on another handle, such as
// a role with rights to the rows only, or nil.
func CheckOldTables(t *testing.T, db *sql.DB, migrate func() error, migrateAs func() error, tables ...sqlkeys.Table) {
	t.Helper()
	ctx := context.Background()
	if said, err := MigrateSaying(t, migrate); err != nil || len(said) != 0 {
		t.Fatalf("Migrate on a new database: %v, said %v", err, said)
	}
	for _, tb := range tables {
		names := make([]string, len(tb.Columns))
		for i, c := range tb.Columns {
			names[i] = c.Name
		}
		if bad, err := sqlkeys.Inexact(ctx, db, tb.Name, names...); err != nil || len(bad) != 0 {
			t.Fatalf("a new %s has inexact keys %v (%v)", tb.Name, bad, err)
		}
	}
	fresh := shapes(t, db, tables)

	for _, tb := range tables {
		if _, err := db.Exec(sqlkeys.Modify(tb.Name, "utf8mb4_bin", tb.Columns...)); err != nil {
			t.Fatalf("making %s old: %v", tb.Name, err)
		}
	}
	said, err := MigrateSaying(t, migrate)
	if err != nil {
		t.Fatalf("Migrate on old tables: %v", err)
	}
	if migrateAs != nil {
		if err := migrateAs(); err != nil {
			t.Errorf("Migrate on old tables, as the other role: %v", err)
		}
	}
	for _, tb := range tables {
		ddl := said[tb.Name]
		if !strings.HasPrefix(ddl, "ALTER TABLE "+tb.Name+" ") {
			t.Fatalf("Migrate said %q for %s", ddl, tb.Name)
		}
		if bad, _ := sqlkeys.Inexact(ctx, db, tb.Name, tb.Columns[0].Name); len(bad) == 0 {
			t.Errorf("Migrate converted %s at start", tb.Name)
		}
		if _, err := db.Exec(ddl); err != nil {
			t.Fatalf("running %q: %v", ddl, err)
		}
	}
	// Every key column the test names is exact now: a column the store
	// left out of what it says would stay as it was.
	for _, tb := range tables {
		names := make([]string, len(tb.Columns))
		for i, c := range tb.Columns {
			names[i] = c.Name
		}
		if bad, err := sqlkeys.Inexact(ctx, db, tb.Name, names...); err != nil || len(bad) != 0 {
			t.Errorf("after the logged ALTER, %s still has inexact keys %v (%v)", tb.Name, bad, err)
		}
	}
	after := shapes(t, db, tables)
	for k, want := range fresh {
		if after[k] != want {
			t.Errorf("after the logged ALTER, %s is %+v, want %+v as in a new table", k, after[k], want)
		}
	}
	if said, err := MigrateSaying(t, migrate); err != nil || len(said) != 0 {
		t.Errorf("Migrate on converted tables: %v, said %v", err, said)
	}
	if migrateAs != nil {
		if said, err := MigrateSaying(t, migrateAs); err != nil || len(said) != 0 {
			t.Errorf("Migrate on converted tables, as the other role: %v, said %v", err, said)
		}
	}
}
