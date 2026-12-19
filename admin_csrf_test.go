package tjo

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/admin"
	_ "modernc.org/sqlite"
)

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

	row, bulk := "/admin/r/widgets/1/run/polish", "/admin/r/widgets/bulk"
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
