package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"html/template"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jimmitjoo/tjo/gdpr"
	"github.com/jimmitjoo/tjo/render"
)

// consentViews are the skeleton's layout, home page and banner partial.
func consentViews(t *testing.T) fstest.MapFS {
	t.Helper()
	fsys := fstest.MapFS{}
	for src, dst := range map[string]string{
		"skeleton/views/layouts/base.html":     "layouts/base.html",
		"skeleton/views/home.html":             "home.html",
		"skeleton/views/partials/consent.html": "partials/consent.html",
	} {
		b, err := skeletonFS.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		fsys[dst] = &fstest.MapFile{Data: b}
	}
	return fsys
}

// A new project asks about no optional cookie, so it shows no banner: the
// skeleton's optionalCookies is empty, and with it the real layout renders
// the page alone. The banner appears once the application adds a purpose,
// as TestTheSkeletonBannerAsksUntilAnswered does (#175).
func TestANewProjectShowsNoBanner(t *testing.T) {
	src, err := skeletonFS.ReadFile("skeleton/consent.go.txt")
	if err != nil {
		t.Fatal(err)
	}
	file, err := parser.ParseFile(token.NewFileSet(), "consent.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	var purposes *ast.CompositeLit
	ast.Inspect(file, func(n ast.Node) bool {
		if v, ok := n.(*ast.ValueSpec); ok && len(v.Names) == 1 && v.Names[0].Name == "optionalCookies" && len(v.Values) == 1 {
			purposes, _ = v.Values[0].(*ast.CompositeLit)
		}
		return true
	})
	if purposes == nil || len(purposes.Elts) != 0 {
		t.Fatal("the skeleton's consent.go: want var optionalCookies = []string{}, empty")
	}
	if !strings.Contains(string(src), "Purposes: optionalCookies") {
		t.Fatal("the skeleton's consent.go does not ask about optionalCookies")
	}

	cc, err := gdpr.NewCookieConsent(gdpr.CookieConfig{Version: 1, Secret: []byte("0123456789abcdef")})
	if err != nil {
		t.Fatal(err)
	}
	renderer := &render.Render{Views: consentViews(t), RequestFuncs: cc.RequestFuncs()}
	rec := httptest.NewRecorder()
	cc.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := renderer.Page(w, r, "home", nil); err != nil {
			t.Fatal(err)
		}
	})).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if body := rec.Body.String(); strings.Contains(body, `action="/consent"`) || !strings.Contains(body, "Go build something awesome") {
		t.Error("a new project shows the banner")
	}
}

// With a purpose configured, the skeleton's banner is a plain form: shown until the visitor answers,
// posting to /consent with the CSRF field and the page to return to, with
// rejecting as easy as accepting.
func TestTheSkeletonBannerAsksUntilAnswered(t *testing.T) {
	cc, err := gdpr.NewCookieConsent(gdpr.CookieConfig{Purposes: []string{"analytics"}, Version: 1, Secret: []byte("0123456789abcdef")})
	if err != nil {
		t.Fatal(err)
	}
	renderer := &render.Render{Views: consentViews(t), RequestFuncs: cc.RequestFuncs()}
	page := func(cookies []*http.Cookie) string {
		rec := httptest.NewRecorder()
		cc.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := renderer.Page(w, r, "home", nil); err != nil {
				t.Fatal(err)
			}
		})).ServeHTTP(rec, func() *http.Request {
			r := httptest.NewRequest("GET", "/shop?page=2", nil)
			for _, c := range cookies {
				r.AddCookie(c)
			}
			return r
		}())
		return rec.Body.String()
	}

	body := page(nil)
	for _, want := range []string{
		`method="post" action="/consent"`,
		`name="csrf_token"`,
		`name="return_to" value="/shop?page=2"`,
		`name="purpose" value="analytics"`,
		`name="choice" value="all"`,
		`name="choice" value="none"`,
		`name="choice" value="custom"`,
		"Go build something awesome",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the banner lacks %s", want)
		}
	}

	r := httptest.NewRequest("POST", "/consent", strings.NewReader(url.Values{"choice": {"none"}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	cc.Handler().ServeHTTP(rec, r)
	if body := page(rec.Result().Cookies()); strings.Contains(body, `action="/consent"`) || !strings.Contains(body, "Go build something awesome") {
		t.Error("the banner is still shown after the visitor answered")
	}
}

// Every starter mounts the banner's middleware and form: the layout they
// share calls its template functions, and each one gets the skeleton's
// consent.go. The list is read from the starters themselves, so a new one
// cannot leave consent.go unused, as inertia did (#175).
func TestEveryStarterMountsTheConsentBanner(t *testing.T) {
	starters, err := fs.Glob(templateFS, "templates/starters/*/routes.go.txt")
	if err != nil || len(starters) < 5 {
		t.Fatalf("starters with routes.go.txt: %v, %v", starters, err)
	}
	for _, p := range append([]string{"skeleton/routes.go.txt"}, starters...) {
		fsys := templateFS
		if strings.HasPrefix(p, "skeleton/") {
			fsys = skeletonFS
		}
		b, err := fsys.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		mount, first := strings.Index(src, "a.cookieConsent()"), firstRoute(src)
		if mount < 0 || first < 0 || mount > first || !strings.Contains(src, `Router.Post("/consent", consent.ServeHTTP)`) {
			t.Errorf("%s: want a.cookieConsent() above the first route and POST /consent mounted", p)
		}
	}
}

// firstRoute is where src registers its first route: a Get on the router,
// or the call that mounts the Inertia pages.
func firstRoute(src string) int {
	first := -1
	for _, call := range []string{"a.App.HTTP.Router.Get(", "inertiaRoutes("} {
		if i := strings.Index(src, call); i >= 0 && (first < 0 || i < first) {
			first = i
		}
	}
	return first
}

// The Inertia starter's root view is a page of its own, outside the shared
// layout, so it calls the banner itself: with a purpose configured a first
// visit shows the form next to the React root, and without one it shows
// nothing, as every other starter.
func TestTheInertiaRootViewShowsTheBanner(t *testing.T) {
	root, err := templateFS.ReadFile("templates/starters/inertia/views/app.html")
	if err != nil {
		t.Fatal(err)
	}
	views := consentViews(t)
	views["app.html"] = &fstest.MapFile{Data: root}
	page := func(purposes []string) string {
		cc, err := gdpr.NewCookieConsent(gdpr.CookieConfig{Purposes: purposes, Version: 1, Secret: []byte("0123456789abcdef")})
		if err != nil {
			t.Fatal(err)
		}
		renderer := &render.Render{
			Views:        views,
			Funcs:        template.FuncMap{"vite": func(string) template.HTML { return "" }},
			RequestFuncs: cc.RequestFuncs(),
		}
		rec := httptest.NewRecorder()
		cc.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := renderer.Page(w, r, "app", struct{ Data, PageJSON any }{PageJSON: "{}"}); err != nil {
				t.Fatal(err)
			}
		})).ServeHTTP(rec, httptest.NewRequest("GET", "/tasks", nil))
		return rec.Body.String()
	}
	if body := page([]string{"analytics"}); !strings.Contains(body, `action="/consent"`) || !strings.Contains(body, `name="return_to" value="/tasks"`) || !strings.Contains(body, `id="app"`) {
		t.Errorf("with a purpose the root view shows no banner:\n%s", body)
	}
	if body := page(nil); strings.Contains(body, `action="/consent"`) {
		t.Error("without a purpose the root view shows the banner")
	}
}
