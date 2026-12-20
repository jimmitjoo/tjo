package core_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/jimmitjoo/tjo/core"
	_ "modernc.org/sqlite"
)

func migrationsDir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "migrations")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, sql := range map[string]string{
		"1_a.up.sql": "CREATE TABLE a (id INTEGER);", "1_a.down.sql": "DROP TABLE a;",
		"2_b.up.sql": "CREATE TABLE b (id INTEGER);", "2_b.down.sql": "DROP TABLE b;",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(sql), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func tables(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name IN ('a', 'b')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The core migrate functions take a context first (#178 C), and one that is
// done runs nothing.
func TestCoreMigrateFunctionsTakeAContext(t *testing.T) {
	root := migrationsDir(t)
	path := filepath.Join(root, "app.db")
	dsn := "sqlite://" + path
	ctx := context.Background()

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	for name, call := range map[string]func(context.Context) error{
		"MigrateUp":      func(c context.Context) error { return core.MigrateUp(c, root, dsn) },
		"MigrateSteps":   func(c context.Context) error { return core.MigrateSteps(c, 1, root, dsn) },
		"MigrateDownAll": func(c context.Context) error { return core.MigrateDownAll(c, root, dsn) },
		"MigrateForce":   func(c context.Context) error { return core.MigrateForce(c, root, dsn) },
	} {
		if err := call(cancelled); !errors.Is(err, context.Canceled) {
			t.Errorf("%s(cancelled) = %v, want context.Canceled", name, err)
		}
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a cancelled call created the database (%v)", err)
	}

	if err := core.MigrateSteps(ctx, 1, root, dsn); err != nil || tables(t, path) != 1 {
		t.Fatalf("MigrateSteps(1) = %v", err)
	}
	if err := core.MigrateUp(ctx, root, dsn); err != nil || tables(t, path) != 2 {
		t.Fatalf("MigrateUp = %v", err)
	}
	if err := core.MigrateUp(ctx, root, dsn); !errors.Is(err, migrate.ErrNoChange) {
		t.Errorf("MigrateUp with nothing pending = %v, want migrate.ErrNoChange as before", err)
	}
	if err := core.MigrateSteps(ctx, -1, root, dsn); err != nil || tables(t, path) != 1 {
		t.Fatalf("MigrateSteps(-1) = %v", err)
	}
	if err := core.MigrateUp(ctx, root, dsn); err != nil || tables(t, path) != 2 {
		t.Fatalf("MigrateUp again = %v", err)
	}
	if err := core.MigrateDownAll(ctx, root, dsn); err != nil || tables(t, path) != 0 {
		t.Fatalf("MigrateDownAll = %v", err)
	}
}
