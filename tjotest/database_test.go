package tjotest_test

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/tjotest"
)

func TestWithDatabase20ParallelTestsIsolated(t *testing.T) {
	engines := []struct {
		name string
		env  string
		sql  string
	}{
		{
			name: "postgres",
			env:  "TJO_TEST_POSTGRES_DSN",
			sql: `CREATE TABLE items (
				id SERIAL PRIMARY KEY,
				name TEXT NOT NULL UNIQUE
			);`,
		},
		{
			name: "mysql",
			env:  "TJO_TEST_MYSQL_DSN",
			sql: `CREATE TABLE items (
				id INT AUTO_INCREMENT PRIMARY KEY,
				name VARCHAR(191) NOT NULL UNIQUE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;`,
		},
		{
			name: "mariadb",
			env:  "TJO_TEST_MARIADB_DSN",
			sql: `CREATE TABLE items (
				id INT AUTO_INCREMENT PRIMARY KEY,
				name VARCHAR(191) NOT NULL UNIQUE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;`,
		},
	}

	for _, eng := range engines {
		t.Run(eng.name, func(t *testing.T) {
			dsn := os.Getenv(eng.env)
			if dsn == "" {
				t.Skip(eng.env + " is not set")
			}

			migs := fstest.MapFS{
				"1_create_items.up.sql":   {Data: []byte(eng.sql)},
				"1_create_items.down.sql": {Data: []byte("DROP TABLE items;")},
			}

			var (
				mu    sync.Mutex
				names = map[string]bool{}
			)

			t.Run("parallel", func(t *testing.T) {
				for i := range 20 {
					t.Run(fmt.Sprintf("case_%02d", i), func(t *testing.T) {
						t.Parallel()
						app := tjotest.New(t,
							tjotest.WithDatabase(dsn),
							func(g *tjo.Tjo) { g.Migrations = migs },
						)

						// Must be running on the requested engine, not SQLite.
						gotType := strings.ToLower(app.Config.Database.Type)
						if gotType == "sqlite" || gotType == "sqlite3" {
							t.Fatalf("expected external database %s, got %q", eng.name, gotType)
						}

						mu.Lock()
						if names[app.Config.Database.Name] {
							mu.Unlock()
							t.Fatalf("duplicate per-test database name %q", app.Config.Database.Name)
						}
						names[app.Config.Database.Name] = true
						mu.Unlock()

						// Table starts empty in each test.
						var before int
						if err := app.Data.DB.Pool.QueryRow("SELECT COUNT(*) FROM items").Scan(&before); err != nil {
							t.Fatalf("count before insert: %v", err)
						}
						if before != 0 {
							t.Fatalf("before insert: count = %d, want 0", before)
						}

						// Insert this test's unique row and verify only our row is visible.
						val := fmt.Sprintf("worker-%02d", i)
						q := "INSERT INTO items (name) VALUES (?)"
						if eng.name == "postgres" {
							q = "INSERT INTO items (name) VALUES ($1)"
						}
						if _, err := app.Data.DB.Pool.Exec(q, val); err != nil {
							t.Fatalf("insert %q: %v", val, err)
						}

						var after int
						if err := app.Data.DB.Pool.QueryRow("SELECT COUNT(*) FROM items").Scan(&after); err != nil {
							t.Fatalf("count after insert: %v", err)
						}
						if after != 1 {
							t.Fatalf("after insert: count = %d, want 1 (saw another test's rows)", after)
						}
					})
				}
			})
		})
	}
}

