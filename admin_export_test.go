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
	"github.com/jimmitjoo/tjo/logging"
)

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
