// Package tjotest builds a real tjo application inside a test and sends
// requests through its router.
//
// The framework's own rule is to test through the router: a fix verified at
// the function it changed was defeated more than once by a middleware mounted
// two lines earlier. Applications had no way to follow it, because tjo.New
// needed a directory and a .env on disk, so the generated handler tests were
// skipped and the ones that ran called handlers directly (issue #96).
//
//	app := tjotest.New(t)
//	app.Router().Get("/things", h.Things)
//	res := app.Get("/things")
//
// Each App has its own temporary root, an SQLite database in it, the in-memory
// session store, and fakes for mail and SMS. Its configuration is passed to
// the application as a value (tjo.Tjo.Env), not set in the process
// environment, so tests may call t.Parallel(). A test that sets variables of
// its own with t.Setenv cannot, by Go's rules for t.Setenv.
//
// # What is on the request path
//
// The router is the one tjo.New builds, so a request passes everything the
// framework mounts on it, in the order production has them: request ID,
// logging, panic recovery, the session, cross-origin protection and CSRF.
// After those come the routes the test mounts.
//
// Views are the application's own. A test runs in its package's directory, so
// New looks upward from there for go.mod and reads the views directory beside
// it. Views set through an Option, such as the file system the application
// embeds, take precedence. A view that fails to render fails the test.
//
// # What is not
//
// The application's routes file. In the skeleton, routes() is a method of the
// application type in package main: it mounts the security headers and CORS
// middleware, the application's own middleware and every route, and a test in
// package handlers cannot call it. Such a test mounts the handler itself, and
// what it proves is the handler behind the framework's middleware, not behind
// the application's. To have those on the path too, test from package main
// and let routes() mount everything on the test application's router:
//
//	func TestHome(t *testing.T) {
//		app := tjotest.New(t)
//		a := &application{
//			App:        app.Tjo,
//			Handlers:   &handlers.Handlers{App: app.Tjo},
//			Middleware: &middleware.Middleware{App: app.Tjo},
//		}
//		a.routes()
//
//		res := app.Get("/")
//	}
//
// Call routes() before mounting anything else: chi refuses middleware once a
// router has a route.
//
// The application's migrations. They are run when given through an Option,
// and not looked for on disk: migrations written for PostgreSQL or MySQL do
// not run on the SQLite database a test application uses by default. Pass
// WithDatabase(dsn) or set TJOTEST_DATABASE_URL to give each test a fresh
// PostgreSQL, MySQL, or MariaDB database cloned from a migrated template
// built once per (server, migrations hash). Store tables created lazily at
// runtime (jobs, cache, payments, etc.) are created per test database on
// demand rather than in the template.
//
// The application's .env. Configuration comes from the environment of the
// test process and from what New sets.
//
// Mail and SMS providers. Both are replaced by fakes that record what was
// sent; see Mails and Texts.
package tjotest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo"
)

// App is a started application and a client for it that keeps cookies
// between requests, as a browser would.
type App struct {
	*tjo.Tjo

	t       testing.TB
	cookies map[string]*http.Cookie

	shutdown    sync.Once
	shutdownErr error

	mu         sync.Mutex
	mails      []tjo.MailMessage
	texts      []Text
	dispatched []any

	clock *fakeClock
}

// Text is one SMS the application sent.
type Text struct {
	To      string
	Message string
	Unicode bool
}

// Option adjusts the application before tjo.New runs, for instance to give it
// the views or migrations the real one embeds: WithMigrations, WithViews, or
// any tjo.Option converted, tjotest.Option(tjo.WithModules(...)).
type Option func(*tjo.Tjo)

// WithMigrations gives the application its migrations, which New runs
// against the fresh database, as tjo.WithMigrations does for the real one.
func WithMigrations(fsys fs.FS) Option { return Option(tjo.WithMigrations(fsys)) }

// WithEnv sets the configuration variable key to value on top of the
// settings New gives the application and those of earlier Options, which
// stay: an override of one setting, without touching the process
// environment. A later WithEnv for the same key wins.
func WithEnv(key, value string) Option {
	return func(g *tjo.Tjo) {
		//lint:ignore SA1019 chains the lookup an earlier Option set; Getenv would call this one back.
		prev := g.Env
		tjo.WithEnv(func(k string) (string, bool) {
			if k == key {
				return value, true
			}
			if prev != nil {
				return prev(k)
			}
			return "", false
		})(g)
	}
}

