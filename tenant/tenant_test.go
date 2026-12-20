package tenant_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/jimmitjoo/tjo/tenant"
)

func TestOneScopeInTheContext(t *testing.T) {
	ctx := context.Background()
	if _, ok := tenant.From(ctx); ok {
		t.Fatal("an empty context has a tenant")
	}
	ctx = tenant.With(ctx, "org_1")
	if id, ok := tenant.From(ctx); !ok || id != "org_1" {
		t.Fatalf("From = %q %v", id, ok)
	}
	all := tenant.All(ctx, "nightly report")
	if _, ok := tenant.From(all); ok {
		t.Error("All still has a tenant")
	}
	if id, isAll, reason := tenant.Scope(all); id != "" || !isAll || reason != "nightly report" {
		t.Errorf("Scope(All) = %q %v %q", id, isAll, reason)
	}
	// With after All narrows back; an invalid ID clears, never widens.
	if id, isAll, _ := tenant.Scope(tenant.With(all, "org_2")); id != "org_2" || isAll {
		t.Errorf("With after All = %q %v", id, isAll)
	}
	for _, bad := range []context.Context{tenant.With(all, ""), tenant.With(ctx, "a/b"), tenant.All(ctx, "")} {
		if id, isAll, _ := tenant.Scope(bad); id != "" || isAll {
			t.Errorf("an invalid scope kept %q %v", id, isAll)
		}
		if _, ok := tenant.From(bad); ok {
			t.Error("an invalid scope has a tenant")
		}
	}
}

func TestValidIDs(t *testing.T) {
	for _, ok := range []string{"org_1", "acme", "7", "a.b", strings.Repeat("x", 191)} {
		if !tenant.Valid(ok) {
			t.Errorf("%q is refused", ok)
		}
	}
	for _, bad := range []string{"", "a/b", `a\b`, "..", "a..b", "x\x00", "x\n", strings.Repeat("x", 192)} {
		if tenant.Valid(bad) {
			t.Errorf("%q is valid", bad)
		}
	}
}

func TestSubdomain(t *testing.T) {
	resolve := tenant.Subdomain("Example.com")
	for host, want := range map[string]string{
		"acme.example.com": "acme", "ACME.Example.COM": "acme", "acme.example.com:8443": "acme", "acme.example.com.": "acme",
		"example.com": "", "a.b.example.com": "", "acme.example.org": "", "evil-example.com": "", ".example.com": "", "[::1]:80": "",
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = host
		got, ok := resolve(r)
		if (want == "") == ok || got != want {
			t.Errorf("%s -> %q %v, want %q", host, got, ok, want)
		}
	}
}

func allowOrg1(r *http.Request, id string) error {
	switch {
	case r.Header.Get("X-User") == "":
		return tenant.ErrUnauthenticated
	case id != "org_1":
		return errors.New("not a member")
	}
	return nil
}

func TestMiddleware(t *testing.T) {
	var seen string
	h := tenant.Middleware(tenant.Config{Resolve: tenant.Header("X-Tenant"), Authorize: allowOrg1})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen, _ = tenant.From(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, c := range []struct {
		tenant, user string
		code         int
		seen         string
	}{
		{"org_1", "ada", 204, "org_1"},
		{"org_2", "ada", 403, ""},
		{"org_1", "", 401, ""},
		{"a/../b", "ada", 404, ""},
		{"", "ada", 204, ""}, // no tenant: passes, and queries fail closed
	} {
		seen = ""
		r := httptest.NewRequest("GET", "/", nil)
		if c.tenant != "" {
			r.Header.Set("X-Tenant", c.tenant)
		}
		if c.user != "" {
			r.Header.Set("X-User", c.user)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.code || seen != c.seen {
			t.Errorf("%+v: %d, saw %q", c, w.Code, seen)
		}
		if w.Code >= 400 && strings.Contains(w.Body.String(), c.tenant) && c.tenant != "" {
			t.Errorf("%+v: the error names the tenant: %q", c, w.Body)
		}
	}
}

// A request that names no tenant goes on with none, even when something
// before the middleware scoped its context to every tenant.
func TestMiddlewareClearsAnEarlierScope(t *testing.T) {
	h := tenant.Middleware(tenant.Config{Resolve: tenant.Header("X-Tenant"), Authorize: allowOrg1})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, all, _ := tenant.Scope(r.Context()); id != "" || all {
			t.Errorf("scope %q %v", id, all)
		}
	}))
	r := httptest.NewRequest("GET", "/", nil)
	h.ServeHTTP(httptest.NewRecorder(), r.WithContext(tenant.All(r.Context(), "upstream")))
}

func TestMiddlewareNeedsAuthorizeAndResolve(t *testing.T) {
	for _, cfg := range []tenant.Config{{Resolve: tenant.Header("X-Tenant")}, {Authorize: allowOrg1}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%+v did not panic", cfg)
				}
			}()
			tenant.Middleware(cfg)
		}()
	}
}

// PathParam reads chi's route parameter, from a middleware inside the route
// that declares it; Require answers 404 without a tenant.
func TestPathParamAndRequireThroughChi(t *testing.T) {
	r := chi.NewRouter()
	r.Route("/orgs/{org}", func(r chi.Router) {
		r.Use(tenant.Middleware(tenant.Config{Resolve: tenant.PathParam("org"), Authorize: func(*http.Request, string) error { return nil }}))
		r.Use(tenant.Require)
		r.Get("/orders", func(w http.ResponseWriter, r *http.Request) {
			id, _ := tenant.From(r.Context())
			_, _ = w.Write([]byte(id))
		})
	})
	r.With(tenant.Require).Get("/bare", func(w http.ResponseWriter, r *http.Request) {})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/orgs/acme/orders", nil))
	if w.Code != 200 || w.Body.String() != "acme" {
		t.Errorf("path param: %d %q", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/bare", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("Require without a tenant: %d", w.Code)
	}
	all := httptest.NewRequest("GET", "/bare", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, all.WithContext(tenant.All(all.Context(), "x")))
	if w.Code != http.StatusNotFound {
		t.Errorf("Require with All: %d", w.Code)
	}
}
