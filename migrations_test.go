package tjo

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jimmitjoo/tjo/config"
)

// newWithMigrations starts an application on a SQLite file in a fresh
// directory, with migrations as its compiled-in migrations.
func newWithMigrations(t *testing.T, migrations fs.FS) *Tjo {
	t.Helper()
	setEnvOnly(t)
	dir := t.TempDir()
	t.Setenv("DATABASE_TYPE", "sqlite")
	// Absolute, so nothing but the database file has to exist.
	t.Setenv("DATABASE_NAME", filepath.Join(dir, "app.db"))

	g := &Tjo{Migrations: migrations}
	if err := g.New(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Data.DB.Pool.Close() })
	return g
}

// TestMigrateRunsTheApplicationsOwnMigrations covers the half of issue #95
// that embedding left open: the migrations were in the binary, and nothing on
// a server could run them. `tjo migrate` reads file://RootPath/migrations,
// which a deploy no longer ships, and MigrateUp was no use to the application
// either, for three reasons this test names:
//
//   - it takes a golang-migrate URL, and the application has only the
//     database/sql DSN ("failed to parse scheme from database URL");
//   - a second run returns "no change" as an error, so the second deploy fails;
//   - a file system holding only .gitkeep, which is the skeleton before its
//     first migration, returns "first .: file does not exist".
func TestMigrateRunsTheApplicationsOwnMigrations(t *testing.T) {
	widgets := fstest.MapFS{
		"1_widgets.up.sql":   {Data: []byte(`CREATE TABLE widgets (id INTEGER PRIMARY KEY);`)},
		"1_widgets.down.sql": {Data: []byte(`DROP TABLE widgets;`)},
	}

	t.Run("applies what is pending, and a second run is not an error", func(t *testing.T) {
		g := newWithMigrations(t, widgets)

		if err := g.Migrate(context.Background()); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		// Through the application's own pool, which Migrate must leave open:
		// golang-migrate closes the database handle it is given.
		if _, err := g.Data.DB.Pool.Exec(`INSERT INTO widgets (id) VALUES (1)`); err != nil {
			t.Fatalf("the migration did not run, or the pool was closed: %v", err)
		}

		if err := g.Migrate(context.Background()); err != nil {
			t.Fatalf("Migrate with nothing pending: %v", err)
		}
		var n int
		if err := g.Data.DB.Pool.QueryRow(`SELECT COUNT(*) FROM widgets`).Scan(&n); err != nil || n != 1 {
			t.Errorf("after the second run: %d rows, %v", n, err)
		}
	})

	t.Run("a later release applies only what it added", func(t *testing.T) {
		g := newWithMigrations(t, widgets)
		if err := g.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}

		g.Migrations = fstest.MapFS{
			"1_widgets.up.sql": widgets["1_widgets.up.sql"],
			"2_gadgets.up.sql": {Data: []byte(`CREATE TABLE gadgets (id INTEGER PRIMARY KEY);`)},
		}
		if err := g.Migrate(context.Background()); err != nil {
			t.Fatalf("Migrate in the next release: %v", err)
		}
		if _, err := g.Data.DB.Pool.Exec(`INSERT INTO gadgets (id) VALUES (1)`); err != nil {
			t.Error(err)
		}
	})

	t.Run("no migrations yet is not an error", func(t *testing.T) {
		g := newWithMigrations(t, fstest.MapFS{".gitkeep": {}})
		if err := g.Migrate(context.Background()); err != nil {
			t.Fatalf("Migrate with only .gitkeep: %v", err)
		}
	})

	t.Run("a migration that fails is reported", func(t *testing.T) {
		g := newWithMigrations(t, fstest.MapFS{
			"1_broken.up.sql": {Data: []byte(`CREATE TABEL widgets;`)},
		})
		if err := g.Migrate(context.Background()); err == nil {
			t.Fatal("Migrate returned nil for SQL the database refused")
		}
	})

	// Fail closed: a deploy step that migrated nothing must not report success.
	t.Run("without a database it is an error", func(t *testing.T) {
		setEnvOnly(t)
		g := &Tjo{Migrations: widgets}
		if err := g.New(t.TempDir()); err != nil {
			t.Fatal(err)
		}
		if err := g.Migrate(context.Background()); err == nil {
			t.Error("Migrate returned nil with no database configured")
		}
	})

	t.Run("a migrations directory that is not there is an error", func(t *testing.T) {
		g := newWithMigrations(t, nil) // nil: New falls back to RootPath/migrations
		if err := g.Migrate(context.Background()); err == nil {
			t.Error("Migrate returned nil for a directory that does not exist")
		}
	})

	t.Run("before New it is an error, not a panic", func(t *testing.T) {
		if err := (&Tjo{}).Migrate(context.Background()); err == nil {
			t.Error("Migrate returned nil before New")
		}
	})
}

