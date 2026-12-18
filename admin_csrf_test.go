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
