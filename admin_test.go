package tjo

import (
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alexedwards/scs/v2"
	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/internal/csphtml"
	"github.com/jimmitjoo/tjo/logging"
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

type csrfWidget struct {
	ID   int    `db:"id,omitempty"`
	Name string `db:"name"`
}

// The admin panel mounted behind tjo's own middleware chain: its forms must
// carry a token the CSRF layer accepts, or every write is refused (#242).
func TestAdminWritesPassTjoCSRF(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "admin.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE widgets (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	mux, session := csrfApp(t)
	panel := admin.New(admin.Config{
		DB: db, Driver: "sqlite", Authorizer: admin.AllowAll,
		CSRFToken: func(r *http.Request) string { return CSRFToken(session, r) },
	})
	panel.Register(admin.Resource{Model: csrfWidget{}, Table: "widgets"})
	mux.Mount("/admin", http.StripPrefix("/admin", panel.Handler("/admin")))

	req := httptest.NewRequest(http.MethodGet, "/admin/r/widgets/new", nil)
	req.Host = "example.test"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET form: %d", rec.Code)
	}
	m := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`).FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatal("the admin form carries no csrf_token field")
	}
	cookies := rec.Result().Cookies()

	create := func(token string) int {
		form := url.Values{"name": {"sprocket"}}
		if token != "" {
			form.Set("csrf_token", token)
		}
		req := httptest.NewRequest(http.MethodPost, "/admin/r/widgets", strings.NewReader(form.Encode()))
		req.Host = "example.test"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := create(""); code != http.StatusForbidden {
		t.Errorf("create without a token: %d, want 403", code)
	}
	if code := create(m[1]); code != http.StatusSeeOther {
		t.Fatalf("create with the rendered token: %d, want 303", code)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM widgets WHERE name = 'sprocket'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d widgets created (err %v), want 1", n, err)
	}
}

// A row action and a bulk action are writes like any other behind tjo's
// CSRF middleware: refused without the token, and nothing runs; with the
// token the record's screen renders, they run (#172).
func TestAdminActionsPassTjoCSRF(t *testing.T) {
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

	var ran []string
	mux, session := csrfApp(t)
	panel := admin.New(admin.Config{
		DB: db, Driver: "sqlite", Authorizer: admin.AllowAll,
		CSRFToken: func(r *http.Request) string { return CSRFToken(session, r) },
	})
	panel.Register(admin.Resource{Model: csrfWidget{}, Table: "widgets", ReadOnly: true, RowActions: []admin.RowAction{{
		Name: "polish", Bulk: true, Confirm: true,
		Run: func(_ admin.Context, id string, _ map[string]any) error { ran = append(ran, id); return nil },
	}}})
	mux.Mount("/admin", http.StripPrefix("/admin", panel.Handler("/admin")))

	req := httptest.NewRequest(http.MethodGet, "/admin/r/widgets/1", nil)
	req.Host = "example.test"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `action="/admin/r/widgets/1/run/polish"`) {
		t.Fatalf("GET the record: %d, without the action form", rec.Code)
	}
	m := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("the action form carries no csrf_token field")
	}
	cookies := rec.Result().Cookies()

	send := func(path string, form url.Values, token string) int {
		if token != "" {
			form.Set("csrf_token", token)
		}
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Host = "example.test"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}

	row, bulk := "/admin/r/widgets/1/run/polish", "/admin/bulk/widgets"
	if code := send(row, url.Values{}, ""); code != http.StatusForbidden {
		t.Errorf("row action without a token: %d, want 403", code)
	}
	if code := send(bulk, url.Values{"action": {"polish"}, "ids": {"1"}}, ""); code != http.StatusForbidden {
		t.Errorf("bulk action without a token: %d, want 403", code)
	}
	if len(ran) != 0 {
		t.Fatalf("an action ran without a token: %v", ran)
	}
	if code := send(row, url.Values{}, m[1]); code != http.StatusSeeOther {
		t.Errorf("row action with the token: %d, want 303", code)
	}
	if code := send(bulk, url.Values{"action": {"polish"}, "ids": {"1"}}, m[1]); code != http.StatusSeeOther {
		t.Errorf("bulk action with the token: %d, want 303", code)
	}
	if len(ran) != 2 {
		t.Errorf("ran %v, want twice", ran)
	}
}

// An export is a POST like any other behind tjo's CSRF middleware: refused
// without the token, and no file; with the token the list's export form
// carries, the file (#172).
func TestAdminExportPassesTjoCSRF(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "admin.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE widgets (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO widgets (name) VALUES ('sprocket'), ('cog')`); err != nil {
		t.Fatal(err)
	}

	mux, session := csrfApp(t)
	panel := admin.New(admin.Config{
		DB: db, Driver: "sqlite", Authorizer: admin.AllowAll,
		CSRFToken: func(r *http.Request) string { return CSRFToken(session, r) },
	})
	panel.Register(admin.Resource{Model: csrfWidget{}, Table: "widgets"})
	mux.Mount("/admin", http.StripPrefix("/admin", panel.Handler("/admin")))

	req := httptest.NewRequest(http.MethodGet, "/admin/r/widgets?f_name=sprock", nil)
	req.Host = "example.test"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	body := rec.Body.String()
	form := regexp.MustCompile(`<form method="POST" action="([^"]*/export[^"]*)" class="inline">\s*<input type="hidden" name="csrf_token" value="([^"]+)">`).FindStringSubmatch(body)
	if rec.Code != http.StatusOK || form == nil {
		t.Fatalf("GET the list: %d, without an export form carrying the token", rec.Code)
	}
	action := strings.ReplaceAll(form[1], "&amp;", "&")
	cookies := rec.Result().Cookies()

	send := func(token string) *httptest.ResponseRecorder {
		values := url.Values{}
		if token != "" {
			values.Set("csrf_token", token)
		}
		req := httptest.NewRequest(http.MethodPost, action, strings.NewReader(values.Encode()))
		req.Host = "example.test"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	if out := send(""); out.Code != http.StatusForbidden || strings.Contains(out.Body.String(), "sprocket") {
		t.Errorf("export without a token: %d", out.Code)
	}
	out := send(form[2])
	if out.Code != http.StatusOK || out.Header().Get("Content-Type") != "text/csv; charset=utf-8" {
		t.Fatalf("export with the rendered token: %d %q", out.Code, out.Header().Get("Content-Type"))
	}
	if got := out.Body.String(); !strings.Contains(got, "sprocket") || strings.Contains(got, "cog") {
		t.Errorf("the export is not the filtered list: %q", got)
	}
}

