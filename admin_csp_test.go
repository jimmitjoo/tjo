package tjo

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/alexedwards/scs/v2"
	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/internal/csphtml"
	_ "modernc.org/sqlite"
)

// The admin panel on an app's router with the production policy
// (script-src 'self'; style-src 'self'): its screens carry nothing that
// policy blocks, and the stylesheet and script they link are served through
// the same chain (#253).
func TestAdminPanelWorksUnderTheProductionCSP(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "admin.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE widgets (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO widgets (name) VALUES ('sprocket')`); err != nil {
		t.Fatal(err)
	}

	session := scs.New()
	g := &Tjo{
		HTTP: &HTTPService{
			Router: chi.NewRouter(), Session: session,
			Security: defaultSecurityConfig(false, ""),
		},
		Config: &config.Config{},
	}
	mux, err := g.routes()
	if err != nil {
		t.Fatal(err)
	}

	panel := admin.New(admin.Config{
		DB: db, Driver: "sqlite", Authorizer: admin.AllowAll,
		CSRFToken: func(r *http.Request) string { return CSRFToken(session, r) },
	})
	// Row actions too: their forms and questions on the record's screen,
	// and the bulk bar, are the markup #172 added.
	noop := func(admin.Context, string, map[string]any) error { return nil }
	panel.Register(admin.Resource{Model: csrfWidget{}, Table: "widgets", Filters: []admin.Filter{
		{Field: "name"}, {Field: "id", Kind: admin.FilterRange},
	}, RowActions: []admin.RowAction{
		{Name: "polish", Bulk: true, Confirm: true, Run: noop},
		{Name: "scrap", Danger: true, Confirm: true, Question: `Scrap "it" <now>?`, Run: noop},
	}})
	mux.Mount("/admin", http.StripPrefix("/admin", panel.Handler("/admin")))

	fetch := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "example.test"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	assets := regexp.MustCompile(`<(?:link rel="stylesheet" href|script src)="(/admin/_static/[^"]+)"`)
	types := map[string]string{".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8"}

	// The list with a filter set too: its form, the filter applied and its
	// remove link, the notice of one ignored, and the export form.
	filtered := "/admin/r/widgets?f_name=sp&f_id.from=abc"
	for _, path := range []string{"/admin/", "/admin/r/widgets", "/admin/r/widgets/new", "/admin/r/widgets/1", filtered} {
		rec := fetch(path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", path, rec.Code)
		}
		csp := rec.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "script-src 'self';") || !strings.Contains(csp, "style-src 'self';") {
			t.Fatalf("GET %s CSP = %q, want the production policy", path, csp)
		}
		body := rec.Body.String()
		if path == "/admin/r/widgets/1" && (!strings.Contains(body, "/run/scrap") || !strings.Contains(body, `data-confirm="Scrap &#34;it&#34; &lt;now&gt;?"`)) {
			t.Errorf("GET %s does not render the actions it is scanned for", path)
		}
		if path == "/admin/r/widgets" && !strings.Contains(body, `value="polish"`) {
			t.Errorf("GET %s does not render the bulk action it is scanned for", path)
		}
		if path == filtered && (!strings.Contains(body, `class="chip"`) || !strings.Contains(body, "/export/widgets?") || !strings.Contains(body, `class="note filter-ignored"`)) {
			t.Errorf("GET %s does not render the filters and the export it is scanned for", path)
		}
		for _, v := range csphtml.Check(body) {
			t.Errorf("GET %s violates the production CSP: %s", path, v)
		}

		found := assets.FindAllStringSubmatch(body, -1)
		if len(found) != 2 {
			t.Fatalf("GET %s links %d panel assets, want the stylesheet and the script", path, len(found))
		}
		for _, m := range found {
			href := strings.ReplaceAll(m[1], "&amp;", "&")
			asset := fetch(href)
			ext := filepath.Ext(strings.SplitN(href, "?", 2)[0])
			if asset.Code != http.StatusOK || asset.Header().Get("Content-Type") != types[ext] {
				t.Errorf("GET %s: %d %q", href, asset.Code, asset.Header().Get("Content-Type"))
			}
		}
	}
}