// TestMigrateURL: golang-migrate wants a URL where database/sql wants a DSN.
// The PostgreSQL one is built rather than concatenated, because a password is
// free text and "p@ss/word" concatenated into a URL names a different host.
func TestMigrateURL(t *testing.T) {
	cases := []struct {
		name string
		db   config.DatabaseConfig
		want string
	}{
		{"sqlite, relative", config.DatabaseConfig{Type: "sqlite", Name: "app.db"}, "sqlite:///srv/app/data/app.db?_pragma=busy_timeout(5000)"},
		{"sqlite, absolute", config.DatabaseConfig{Type: "sqlite3", Name: "/var/lib/app.db"}, "sqlite:///var/lib/app.db?_pragma=busy_timeout(5000)"},
		{
			"postgres",
			config.DatabaseConfig{Type: "pgx", Host: "db", Port: 5432, User: "app", Password: "p@ss/word", Name: "shop", SSLMode: "disable"},
			"postgres://app:p%40ss%2Fword@db:5432/shop?connect_timeout=5&sslmode=disable&timezone=UTC",
		},
		{
			"mysql",
			config.DatabaseConfig{Type: "mariadb", Host: "db", Port: 3306, User: "app", Password: "secret", Name: "shop"},
			"mysql://app:secret@tcp(db:3306)/shop?collation=utf8mb4_unicode_ci&parseTime=true&loc=UTC&timeout=5s",
		},
		{
			"postgres with TJOTEST_DSN",
			config.DatabaseConfig{Type: "postgres", TestDSN: "postgres://app:p%40ss%3A%20word@db:5432/shop?sslmode=verify-full&sslrootcert=/ca.pem"},
			"postgres://app:p%40ss%3A%20word@db:5432/shop?sslmode=verify-full&sslrootcert=/ca.pem",
		},
		{
			"mysql with TJOTEST_DSN",
			config.DatabaseConfig{Type: "mysql", TestDSN: "app:p@ss: word@tcp(db:3306)/shop?tls=skip-verify&clientFoundRows=true"},
			"mysql://app:p@ss: word@tcp(db:3306)/shop?tls=skip-verify&clientFoundRows=true",
		},
	}

	for _, c := range cases {
		got, err := migrateURL(c.db, "/srv/app")
		if err != nil || got != c.want {
			t.Errorf("%s: %q, %v, want %q", c.name, got, err, c.want)
		}
	}

	for _, typ := range []string{"", "oracle"} {
		if got, err := migrateURL(config.DatabaseConfig{Type: typ}, "/srv/app"); err == nil {
			t.Errorf("type %q: %q with no error", typ, got)
		} else if typ != "" && !strings.Contains(err.Error(), typ) {
			t.Errorf("the error does not name the type: %v", err)
		}
	}
}

// Regression (#340): Migrate on SQLite must wait for a busy write lock instead
// of failing immediately with SQLITE_BUSY while the running application writes.
func TestSQLiteMigrateWaitsForTheWriteLock(t *testing.T) {
	migs := fstest.MapFS{
		"1_mig.up.sql": {Data: []byte("CREATE TABLE busy_mig (x INT);")},
	}
	p := filepath.Join(t.TempDir(), "m.db")
	app, err := (&Tjo{}).OpenDB(context.Background(), "sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if _, err := app.Exec("CREATE TABLE busy (x INT)"); err != nil {
		t.Fatal(err)
	}

	// Hold the SQLite write lock across an explicit channel handoff so Migrate
	// enters while the lock is held and releases it shortly after.
	conn, err := app.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), "INSERT INTO busy VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-time.After(300 * time.Millisecond)
		_, _ = conn.ExecContext(t.Context(), "COMMIT")
		_ = conn.Close()
	}()

	g := &Tjo{
		Migrations: migs,
		RootPath:   t.TempDir(),
		Config:     &config.Config{Database: config.DatabaseConfig{Type: "sqlite", Name: p}},
	}
	err = g.Migrate(context.Background())
	<-done
	if err != nil {
		var dirty bool
		_ = app.QueryRow("SELECT dirty FROM schema_migrations").Scan(&dirty)
		t.Fatalf("Migrate while the app held the write lock for 300ms: %v (dirty=%v)", err, dirty)
	}
}