func TestWithDatabaseChangedMigrationBuildsNewTemplate(t *testing.T) {
	engines := []struct {
		name string
		env  string
		v1   string
		v2   string
	}{
		{
			name: "postgres",
			env:  "TJO_TEST_POSTGRES_DSN",
			v1:   "CREATE TABLE widgets (id SERIAL PRIMARY KEY, title TEXT NOT NULL);",
			v2:   "ALTER TABLE widgets ADD COLUMN summary TEXT NOT NULL DEFAULT '';",
		},
		{
			name: "mysql",
			env:  "TJO_TEST_MYSQL_DSN",
			v1:   "CREATE TABLE widgets (id INT AUTO_INCREMENT PRIMARY KEY, title VARCHAR(100) NOT NULL) ENGINE=InnoDB;",
			v2:   "ALTER TABLE widgets ADD COLUMN summary VARCHAR(255) NOT NULL DEFAULT '';",
		},
		{
			name: "mariadb",
			env:  "TJO_TEST_MARIADB_DSN",
			v1:   "CREATE TABLE widgets (id INT AUTO_INCREMENT PRIMARY KEY, title VARCHAR(100) NOT NULL) ENGINE=InnoDB;",
			v2:   "ALTER TABLE widgets ADD COLUMN summary VARCHAR(255) NOT NULL DEFAULT '';",
		},
	}

	for _, eng := range engines {
		t.Run(eng.name, func(t *testing.T) {
			dsn := os.Getenv(eng.env)
			if dsn == "" {
				t.Skip(eng.env + " is not set")
			}

			migsV1 := fstest.MapFS{
				"1_widgets.up.sql": {Data: []byte(eng.v1)},
			}
			app1 := tjotest.New(t,
				tjotest.WithDatabase(dsn),
				func(g *tjo.Tjo) { g.Migrations = migsV1 },
			)
			if _, err := app1.Data.DB.Pool.Exec("INSERT INTO widgets (title) VALUES ('first')"); err != nil {
				t.Fatalf("v1 insert: %v", err)
			}

			migsV2 := fstest.MapFS{
				"1_widgets.up.sql": {Data: []byte(eng.v1)},
				"2_summary.up.sql": {Data: []byte(eng.v2)},
			}
			app2 := tjotest.New(t,
				tjotest.WithDatabase(dsn),
				func(g *tjo.Tjo) { g.Migrations = migsV2 },
			)
			if _, err := app2.Data.DB.Pool.Exec("INSERT INTO widgets (title, summary) VALUES ('second', 'with summary')"); err != nil {
				t.Fatalf("v2 insert (new migration column missing?): %v", err)
			}
			var got string
			if err := app2.Data.DB.Pool.QueryRow("SELECT summary FROM widgets WHERE title = 'second'").Scan(&got); err != nil {
				t.Fatalf("v2 select: %v", err)
			}
			if got != "with summary" {
				t.Fatalf("summary = %q, want %q", got, "with summary")
			}
		})
	}
}

