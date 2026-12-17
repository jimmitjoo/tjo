package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/core"
)

// inProject runs fn with the CLI configured for a project that has been
// generated and never started: the skeleton's data/models.go is there, and
// none of the directories the application creates on its first run.
func inProject(t *testing.T, dbType string, fn func(root string)) {
	t.Helper()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	models := "package data\n\ntype Models struct {\n}\n\nfunc New(db any) Models {\n\treturn Models{\n\t}\n}\n"
	if err := os.WriteFile(filepath.Join(root, "data", "models.go"), []byte(models), 0o644); err != nil {
		t.Fatal(err)
	}
	previous := cfg
	cfg = &core.CLIConfig{RootPath: root, DBType: dbType}
	t.Cleanup(func() { cfg = previous })

	fn(root)
}

// TestMakeModelInAFreshProject: make model exited 1 in every new project. A
// project that has not run yet has no migrations directory, and there was no
// migration template for sqlite at all, which is the database `tjo new -d
// sqlite` sets up. mariadb failed the same way, because the template name was
// built from the driver name and not from the dialect it shares with mysql.
//
// The model file was written before the migration failed, so the second
// attempt stopped on "already exists".
func TestMakeModelInAFreshProject(t *testing.T) {
	for _, dbType := range []string{"sqlite", "sqlite3", "postgres", "pgx", "mysql", "mariadb"} {
		t.Run(dbType, func(t *testing.T) {
			inProject(t, dbType, func(root string) {
				if err := doModel("Widget"); err != nil {
					t.Fatalf("make model failed: %v", err)
				}

				if _, err := os.Stat(filepath.Join(root, "data", "widget.go")); err != nil {
					t.Errorf("no model file: %v", err)
				}
				if models, _ := os.ReadFile(filepath.Join(root, "data", "models.go")); !strings.Contains(string(models), "Widgets WidgetModel") {
					t.Errorf("the model was not added to models.go:\n%s", models)
				}
				for _, direction := range []string{"up", "down"} {
					files, _ := filepath.Glob(filepath.Join(root, "migrations", "*_create_widgets_table.*."+direction+".sql"))
					if len(files) != 1 {
						t.Fatalf("%d %s migrations, want 1", len(files), direction)
					}
					content, err := os.ReadFile(files[0])
					if err != nil {
						t.Fatal(err)
					}
					if !strings.Contains(string(content), "widgets") || strings.Contains(string(content), "TABLENAME") {
						t.Errorf("%s migration does not name the table:\n%s", direction, content)
					}
				}
			})
		})
	}
}

// TestMakeMigrationForEveryDatabase: the same missing templates, reached
// through make migration.
func TestMakeMigrationForEveryDatabase(t *testing.T) {
	for _, dbType := range []string{"sqlite", "sqlite3", "postgres", "pgx", "mysql", "mariadb"} {
		t.Run(dbType, func(t *testing.T) {
			inProject(t, dbType, func(root string) {
				if err := doMigration("add_things"); err != nil {
					t.Fatalf("make migration failed: %v", err)
				}
			})
		})
	}
}