// An export the database fails in the middle of breaks the connection off,
// also behind the application's own router: its logging.RecoveryMiddleware
// once recovered the panel's panic(http.ErrAbortHandler) and wrote
// "Internal Server Error" into the file that had begun, which then ended
// cleanly, and the browser kept the first page of rows as the whole file.
func TestAnExportThatFailsMidwayIsBrokenOffThroughTheAppRouter(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "admin.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE widgets (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i := range 520 {
		if _, err := db.Exec(`INSERT INTO widgets (name) VALUES (?)`, fmt.Sprintf("w%d", i)); err != nil {
			t.Fatal(err)
		}
	}

	session := scs.New()
	g := &Tjo{
		HTTP:    &HTTPService{Router: chi.NewRouter(), Session: session},
		Config:  &config.Config{},
		Logging: &LoggingService{Logger: logging.New(logging.Config{Writer: io.Discard})},
	}
	mux, err := g.routes()
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	var armed atomic.Bool
	panel := admin.New(admin.Config{
		DB: db, Driver: "sqlite",
		Authorizer: admin.AuthorizerFunc(func(_ admin.Context, q admin.Query) error {
			if q.Action == admin.ActionView && q.Record != nil && armed.Load() {
				once.Do(func() { db.Exec(`DROP TABLE widgets`) })
			}
			return nil
		}),
		CSRFToken: func(r *http.Request) string { return CSRFToken(session, r) },
	})
	panel.Register(admin.Resource{Model: csrfWidget{}, Table: "widgets"})
	mux.Mount("/admin", http.StripPrefix("/admin", panel.Handler("/admin")))

	srv := httptest.NewServer(mux)
	defer srv.Close()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	res, err := client.Get(srv.URL + "/admin/r/widgets")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(res.Body)
	res.Body.Close()
	m := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`).FindSubmatch(page)
	if m == nil {
		t.Fatalf("no token on the list: %d", res.StatusCode)
	}
	armed.Store(true)
	req, _ := http.NewRequest("POST", srv.URL+"/admin/export/widgets", strings.NewReader(url.Values{"csrf_token": {string(m[1])}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	res, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), "w0") {
		t.Fatalf("the export did not begin: %d", res.StatusCode)
	}
	if readErr == nil {
		t.Errorf("the export the database failed in the middle of ended cleanly (%d bytes)", len(body))
	}
	if strings.Contains(string(body), "Internal Server Error") {
		t.Error("a 500 is written into the file")
	}
}