// WithViews gives the application its views, as tjo.WithViews does for the
// real one. Without it, New uses the module's views directory when it finds
// one.
func WithViews(fsys fs.FS) Option { return Option(tjo.WithViews(fsys)) }

// New builds and returns an application, and shuts it down when the test
// ends. Migrations given through an Option are run against the fresh database.
//
// Environment variables set with t.Setenv before New take part, except those
// New sets itself: the database, session, key and debug settings.
func New(t testing.TB, opts ...Option) *App {
	t.Helper()

	root := t.TempDir()
	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}

	// Passed as the application's Env rather than set in the process
	// environment, so applications in parallel tests do not see each other's
	// settings. Variables a test sets with t.Setenv still take part, except
	// these.
	settings := map[string]string{
		"APP_NAME":        "tjotest",
		"DEBUG":           "false",
		"KEY":             hex.EncodeToString(key),
		"SESSION_TYPE":    "cookie",
		"COOKIE_NAME":     "tjotest",
		"COOKIE_LIFETIME": "60",
		"COOKIE_SECURE":   "false",
		"CACHE":           "",
		// A file, not :memory:. database/sql pools connections and each
		// in-memory SQLite connection is a separate, empty database.
		"DATABASE_TYPE": "sqlite",
		"TJOTEST_DSN":   "",
		"DATABASE_NAME": filepath.Join(root, "test.db"),
	}

	app := &App{Tjo: &tjo.Tjo{}, t: t, cookies: map[string]*http.Cookie{}}
	app.clock = &fakeClock{}
	tjo.WithClock(app.clock.now)(app.Tjo)
	tjo.WithEnv(func(key string) (string, bool) {
		if v, ok := settings[key]; ok {
			return v, true
		}
		return os.LookupEnv(key)
	})(app.Tjo)
	for _, opt := range opts {
		if opt != nil {
			opt(app.Tjo)
		}
	}
	// An Option configures app.Tjo in place, so what it set is read back from
	// the fields until v0.25.0 gives Option a type of its own.
	//lint:ignore SA1019 reads what an Option set, see above.
	migrations := app.Migrations

	migratedByTemplate := false
	if dsn, _ := app.Getenv(databaseURLEnv); strings.TrimSpace(dsn) != "" {
		dbSettings, cloned := provisionDatabase(t, dsn, migrations)
		for k, v := range dbSettings {
			settings[k] = v
		}
		migratedByTemplate = cloned
	}

	// The root is an empty temporary directory, so left alone New would look
	// for views in it and find none.
	//lint:ignore SA1019 reads what an Option set, see above.
	if app.Views == nil {
		if views, ok := moduleViews(); ok {
			tjo.WithViews(views)(app.Tjo)
		}
	}

	//lint:ignore SA1019 initializes the app.Tjo the Options configured, see above.
	if err := app.Tjo.New(root, fakeMail{app}, fakeSMS{app}); err != nil {
		t.Fatalf("tjotest: %v", err)
	}
	// The error used to be discarded, and had to be: Shutdown returned "job
	// manager is not running" for every application that had not served.
	// Now an error here is the application's own, a module that could not
	// stop or a connection that would not close, and a test should know.
	t.Cleanup(func() {
		if err := app.Shutdown(context.Background()); err != nil {
			t.Errorf("tjotest: shutting the application down: %v", err)
		}
	})

	// A view that fails to render fails the test. The handlers tjo generates
	// log the error and return, and the response is then a 200 with an empty
	// body, which a test asserting on the status passes over. A test that
	// means to exercise a rendering failure sets OnError back to nil.
	app.HTTP.Render.OnError = func(view string, err error) {
		t.Errorf("tjotest: rendering the view %q: %v", view, err)
	}

	// Every event dispatched through app.Events, for Dispatched.
	app.Events.Observe(func(e any) {
		app.mu.Lock()
		app.dispatched = append(app.dispatched, e)
		app.mu.Unlock()
	})

	// Migrate, not MigrateUp: an application that has no migrations yet has
	// a directory holding only .gitkeep, which MigrateUp reports as an error.
	// Skip when the database was already cloned from a migrated template (#401).
	if migrations != nil && !migratedByTemplate {
		if err := app.Migrate(t.Context()); err != nil {
			t.Fatalf("tjotest: migrations: %v", err)
		}
	}

	return app
}

// Shutdown stops the application: its job workers, scheduler, modules,
// session store and database. New arranges for it to run when the test ends.
// A test may also call it itself; the application is stopped once, and every
// later call, the cleanup's included, returns what the first one did.
func (a *App) Shutdown(ctx context.Context) error {
	a.shutdown.Do(func() { a.shutdownErr = a.Tjo.Shutdown(ctx) })
	return a.shutdownErr
}

