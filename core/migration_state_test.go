package core

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
)

// migrationProject is a project root with three migrations, and the
// migration URL and a handle for a database of the test's own.
func migrationProject(t *testing.T, e testdb.Engine) (root, dsn string, db *sql.DB) {
	t.Helper()
	root = t.TempDir()
	dir := filepath.Join(root, "migrations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"widgets", "gadgets", "gizmos"} {
		v := 20260101000000 + i
		write := func(kind, sql string) {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d_create_%s.%s.sql", v, name, kind)), []byte(sql), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		write("up", fmt.Sprintf("CREATE TABLE %s (id INTEGER PRIMARY KEY);\n", name))
		write("down", fmt.Sprintf("DROP TABLE %s;\n", name))
	}

	switch e.Kind {
	case testdb.KindSQLite:
		path := filepath.Join(t.TempDir(), "app.db")
		dsn = "sqlite://" + path + "?_pragma=busy_timeout(5000)"
		var err error
		if db, err = sql.Open("sqlite", path); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
	case testdb.KindPostgres:
		dsn = e.DSN(t)
		var err error
		if db, err = sql.Open(e.Driver, dsn); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
	case testdb.KindMySQL:
		raw := e.DSN(t)
		dsn = "mysql://" + raw
		var err error
		if db, err = sql.Open(e.Driver, raw); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
	}
	return root, dsn, db
}

// schemaSnapshot is every table in the database and the rows of
// schema_migrations, if it has one.
func schemaSnapshot(t *testing.T, e testdb.Engine, db *sql.DB) []string {
	t.Helper()
	q := `SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`
	switch e.Kind {
	case testdb.KindPostgres:
		q = `SELECT tablename FROM pg_catalog.pg_tables WHERE schemaname = current_schema() ORDER BY tablename`
	case testdb.KindMySQL:
		q = `SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE() ORDER BY table_name`
	}
	rows, err := db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	hasVersions := false
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		out = append(out, "table "+name)
		hasVersions = hasVersions || name == "schema_migrations"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if hasVersions {
		var version int64
		var dirty bool
		if err := db.QueryRow(`SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty); err != nil && err != sql.ErrNoRows {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("version %d dirty %v", version, dirty))
	}
	return out
}

func plan(t *testing.T, s MigrationState, direction string, steps int) []Migration {
	t.Helper()
	ms, err := s.Plan(direction, steps)
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

func names(ms []Migration) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.Name)
	}
	return out
}

// A database with one migration applied: the plan is the other two, in
// order, with their SQL, and reading it changes nothing (#402).
func TestMigrationStateListsWhatIsPendingAndWritesNothing(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		root, dsn, db := migrationProject(t, e)
		if err := MigrateSteps(context.Background(), 1, root, dsn); err != nil {
			t.Fatal(err)
		}
		before := schemaSnapshot(t, e, db)

		state, err := ReadMigrationState(context.Background(), root, dsn)
		if err != nil {
			t.Fatal(err)
		}
		if !state.HasVersion || state.Version != 20260101000000 || state.Dirty {
			t.Errorf("state: version %d (has %v), dirty %v; want 20260101000000, clean", state.Version, state.HasVersion, state.Dirty)
		}
		up := plan(t, state, "up", 0)
		if got := names(up); !reflect.DeepEqual(got, []string{"create_gadgets", "create_gizmos"}) {
			t.Fatalf("up plan %v, want gadgets then gizmos", got)
		}
		if !strings.Contains(up[0].Up, "CREATE TABLE gadgets") || up[0].UpFile() != "20260101000001_create_gadgets.up.sql" {
			t.Errorf("the plan's first migration: %s, %q", up[0].UpFile(), up[0].Up)
		}
		if got := names(plan(t, state, "up", 1)); !reflect.DeepEqual(got, []string{"create_gadgets"}) {
			t.Errorf("up 1 plan %v, want gadgets", got)
		}
		if got := names(plan(t, state, "down", 0)); !reflect.DeepEqual(got, []string{"create_widgets"}) {
			t.Errorf("down plan %v, want widgets", got)
		}

		if after := schemaSnapshot(t, e, db); !reflect.DeepEqual(after, before) {
			t.Errorf("reading the state changed the database:\nbefore %v\nafter  %v", before, after)
		}
	})
}

// A database no migration has touched has no schema_migrations, and
// reading its state does not make one: everything is pending.
func TestMigrationStateOfANewDatabaseCreatesNothing(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		root, dsn, db := migrationProject(t, e)
		before := schemaSnapshot(t, e, db)

		state, err := ReadMigrationState(context.Background(), root, dsn)
		if err != nil {
			t.Fatal(err)
		}
		if state.HasVersion {
			t.Errorf("a new database has version %d", state.Version)
		}
		if got := len(plan(t, state, "up", 0)); got != 3 {
			t.Errorf("%d pending, want 3", got)
		}
		if after := schemaSnapshot(t, e, db); !reflect.DeepEqual(after, before) {
			t.Errorf("reading the state changed the database:\nbefore %v\nafter  %v", before, after)
		}
	})
}

// After two downs are planned on a database at the last version, the plan
// is the newest two, newest first, with their down SQL.
func TestMigrationStatePlansDownNewestFirst(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		root, dsn, db := migrationProject(t, e)
		if err := MigrateUp(context.Background(), root, dsn); err != nil {
			t.Fatal(err)
		}
		before := schemaSnapshot(t, e, db)
		state, err := ReadMigrationState(context.Background(), root, dsn)
		if err != nil {
			t.Fatal(err)
		}
		down := plan(t, state, "down", 2)
		if got := names(down); !reflect.DeepEqual(got, []string{"create_gizmos", "create_gadgets"}) {
			t.Fatalf("down 2 plan %v, want gizmos then gadgets", got)
		}
		if !strings.Contains(down[0].Down, "DROP TABLE gizmos") {
			t.Errorf("the first down's SQL: %q", down[0].Down)
		}
		if len(plan(t, state, "up", 0)) != 0 {
			t.Error("a database at the last version has something pending")
		}
		if after := schemaSnapshot(t, e, db); !reflect.DeepEqual(after, before) {
			t.Errorf("reading the state changed the database:\nbefore %v\nafter  %v", before, after)
		}
	})
}

// A migration that failed part way leaves the database dirty, and that is
// what the state says.
func TestMigrationStateReportsADirtyDatabase(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		root, dsn, db := migrationProject(t, e)
		if err := MigrateSteps(context.Background(), 1, root, dsn); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE schema_migrations SET dirty = TRUE`); err != nil {
			t.Fatal(err)
		}
		state, err := ReadMigrationState(context.Background(), root, dsn)
		if err != nil {
			t.Fatal(err)
		}
		if !state.Dirty || state.Version != 20260101000000 {
			t.Errorf("state: version %d, dirty %v; want 20260101000000, dirty", state.Version, state.Dirty)
		}
	})
}

