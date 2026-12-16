package main

import (
	"fmt"
	"go/format"
	"strings"
	"testing"
)

// The skeleton's routes.go up to v0.14.0, which mounted the security
// middleware itself.
const legacySkeletonRoutes = `package main

import (
	"net/http"
	"os"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/security"
)

func (a *application) routes() *chi.Mux {
	a.App.HTTP.Router.Use(security.SecureMiddleware(a.securityConfig()))

	// Public routes
	a.App.HTTP.Router.Get("/", a.Handlers.Home)

	return a.App.HTTP.Router
}
`

// The skeleton's routes.go once the framework mounts it (issue #93): no
// security import and no SecureMiddleware line to anchor on.
const skeletonRoutes = `package main

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

func (a *application) routes() *chi.Mux {
	// Public routes
	a.App.HTTP.Router.Get("/", a.Handlers.Home)

	return a.App.HTTP.Router
}
`

// TestAuthMiddlewareLandsAboveTheFirstRoute: make auth anchored on the
// SecureMiddleware line, which the skeleton no longer has once the framework
// mounts the security layer. A new CLI still meets old projects, so both
// layouts have to work, and in both the middleware must come before the first
// route or chi panics at start-up.
func TestAuthMiddlewareLandsAboveTheFirstRoute(t *testing.T) {
	for name, routes := range map[string]string{"legacy skeleton": legacySkeletonRoutes, "skeleton": skeletonRoutes} {
		t.Run(name, func(t *testing.T) {
			out, err := insertAuthMiddleware([]byte(routes))
			if err != nil {
				t.Fatal(err)
			}

			formatted, err := format.Source(out)
			if err != nil {
				t.Fatalf("output does not parse: %v\n%s", err, out)
			}
			if string(formatted) != string(out) {
				t.Errorf("output is not gofmt-clean:\n%s", out)
			}

			got := string(out)
			if !strings.Contains(got, `"github.com/jimmitjoo/tjo/i18n"`) {
				t.Error("i18n import missing")
			}
			remember := strings.Index(got, "a.App.HTTP.Router.Use(a.Middleware.CheckRemember)")
			firstRoute := strings.Index(got, "a.App.HTTP.Router.Get(")
			if remember < 0 || remember > firstRoute {
				t.Errorf("CheckRemember is missing or below the first route:\n%s", got)
			}
		})
	}

	t.Run("no anchor", func(t *testing.T) {
		routes := strings.Replace(skeletonRoutes, "// Public routes", "", 1)
		if _, err := insertAuthMiddleware([]byte(routes)); err == nil {
			t.Error("expected an error rather than a routes.go without the middleware")
		}
	})
}

// TestAuthRegistersTheEmailModule: the generated handlers send through
// app.Background.Mail, which the core no longer fills itself (issue #97).
func TestAuthRegistersTheEmailModule(t *testing.T) {
	const bootstrap = `package main

import (
	"log"
	"os"

	"github.com/jimmitjoo/tjo"
)

func initApplication() {
	// The skeleton lists the modules in a comment:
	//	email.NewModule()           app.Background.Mail
	path, _ := os.Getwd()
	app := &tjo.Tjo{}
	err := app.New(path%s)
	if err != nil {
		log.Fatal(err)
	}
}
`
	for name, c := range map[string]struct{ in, want string }{
		"no modules":    {"", "app.New(path, email.NewModule())"},
		"other modules": {", sms.NewModule()", "app.New(path, email.NewModule(), sms.NewModule())"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := registerEmailModule([]byte(fmt.Sprintf(bootstrap, c.in)))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(out), c.want) || !strings.Contains(string(out), `"github.com/jimmitjoo/tjo/email"`) {
				t.Errorf("got:\n%s", out)
			}
			if _, err := format.Source(out); err != nil {
				t.Errorf("does not parse: %v", err)
			}
			again, _ := registerEmailModule(out)
			if string(again) != string(out) {
				t.Error("registering twice changed the file")
			}
		})
	}

	// Registered already, in a call spread over lines: left alone, not
	// registered a second time.
	spread := fmt.Sprintf(bootstrap, ",\n\t\tsms.NewModule(),\n\t\temail.NewModule(),\n\t")
	if out, err := registerEmailModule([]byte(spread)); err != nil || string(out) != spread {
		t.Errorf("a registration over several lines was not recognised:\n%s", out)
	}

	if _, err := registerEmailModule([]byte("package main\n")); err == nil {
		t.Error("expected an error for a bootstrap.go without app.New")
	}
}