// moduleViews returns the views directory of the module the test runs in:
// the one beside the nearest go.mod at or above the working directory, which
// for `go test` is the directory of the package under test.
func moduleViews() (fs.FS, bool) {
	dir, err := os.Getwd()
	if err != nil {
		return nil, false
	}

	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			views := filepath.Join(dir, "views")
			if info, err := os.Stat(views); err == nil && info.IsDir() {
				return os.DirFS(views), true
			}
			return nil, false
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return nil, false
		}
		dir = parent
	}
}

// Router is the application's router, with every framework middleware on it.
func (a *App) Router() *chi.Mux { return a.HTTP.Router }

// Get requests path.
func (a *App) Get(path string) *httptest.ResponseRecorder {
	return a.Do(httptest.NewRequest(http.MethodGet, path, nil))
}

// Post submits form to path with the session's CSRF token, the way a form
// rendered by the application would.
func (a *App) Post(path string, form url.Values) *httptest.ResponseRecorder {
	if form == nil {
		form = url.Values{}
	}
	form.Set("csrf_token", a.CSRFToken())

	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return a.Do(req)
}

// Do sends req through the router with the cookies earlier responses set.
func (a *App) Do(req *http.Request) *httptest.ResponseRecorder {
	for _, c := range a.cookies {
		req.AddCookie(c)
	}

	res := httptest.NewRecorder()
	a.HTTP.Router.ServeHTTP(res, req)

	for _, c := range res.Result().Cookies() {
		if c.MaxAge < 0 {
			delete(a.cookies, c.Name)
		} else {
			a.cookies[c.Name] = c
		}
	}
	return res
}

// CSRFToken returns the CSRF token of the session the client holds now,
// starting a session if it has none yet.
//
// It is read from the session every time, the way a rendered form gets it,
// and never remembered. An application rotates the token when the session's
// identity changes, and the generated login handler does, so a remembered
// one is refused from the first POST after a login. The X-CSRF-Token response
// header is no better a source: the middleware writes it before the handler
// runs, so the response to the request that rotates carries the old token.
func (a *App) CSRFToken() string {
	token := a.sessionToken()
	if token == "" {
		// No session yet. Any request through the router starts one, and the
		// CSRF middleware puts a token in it.
		a.Get("/")
		token = a.sessionToken()
	}
	if token == "" {
		a.t.Fatal("tjotest: the session holds no CSRF token after a request through the router")
	}
	return token
}

// sessionToken reads the CSRF token from the session the kept cookie names.
func (a *App) sessionToken() string {
	cookie := a.cookies[a.HTTP.Session.Cookie.Name]
	if cookie == nil {
		return ""
	}
	ctx, err := a.HTTP.Session.Load(context.Background(), cookie.Value)
	if err != nil {
		return ""
	}
	// The key csrf.go stores it under, which render.go reads the same way.
	return a.HTTP.Session.GetString(ctx, "_csrf_token")
}

// Mails returns the mail the application has sent, in order.
func (a *App) Mails() []tjo.MailMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]tjo.MailMessage(nil), a.mails...)
}

// Texts returns the SMS the application has sent, in order.
func (a *App) Texts() []Text {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Text(nil), a.texts...)
}

// fakeMail is the application's Mailer. It is a module so that it is in place
// before anything else can send.
type fakeMail struct{ app *App }

func (f fakeMail) Name() string                       { return "email" }
func (f fakeMail) Shutdown(ctx context.Context) error { return nil }

func (f fakeMail) Initialize(app *tjo.Tjo) error {
	app.Background.Mail = f
	return nil
}

func (f fakeMail) Send(_ context.Context, msg tjo.MailMessage) error {
	f.app.mu.Lock()
	defer f.app.mu.Unlock()
	f.app.mails = append(f.app.mails, msg)
	return nil
}

// fakeSMS is the application's SMS sender, by the same mechanism.
type fakeSMS struct{ app *App }

func (f fakeSMS) Name() string                       { return "sms" }
func (f fakeSMS) Shutdown(ctx context.Context) error { return nil }

func (f fakeSMS) Initialize(app *tjo.Tjo) error {
	app.Background.SMS = f
	return nil
}

func (f fakeSMS) Send(to, message string, unicode bool) error {
	f.app.mu.Lock()
	defer f.app.mu.Unlock()
	f.app.texts = append(f.app.texts, Text{To: to, Message: message, Unicode: unicode})
	return nil
}
