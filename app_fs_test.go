package tjo

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jimmitjoo/tjo/render"
)

// setEnvOnly configures an application through the environment alone, the way
// systemd or a container does, with no .env anywhere.
func setEnvOnly(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{
		"APP_NAME": "FromEnv", "DEBUG": "false", "PORT": "4000",
		"SESSION_TYPE": "cookie", "COOKIE_NAME": "tjo", "COOKIE_LIFETIME": "1440",
		"DATABASE_TYPE": "", "CACHE": "", "RENDERER": "jet",
		"KEY": "12345678901234567890123456789012",
	} {
		t.Setenv(k, v)
	}
}

// TestNewLeavesTheDirectoryAlone covers issue #95. New created nine folders
// and an empty .env in its root, then failed without that .env even when the
// environment already held every variable. An application could not start on
// a read-only root filesystem or from its binary alone.
func TestNewLeavesTheDirectoryAlone(t *testing.T) {
	setEnvOnly(t)
	dir := t.TempDir()

	g := &Tjo{}
	if err := g.New(dir); err != nil {
		t.Fatalf("New() from an empty directory: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("New created %s", e.Name())
	}
}

// TestNewReadsViewsFromAFileSystem: views compiled into the binary, so a
// deploy does not have to ship them beside it.
func TestNewReadsViewsFromAFileSystem(t *testing.T) {
	setEnvOnly(t)

	g := &Tjo{Views: fstest.MapFS{
		"layouts/base.jet": {Data: []byte(`<main>{{ yield body() }}</main>`)},
		"home.jet":         {Data: []byte(`{{ extends "./layouts/base.jet" }}{{ block body() }}from the binary{{ end }}`)},
		"home.page.tmpl":   {Data: []byte(`go template from the binary`)},
	}}
	if err := g.New(t.TempDir()); err != nil {
		t.Fatal(err)
	}

	// Through the router: rendering reads the session, which only the
	// router's middleware puts in the request.
	g.HTTP.Router.Get("/jet", func(w http.ResponseWriter, r *http.Request) {
		if err := g.HTTP.Render.JetPage(w, r, "home", nil, nil); err != nil {
			t.Errorf("JetPage: %v", err)
		}
	})
	g.HTTP.Router.Get("/go", func(w http.ResponseWriter, r *http.Request) {
		if err := g.HTTP.Render.GoPage(w, r, "home", &render.TemplateData{}); err != nil {
			t.Errorf("GoPage: %v", err)
		}
	})

	for url, want := range map[string]string{"/jet": "<main>from the binary</main>", "/go": "go template from the binary"} {
		w := httptest.NewRecorder()
		g.HTTP.Router.ServeHTTP(w, httptest.NewRequest("GET", url, nil))
		if got := w.Body.String(); got != want {
			t.Errorf("%s rendered %q, want %q", url, got, want)
		}
	}
}

// TestMigrationsRunFromAFileSystem: migrations compiled into the binary.
func TestMigrationsRunFromAFileSystem(t *testing.T) {
	dir := t.TempDir()
	g := &Tjo{RootPath: dir, Migrations: fstest.MapFS{
		"1_widgets.up.sql":   {Data: []byte(`CREATE TABLE widgets (id INTEGER PRIMARY KEY);`)},
		"1_widgets.down.sql": {Data: []byte(`DROP TABLE widgets;`)},
	}}

	path := filepath.Join(dir, "app.db")
	if err := g.MigrateUp("sqlite://" + path); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO widgets (id) VALUES (1)`); err != nil {
		t.Errorf("the migration did not run: %v", err)
	}
}

// TestMissingSQLiteDirectoryIsNamed: New no longer creates RootPath/data, and
// SQLite's own error for a missing directory says only "unable to open
// database file".
func TestMissingSQLiteDirectoryIsNamed(t *testing.T) {
	setEnvOnly(t)
	t.Setenv("DATABASE_TYPE", "sqlite")
	t.Setenv("DATABASE_NAME", "app.db")

	dir := t.TempDir()
	err := (&Tjo{}).New(dir)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(dir, "data")) {
		t.Fatalf("New() = %v, want an error naming %s", err, filepath.Join(dir, "data"))
	}

	if err := os.Mkdir(filepath.Join(dir, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	g := &Tjo{}
	if err := g.New(dir); err != nil {
		t.Fatalf("New() with the directory present: %v", err)
	}
	g.Data.DB.Pool.Close()

	// A file: URI is the application's own path, and is not checked.
	t.Setenv("DATABASE_NAME", "file:"+filepath.Join(t.TempDir(), "uri.db"))
	g = &Tjo{}
	if err := g.New(t.TempDir()); err != nil {
		t.Fatalf("New() with a file: DSN: %v", err)
	}
	g.Data.DB.Pool.Close()
}
