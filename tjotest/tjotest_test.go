package tjotest_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/tjotest"
)

// A session value written by a POST and read by a later GET proves the whole
// path: the router's session middleware, the cookie the client kept, and the
// CSRF token the POST carried.
func TestRequestsGoThroughTheRouterWithASession(t *testing.T) {
	app := tjotest.New(t)
	app.Router().Post("/name", func(w http.ResponseWriter, r *http.Request) {
		app.HTTP.Session.Put(r.Context(), "name", r.PostFormValue("name"))
		w.WriteHeader(http.StatusNoContent)
	})
	app.Router().Get("/name", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(app.HTTP.Session.GetString(r.Context(), "name")))
	})

	if res := app.Post("/name", url.Values{"name": {"Ada"}}); res.Code != http.StatusNoContent {
		t.Fatalf("POST answered %d: %s", res.Code, res.Body)
	}
	if got := app.Get("/name").Body.String(); got != "Ada" {
		t.Errorf("GET read %q from the session, want Ada", got)
	}
}

// Without the token the router refuses the POST, which only happens if the
// request really went through the CSRF middleware.
func TestPostWithoutTheTokenIsRefused(t *testing.T) {
	app := tjotest.New(t)
	app.Router().Post("/thing", func(w http.ResponseWriter, r *http.Request) {})

	if res := app.Do(httptest.NewRequest(http.MethodPost, "/thing", nil)); res.Code != http.StatusForbidden {
		t.Errorf("POST without a token answered %d, want 403", res.Code)
	}
}

func TestMailAndSMSAreCaptured(t *testing.T) {
	app := tjotest.New(t)
	app.Router().Get("/notify", func(w http.ResponseWriter, r *http.Request) {
		if err := app.Background.Mail.Send(r.Context(), tjo.MailMessage{To: "ada@example.com", Subject: "Hello"}); err != nil {
			t.Error(err)
		}
		if err := app.Background.SMS.Send("+4670000000", "Hello", false); err != nil {
			t.Error(err)
		}
	})

	app.Get("/notify")

	if mails := app.Mails(); len(mails) != 1 || mails[0].To != "ada@example.com" {
		t.Errorf("mails = %+v", mails)
	}
	if texts := app.Texts(); len(texts) != 1 || texts[0].To != "+4670000000" {
		t.Errorf("texts = %+v", texts)
	}
}

func TestMigrationsRunOnTheFreshDatabase(t *testing.T) {
	app := tjotest.New(t, tjotest.WithMigrations(fstest.MapFS{
		"1_things.up.sql":   {Data: []byte(`CREATE TABLE things (id INTEGER PRIMARY KEY);`)},
		"1_things.down.sql": {Data: []byte(`DROP TABLE things;`)},
	}))

	if _, err := app.Data.DB.Pool.Exec(`INSERT INTO things (id) VALUES (1)`); err != nil {
		t.Errorf("the migration did not run: %v", err)
	}
}