func TestWithDatabaseMySQLViewsGeneratedColumnsTriggersFKsAndSeed(t *testing.T) {
	engines := []struct {
		name string
		env  string
	}{
		{name: "mysql", env: "TJO_TEST_MYSQL_DSN"},
		{name: "mariadb", env: "TJO_TEST_MARIADB_DSN"},
	}

	schemaSQL := `
CREATE TABLE parents (
	id INT PRIMARY KEY,
	label VARCHAR(100) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE children (
	id INT PRIMARY KEY,
	parent_id INT NOT NULL,
	first_name VARCHAR(50) NOT NULL,
	last_name VARCHAR(50) NOT NULL,
	full_name VARCHAR(101) GENERATED ALWAYS AS (CONCAT(first_name, ' ', last_name)) STORED,
	CONSTRAINT fk_children_parent FOREIGN KEY (parent_id) REFERENCES parents(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE audit_log (
	id INT AUTO_INCREMENT PRIMARY KEY,
	child_id INT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE VIEW active_children AS
SELECT c.id, c.full_name, p.label AS parent_label
FROM children c
JOIN parents p ON p.id = c.parent_id;

CREATE TRIGGER children_after_insert
AFTER INSERT ON children
FOR EACH ROW
INSERT INTO audit_log (child_id) VALUES (NEW.id);

INSERT INTO parents (id, label) VALUES (1, 'seed-parent');
INSERT INTO children (id, parent_id, first_name, last_name) VALUES (1, 1, 'Ada', 'Lovelace');
`

	migs := fstest.MapFS{
		"1_full_mysql_features.up.sql": {Data: []byte(schemaSQL)},
	}

	for _, eng := range engines {
		t.Run(eng.name, func(t *testing.T) {
			dsn := os.Getenv(eng.env)
			if dsn == "" {
				t.Skip(eng.env + " is not set")
			}

			app := tjotest.New(t,
				tjotest.WithDatabase(dsn),
				func(g *tjo.Tjo) { g.Migrations = migs },
			)
			db := app.Data.DB.Pool

			// 1. Seeded row and generated column came across intact.
			var fullName, parentLabel string
			if err := db.QueryRow("SELECT full_name, parent_label FROM active_children WHERE id = 1").Scan(&fullName, &parentLabel); err != nil {
				t.Fatalf("select seeded row from view: %v", err)
			}
			if fullName != "Ada Lovelace" || parentLabel != "seed-parent" {
				t.Fatalf("seeded view row = (%q, %q), want (Ada Lovelace, seed-parent)", fullName, parentLabel)
			}

			// 2. Trigger did NOT double-fire when rows were cloned from template.
			var auditBefore int
			if err := db.QueryRow("SELECT COUNT(*) FROM audit_log").Scan(&auditBefore); err != nil {
				t.Fatalf("count audit_log before insert: %v", err)
			}
			if auditBefore != 1 {
				t.Fatalf("audit_log before insert = %d, want 1 (trigger fired twice during clone?)", auditBefore)
			}

			// 3. Foreign key constraint is enforced in the cloned database.
			if _, err := db.Exec("INSERT INTO children (id, parent_id, first_name, last_name) VALUES (99, 999, 'Bad', 'FK')"); err == nil {
				t.Fatal("expected foreign key violation for nonexistent parent_id=999, got nil")
			}

			// 4. Insert a new row in THIS test database: generated column
			// computes, trigger fires, AND view reads from THIS test DB
			// (not the template database).
			if _, err := db.Exec("INSERT INTO children (id, parent_id, first_name, last_name) VALUES (2, 1, 'Grace', 'Hopper')"); err != nil {
				t.Fatalf("insert second child: %v", err)
			}

			var secondFull string
			if err := db.QueryRow("SELECT full_name FROM active_children WHERE id = 2").Scan(&secondFull); err != nil {
				t.Fatalf("view did not see row inserted into test database (still pointing at template?): %v", err)
			}
			if secondFull != "Grace Hopper" {
				t.Fatalf("second full_name = %q, want Grace Hopper", secondFull)
			}

			var auditAfter int
			if err := db.QueryRow("SELECT COUNT(*) FROM audit_log").Scan(&auditAfter); err != nil {
				t.Fatalf("count audit_log after insert: %v", err)
			}
			if auditAfter != 2 {
				t.Fatalf("audit_log after insert = %d, want 2 (cloned trigger did not fire)", auditAfter)
			}

			// 5. A sibling test database cloned from the same template must NOT
			// see Grace Hopper.
			sibling := tjotest.New(t,
				tjotest.WithDatabase(dsn),
				func(g *tjo.Tjo) { g.Migrations = migs },
			)
			var siblingCount int
			if err := sibling.Data.DB.Pool.QueryRow("SELECT COUNT(*) FROM active_children").Scan(&siblingCount); err != nil {
				t.Fatalf("sibling view count: %v", err)
			}
			if siblingCount != 1 {
				t.Fatalf("sibling active_children count = %d, want 1", siblingCount)
			}
		})
	}
}

func TestWithDatabaseEmptyForcesSQLiteEvenWhenEnvSet(t *testing.T) {
	t.Setenv("TJOTEST_DATABASE_URL", "postgres://invalid:invalid@127.0.0.1:1/nope")
	app := tjotest.New(t, tjotest.WithDatabase(""))
	if got := strings.ToLower(app.Config.Database.Type); got != "sqlite" {
		t.Fatalf("DATABASE_TYPE = %q, want sqlite", got)
	}
}

func TestWithDatabaseEnvVarIsPickedUp(t *testing.T) {
	dsn := os.Getenv("TJO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TJO_TEST_POSTGRES_DSN is not set")
	}
	t.Setenv("TJOTEST_DATABASE_URL", dsn)
	app := tjotest.New(t)
	if got := strings.ToLower(app.Config.Database.Type); got != "postgres" {
		t.Fatalf("DATABASE_TYPE = %q, want postgres", got)
	}
}