// Regression (#340): four concurrent Migrate calls against the same SQLite
// database must apply each migration exactly once with zero errors and leave
// schema_migrations clean (dirty=false).
func TestConcurrentSQLiteMigrateAppliesEachMigrationOnce(t *testing.T) {
	migs := fstest.MapFS{
		"1_mig.up.sql":   {Data: []byte("CREATE TABLE conc_mig (x INT);\nINSERT INTO conc_mig (x) VALUES (1);")},
		"1_mig.down.sql": {Data: []byte("DROP TABLE conc_mig;")},
	}

	for round := 0; round < 5; round++ {
		p := filepath.Join(t.TempDir(), "m.db")
		dbCfg := config.DatabaseConfig{Type: "sqlite", Name: p}

		start := make(chan struct{})
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			errs []error
		)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				g := &Tjo{
					Migrations: migs,
					RootPath:   t.TempDir(),
					Config:     &config.Config{Database: dbCfg},
				}
				if err := g.Migrate(context.Background()); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
				}
			}()
		}
		close(start)
		wg.Wait()

		db, err := sql.Open("sqlite", p)
		if err != nil {
			t.Fatal(err)
		}
		var rows int
		_ = db.QueryRow("SELECT COUNT(*) FROM conc_mig").Scan(&rows)
		var dirty bool
		_ = db.QueryRow("SELECT dirty FROM schema_migrations").Scan(&dirty)
		_ = db.Close()

		if len(errs) > 0 || rows != 1 || dirty {
			var first error
			if len(errs) > 0 {
				first = errs[0]
			}
			t.Fatalf("round %d: %d of 4 concurrent Migrate calls failed (first: %v); rows=%d; dirty=%v",
				round, len(errs), first, rows, dirty)
		}
	}
}

// Regression (#339 review blocker A): SQLite schema changes routinely rebuild
// a table via CREATE TABLE new / INSERT / DROP TABLE old / RENAME. With
// foreign_keys=ON on the migration connection, DROP TABLE runs an implicit
// DELETE that cascades and wipes child tables, and SQLite forbids turning
// foreign_keys off inside a transaction. Migrations must keep foreign_keys off
// so child rows survive table rebuilds while OpenDB enforces foreign_keys=ON
// for the application's pool.
func TestSQLiteMigrateTableRebuildPreservesChildRows(t *testing.T) {
	p := filepath.Join(t.TempDir(), "rebuild.db")
	dbCfg := config.DatabaseConfig{Type: "sqlite", Name: p}

	mig1 := fstest.MapFS{
		"1_init.up.sql": {Data: []byte(`
			CREATE TABLE users (id INTEGER PRIMARY KEY, email TEXT NOT NULL);
			CREATE TABLE tokens (
				id INTEGER PRIMARY KEY,
				user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE
			);
		`)},
		"1_init.down.sql": {Data: []byte(`DROP TABLE tokens; DROP TABLE users;`)},
	}
	g := &Tjo{
		Migrations: mig1,
		RootPath:   t.TempDir(),
		Config:     &config.Config{Database: dbCfg},
	}
	if err := g.Migrate(context.Background()); err != nil {
		t.Fatalf("initial Migrate: %v", err)
	}

	db, err := g.OpenDB(context.Background(), "sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO users (id, email) VALUES (1, 'a@example.com')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO tokens (id, user_id) VALUES (10, 1), (11, 1)`); err != nil {
		t.Fatal(err)
	}

	mig2 := fstest.MapFS{
		"1_init.up.sql":   mig1["1_init.up.sql"],
		"1_init.down.sql": mig1["1_init.down.sql"],
		"2_rebuild_users.up.sql": {Data: []byte(`
			CREATE TABLE users_new (id INTEGER PRIMARY KEY, email TEXT NOT NULL, role TEXT NOT NULL DEFAULT 'user');
			INSERT INTO users_new (id, email) SELECT id, email FROM users;
			DROP TABLE users;
			ALTER TABLE users_new RENAME TO users;
		`)},
		"2_rebuild_users.down.sql": {Data: []byte(`SELECT 1;`)},
	}
	g.Migrations = mig2
	if err := g.Migrate(context.Background()); err != nil {
		t.Fatalf("rebuild Migrate: %v", err)
	}

	var tokens int
	if err := db.QueryRow(`SELECT COUNT(*) FROM tokens`).Scan(&tokens); err != nil {
		t.Fatal(err)
	}
	if tokens != 2 {
		t.Fatalf("tokens after SQLite table rebuild = %d, want 2 (ON DELETE CASCADE wiped child rows during migration)", tokens)
	}
}

// Regression (#340 review blocker B): when a SQLite database is already up to
// date and lives in a read-only directory (0555), Migrate must still return
// nil instead of failing to create the .migrate.lock file.
func TestSQLiteMigrateReadOnlyDirUpToDateReturnsNil(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0555 directory permissions")
	}

	dir := t.TempDir()
	p := filepath.Join(dir, "readonly.db")
	dbCfg := config.DatabaseConfig{Type: "sqlite", Name: p}
	migs := fstest.MapFS{
		"1_init.up.sql":   {Data: []byte(`CREATE TABLE items (id INTEGER PRIMARY KEY);`)},
		"1_init.down.sql": {Data: []byte(`DROP TABLE items;`)},
	}
	g := &Tjo{
		Migrations: migs,
		RootPath:   t.TempDir(),
		Config:     &config.Config{Database: dbCfg},
	}
	if err := g.Migrate(context.Background()); err != nil {
		t.Fatalf("initial Migrate: %v", err)
	}

	// Remove any lock file created during setup and make the directory read-only.
	_ = os.Remove(p + ".migrate.lock")
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	if err := g.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate on up-to-date SQLite DB in 0555 directory: %v, want nil", err)
	}
}
