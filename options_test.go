package tjo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jimmitjoo/tjo/clock"
)

// optionEnv is a whole configuration, as WithEnv gives it, so nothing comes
// from .env or the process.
func optionEnv(extra map[string]string) func(string) (string, bool) {
	settings := map[string]string{
		"APP_NAME": "FromOption", "DEBUG": "false", "PORT": "4000",
		"SESSION_TYPE": "cookie", "COOKIE_NAME": "tjo", "COOKIE_LIFETIME": "1440",
		"DATABASE_TYPE": "", "CACHE": "", "RENDERER": "go",
		"KEY": "12345678901234567890123456789012",
	}
	for k, v := range extra {
		settings[k] = v
	}
	return func(key string) (string, bool) {
		v, ok := settings[key]
		return v, ok
	}
}

// tjo.New takes the views, migrations, environment, clock and modules as
// options, each doing what the field it replaces did before (#178).
func TestNewTakesItsSettingsAsOptions(t *testing.T) {
	// The process says otherwise: WithEnv means none of it is read.
	t.Setenv("APP_NAME", "FromProcess")
	t.Setenv("ONLY_IN_PROCESS", "x")

	frozen := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	migrations := fstest.MapFS{"0001_init.up.sql": {Data: []byte("SELECT 1;")}}
	first, second := &testModule{name: "first"}, &testModule{name: "second"}

	g, err := New(t.TempDir(),
		WithEnv(optionEnv(nil)),
		WithViews(fstest.MapFS{"home.html": {Data: []byte(`from the option`)}}),
		WithMigrations(migrations),
		WithClock(func() time.Time { return frozen }),
		WithModules(first),
		WithModules(second),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Shutdown(context.Background()) })

	if g.AppName != "FromOption" {
		t.Errorf("AppName = %q, want the option's", g.AppName)
	}
	if v, ok := g.Getenv("APP_NAME"); v != "FromOption" || !ok {
		t.Errorf("Getenv(APP_NAME) = %q, %v", v, ok)
	}
	if v, ok := g.Getenv("ONLY_IN_PROCESS"); ok {
		t.Errorf("Getenv read the process: %q", v)
	}
	if got := g.Now(); !got.Equal(frozen) {
		t.Errorf("Now = %v, want the option's clock", got)
	}
	if !first.initCalled || !second.initCalled {
		t.Errorf("modules initialized: first %v, second %v", first.initCalled, second.initCalled)
	}
	if names := g.Modules.Names(); strings.Join(names, ",") != "first,second" {
		t.Errorf("modules = %v, want both, in order", names)
	}
	if _, err := g.Migrations.Open("0001_init.up.sql"); err != nil {
		t.Errorf("migrations: %v", err)
	}

	var inRequest time.Time
	g.HTTP.Router.Get("/page", func(w http.ResponseWriter, r *http.Request) {
		inRequest = clock.Now(r.Context())
		if err := g.HTTP.Render.Page(w, r, "home", nil); err != nil {
			t.Errorf("Page(home): %v", err)
		}
	})
	w := httptest.NewRecorder()
	g.HTTP.Router.ServeHTTP(w, httptest.NewRequest("GET", "/page", nil))
	if got := w.Body.String(); got != "from the option" {
		t.Errorf("page = %q, want the option's views", got)
	}
	if !inRequest.Equal(frozen) {
		t.Errorf("the request's clock = %v, want the option's", inRequest)
	}
}

// An option given nil leaves the default, as a nil field did; a later
// option replaces an earlier one.
func TestNewOptionsNilIsTheDefaultAndTheLastWins(t *testing.T) {
	setEnvOnly(t)
	t.Setenv("ONLY_IN_PROCESS", "x")

	g, err := New(t.TempDir(),
		WithEnv(optionEnv(map[string]string{"APP_NAME": "Earlier"})),
		WithEnv(nil),
		WithClock(nil),
		WithViews(nil),
		WithMigrations(nil),
		WithModules(),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Shutdown(context.Background()) })

	if g.AppName != "FromEnv" {
		t.Errorf("AppName = %q, want the process's: WithEnv(nil) is the default", g.AppName)
	}
	if v, ok := g.Getenv("ONLY_IN_PROCESS"); v != "x" || !ok {
		t.Errorf("Getenv without WithEnv = %q, %v, want the process's", v, ok)
	}
	if got := g.Now(); time.Since(got) > time.Minute || time.Until(got) > time.Minute {
		t.Errorf("Now without WithClock = %v, want the real time", got)
	}
	if g.Views == nil || g.Migrations == nil {
		t.Error("nil views or migrations: want RootPath's, as before")
	}
}

// Getenv and Now answer before New too, on an application built the old
// way, and on none at all, so a handler can call them whatever built the
// app, and a unit test that leaves it nil does not panic.
func TestGetenvAndNowOnAnyApplication(t *testing.T) {
	t.Setenv("TJO_GETENV_PROBE", "yes")
	var none *Tjo
	if v, ok := none.Getenv("TJO_GETENV_PROBE"); v != "yes" || !ok {
		t.Errorf("nil Getenv = %q, %v", v, ok)
	}
	if got := none.Now(); time.Since(got) > time.Minute {
		t.Errorf("nil Now = %v", got)
	}
	var g Tjo
	if v, ok := g.Getenv("TJO_GETENV_PROBE"); v != "yes" || !ok {
		t.Errorf("Getenv = %q, %v", v, ok)
	}
	if _, ok := g.Getenv("TJO_GETENV_UNSET_PROBE"); ok {
		t.Error("Getenv reports an unset variable as set")
	}
	if got := g.Now(); time.Since(got) > time.Minute {
		t.Errorf("Now = %v", got)
	}
}

// The deprecated method also registers modules a WithModules option put on
// the application before it, ahead of the ones it is passed, so a caller that
// still calls the method, such as tjotest, does not lose them.
func TestTheMethodNewRegistersModulesFromWithModules(t *testing.T) {
	g := &Tjo{}
	WithEnv(optionEnv(nil))(g)
	first, second := &testModule{name: "first"}, &testModule{name: "second"}
	WithModules(first)(g)
	if err := g.New(t.TempDir(), second); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Shutdown(context.Background()) })
	if !first.initCalled || !second.initCalled {
		t.Fatalf("initialized: first %v, second %v", first.initCalled, second.initCalled)
	}
	if got := g.Modules.Names(); len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Errorf("Modules.Names() = %v, want [first second]", got)
	}
	if len(g.modules) != 0 {
		t.Errorf("g.modules = %v after New, want it drained", g.modules)
	}
}