// TestPostAfterTheApplicationRotatesTheToken: the generated login handler
// renews the session and calls tjo.RotateCSRFToken, as it must, or the token
// minted for the anonymous session outlives it. The client kept the first
// token it ever saw, so the POST after a login was refused with 403, and so
// was every POST after that.
//
// The response header cannot be the source either. The CSRF middleware writes
// it before the handler runs, so the response to the request that rotates
// still carries the old token.
func TestPostAfterTheApplicationRotatesTheToken(t *testing.T) {
	app := tjotest.New(t)
	app.Router().Post("/login", func(w http.ResponseWriter, r *http.Request) {
		// What tjo make auth generates for a successful login.
		if err := app.HTTP.Session.RenewToken(r.Context()); err != nil {
			t.Error(err)
		}
		tjo.RotateCSRFToken(app.HTTP.Session, r)
		app.HTTP.Session.Put(r.Context(), "userID", 1)
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	app.Router().Post("/profile", func(w http.ResponseWriter, r *http.Request) {
		if app.HTTP.Session.GetInt(r.Context(), "userID") != 1 {
			t.Error("the session did not survive the rotation")
		}
		w.WriteHeader(http.StatusNoContent)
	})

	before := app.CSRFToken()
	if res := app.Post("/login", nil); res.Code != http.StatusSeeOther {
		t.Fatalf("login answered %d: %s", res.Code, res.Body)
	}

	for i := 1; i <= 2; i++ {
		if res := app.Post("/profile", nil); res.Code != http.StatusNoContent {
			t.Fatalf("POST %d after the rotation answered %d: %s", i, res.Code, res.Body)
		}
	}

	if app.CSRFToken() == before {
		t.Error("the token is the one from before the login, so the handler rotated nothing and this test proves nothing")
	}
}

// TestAnApplicationWithNoMigrationsYet: the skeleton embeds migrations/ with
// all:, and until the first tjo make migration the directory holds .gitkeep
// and nothing else. New passed that to MigrateUp, which answers "first .:
// file does not exist", and stopped the test with it: a new project could
// not be tested with the options its own main uses.
func TestAnApplicationWithNoMigrationsYet(t *testing.T) {
	app := tjotest.New(t, tjotest.WithMigrations(fstest.MapFS{".gitkeep": {}}))

	// The application is up: its database answers.
	if err := app.Data.DB.Pool.Ping(); err != nil {
		t.Error(err)
	}
}

// TestAMigrationThatFailsStopsTheTest: tolerating an empty directory must not
// turn into tolerating a broken one.
func TestAMigrationThatFailsStopsTheTest(t *testing.T) {
	rec := &fatalRecorder{TB: t}
	func() {
		defer func() {
			if r := recover(); r != nil && r != rec {
				panic(r)
			}
		}()
		tjotest.New(rec, tjotest.WithMigrations(fstest.MapFS{"1_broken.up.sql": {Data: []byte(`CREATE TABEL things;`)}}))
	}()

	if !strings.Contains(rec.fatal, "migrations") {
		t.Errorf("New with a migration the database refuses reported %q", rec.fatal)
	}
}

// fatalRecorder stands in for *testing.T where New is expected to give up.
// Fatalf has to stop the caller, as the real one does.
type fatalRecorder struct {
	testing.TB
	fatal string
}

func (r *fatalRecorder) Fatalf(format string, args ...any) {
	r.fatal = fmt.Sprintf(format, args...)
	panic(r)
}

// TestAViewThatCannotBeRenderedFailsTheTest: the handlers tjo make controller
// and tjo make auth generate log a rendering error and return. The response
// is then 200 with an empty body, and a test asserting on the status passed
// over a page that showed nothing. In a test the usual cause is the views
// not being where the application looks, which is the test's mistake to hear
// about, not the handler's to hide.
func TestAViewThatCannotBeRenderedFailsTheTest(t *testing.T) {
	rec := &recorder{TB: t}
	app := tjotest.New(rec)
	defer rec.runCleanups()

	app.Router().Get("/widgets", func(w http.ResponseWriter, r *http.Request) {
		// As generated.
		err := app.HTTP.Render.Page(w, r, "widgets/index", nil)
		if err != nil {
			app.Logging.Logger.Error(err.Error())
		}
	})

	res := app.Get("/widgets")

	if len(rec.errors) != 1 || !strings.Contains(rec.errors[0], "widgets/index") {
		t.Errorf("the handler answered %d with %d bytes, and the test was told %q, want an error naming the view",
			res.Code, res.Body.Len(), rec.errors)
	}
}

// TestViewsComeFromTheModuleUnderTest: the application's root is an empty
// temporary directory, so there were no views in it, and a handler that
// rendered one answered with an empty page. A handler test runs in the
// package's directory, inside the application's module, and that is where
// the views are.
func TestViewsComeFromTheModuleUnderTest(t *testing.T) {
	module := t.TempDir()
	for name, content := range map[string]string{
		"go.mod":                 "module myapp\n",
		"views/home.html":        `<h1>{{ .Data.Title }}</h1>`,
		"handlers/handlers.go":   "package handlers\n",
		"handlers/deep/.gitkeep": "",
	} {
		path := filepath.Join(module, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Where `go test ./handlers/...` runs a test.
	t.Chdir(filepath.Join(module, "handlers", "deep"))

	app := tjotest.New(t)
	app.Router().Get("/", func(w http.ResponseWriter, r *http.Request) {
		data := struct{ Title string }{Title: "Home"}
		if err := app.HTTP.Render.Page(w, r, "home", data); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	if res := app.Get("/"); res.Code != http.StatusOK || res.Body.String() != "<h1>Home</h1>" {
		t.Errorf("answered %d with %q, want the module's home view", res.Code, res.Body)
	}

	// Views given through an Option are the application's choice, and win.
	embedded := tjotest.New(t, tjotest.WithViews(fstest.MapFS{"home.html": {Data: []byte(`from the binary`)}}))
	embedded.Router().Get("/", func(w http.ResponseWriter, r *http.Request) {
		if err := embedded.HTTP.Render.Page(w, r, "home", nil); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	if got := embedded.Get("/").Body.String(); got != "from the binary" {
		t.Errorf("with Views set by an Option, rendered %q", got)
	}
}

// WithEnv sets one setting on top of tjotest's own, which stay: the app
// still runs on its temporary database, and a later WithEnv for the same
// key wins.
func TestWithEnvLayersOneSettingOverTheRest(t *testing.T) {
	app := tjotest.New(t,
		tjotest.WithEnv("APP_NAME", "first"),
		tjotest.WithEnv("TJOTEST_PROBE", "kept"),
		tjotest.WithEnv("APP_NAME", "layered"),
	)
	if app.AppName != "layered" {
		t.Errorf("AppName = %q, want the last WithEnv", app.AppName)
	}
	if v, _ := app.Getenv("TJOTEST_PROBE"); v != "kept" {
		t.Errorf("an earlier WithEnv for another key = %q, want kept", v)
	}
	if v, _ := app.Getenv("DATABASE_TYPE"); v != "sqlite" {
		t.Errorf("DATABASE_TYPE = %q: tjotest's own settings were replaced", v)
	}
	if err := app.Data.DB.Pool.Ping(); err != nil {
		t.Errorf("the temporary database: %v", err)
	}
}

// lifecycleModule records what the application did with it.
type lifecycleModule struct{ initialized, shutDown bool }

func (m *lifecycleModule) Name() string                   { return "lifecycle" }
func (m *lifecycleModule) Initialize(*tjo.Tjo) error      { m.initialized = true; return nil }
func (m *lifecycleModule) Shutdown(context.Context) error { m.shutDown = true; return nil }

// A module given as tjo.WithModules, which Option's doc names, is registered
// next to tjotest's fake mail and SMS, initialized, and shut down with the
// test. A nil Option is skipped, as tjo.New skips one.
func TestAModuleGivenAsAnOptionIsInitializedAndShutDown(t *testing.T) {
	mod := &lifecycleModule{}
	t.Run("app", func(t *testing.T) {
		app := tjotest.New(t, nil, tjotest.Option(tjo.WithModules(mod)))
		if !mod.initialized {
			t.Errorf("the module was not initialized; registered: %v", app.Modules.Names())
		}
		if app.GetModule("lifecycle") == nil {
			t.Errorf("GetModule(lifecycle) = nil; registered: %v", app.Modules.Names())
		}
	})
	if !mod.shutDown {
		t.Error("the module was not shut down when the test ended")
	}
}