// A version with no file is an error, as a real run would fail on it.
func TestMigrationStateRefusesAVersionWithoutAFile(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		root, dsn, db := migrationProject(t, e)
		if err := MigrateSteps(context.Background(), 1, root, dsn); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE schema_migrations SET version = 1`); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadMigrationState(context.Background(), root, dsn); err == nil || !strings.Contains(err.Error(), "version 1") {
			t.Errorf("got %v, want an error naming version 1", err)
		}
	})
}

// A SQLite file that is not there yet is not made by reading its state.
func TestMigrationStateOfAMissingSQLiteFileLeavesNoFile(t *testing.T) {
	root, _, _ := migrationProject(t, testdb.Engine{Kind: testdb.KindSQLite})
	path := filepath.Join(t.TempDir(), "new.db")
	state, err := ReadMigrationState(context.Background(), root, "sqlite://"+path+"?_pragma=busy_timeout(5000)&x-migrations-table=schema_migrations")
	if err != nil {
		t.Fatal(err)
	}
	if state.HasVersion || len(plan(t, state, "up", 0)) != 3 {
		t.Errorf("a missing database: version %v, want none and three pending", state.HasVersion)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("reading the state made %s (%v)", path, err)
	}
}

// A down with no .down.sql cannot be planned.
func TestMigrationStateRefusesADownWithoutAFile(t *testing.T) {
	root, dsn, _ := migrationProject(t, testdb.Engine{Kind: testdb.KindSQLite})
	if err := MigrateSteps(context.Background(), 1, root, dsn); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "migrations", "20260101000000_create_widgets.down.sql")); err != nil {
		t.Fatal(err)
	}
	state, err := ReadMigrationState(context.Background(), root, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Plan("down", 1); err == nil || !strings.Contains(err.Error(), "no down migration") {
		t.Errorf("got %v, want no down migration", err)
	}
}