// TestGeneratorsRefuseAProjectOnAnOlderFramework: generated code is written
// for the framework version this binary pins and compiled against whichever
// the project has. A CLI one release ahead ran make model in a v0.14.0
// project, exited 0, and left a data package that did not build ("undefined:
// DB"), with nothing connecting the two.
func TestGeneratorsRefuseAProjectOnAnOlderFramework(t *testing.T) {
	const pinned = "v0.15.0"

	cases := []struct {
		name    string
		goMod   string
		refused bool
	}{
		{"older", "module app\n\nrequire github.com/jimmitjoo/tjo v0.14.0\n", true},
		{"older, in a block", "module app\n\nrequire (\n\tgithub.com/jimmitjoo/tjo v0.14.0\n\tgithub.com/jimmitjoo/tjo/email v0.15.0\n)\n", true},
		{"same", "module app\n\nrequire github.com/jimmitjoo/tjo v0.15.0\n", false},
		// A newer project is the project's business: this binary cannot know
		// what changed after it was built.
		{"newer", "module app\n\nrequire github.com/jimmitjoo/tjo v0.16.2\n", false},
		{"v0.9 is older than v0.15", "module app\n\nrequire github.com/jimmitjoo/tjo v0.9.0\n", true},
		// A replace says nothing about the code it points at. This is how CI
		// and a checkout of the framework build.
		{"replaced", "module app\n\nrequire github.com/jimmitjoo/tjo v0.14.0\n\nreplace github.com/jimmitjoo/tjo => ../tjo\n", false},
		{"only a submodule", "module app\n\nrequire github.com/jimmitjoo/tjo/email v0.14.0\n", false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte(c.goMod), 0o644); err != nil {
				t.Fatal(err)
			}

			err := requireFrameworkAtLeast(root, pinned)
			if c.refused && (err == nil || !strings.Contains(err.Error(), pinned) || !strings.Contains(err.Error(), "go get")) {
				t.Errorf("err = %v, want a refusal that names %s and the way out", err, pinned)
			}
			if !c.refused && err != nil {
				t.Errorf("refused: %v", err)
			}
		})
	}

	t.Run("no go.mod", func(t *testing.T) {
		if err := requireFrameworkAtLeast(t.TempDir(), pinned); err != nil {
			t.Errorf("refused a directory without a go.mod: %v", err)
		}
	})

	// The guard is on the generators that write Go against the framework, and
	// not on the ones that do not.
	t.Run("wired into make", func(t *testing.T) {
		root := t.TempDir()
		previous := cfg
		cfg = &core.CLIConfig{RootPath: root, DBType: "sqlite"}
		t.Cleanup(func() { cfg = previous })
		if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module app\n\nrequire github.com/jimmitjoo/tjo v0.0.1\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := doMake("model", "Widget"); err == nil || !strings.Contains(err.Error(), "v0.0.1") {
			t.Errorf("make model in a project on v0.0.1: err = %v, want a refusal naming the project's version", err)
		}
		if _, err := os.Stat(filepath.Join(root, "data")); err == nil {
			t.Error("make model wrote files before refusing")
		}
		if err := doMake("migration", "add_things"); err != nil {
			t.Errorf("make migration writes SQL and was refused: %v", err)
		}
	})
}

// TestAuthMigrationsHaveTheColumnsTheTokenModelWrites: the PostgreSQL auth
// migration and the Token model call the column first_name, and the MySQL and
// SQLite migrations called it name. Inserting a token, which is what "remember
// me" and every API token do, failed on both with an unknown column.
func TestAuthMigrationsHaveTheColumnsTheTokenModelWrites(t *testing.T) {
	model, err := templateFS.ReadFile("templates/data/token.go.txt")
	if err != nil {
		t.Fatal(err)
	}
	columns := regexp.MustCompile("`db:\"([a-z_]+)").FindAllStringSubmatch(string(model), -1)
	if len(columns) < 5 {
		t.Fatalf("found only %d db tags in the token model", len(columns))
	}

	for _, dialect := range []string{"postgres", "mysql", "sqlite"} {
		migration, err := templateFS.ReadFile("templates/migrations/auth_tables." + dialect + ".up.sql")
		if err != nil {
			t.Fatal(err)
		}
		// From the tokens table to the end of its statement.
		create := regexp.MustCompile("(?is)create table[^;]*tokens[^;]*;").FindString(string(migration))
		if create == "" {
			t.Fatalf("%s: no tokens table", dialect)
		}
		for _, c := range columns {
			if !regexp.MustCompile(`(?m)^\s*[\x60"]?` + c[1] + `[\x60"]?\s`).MatchString(create) {
				t.Errorf("%s: the tokens table has no %s column, which the model writes", dialect, c[1])
			}
		}
	}
}
