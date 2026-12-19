package tjo

import (
	"crypto/tls"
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
	"sync/atomic"
	"testing"

	"github.com/alexedwards/scs/v2"
	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/logging"
)

// recoverRouter is g.routes() as tjo.New makes it, logging nowhere.
func recoverRouter(t *testing.T) (*chi.Mux, *scs.SessionManager) {
	t.Helper()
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
	return mux, session
}

func readAll(c *http.Client, method, u string, body io.Reader, hdr map[string]string) (*http.Response, string, error) {
	req, _ := http.NewRequest(method, u, body)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, "", err
	}
	b, err := io.ReadAll(res.Body)
	res.Body.Close()
	return res, string(b), err
}

// Through the application's own router, on HTTP/1.1 and HTTP/2, a panic
// after the response began breaks the connection off: chi's Recoverer sat
// inside tjo's RecoveryMiddleware, answered the panic first and returned,
// so a stream or a download cut short ended cleanly. A panic before
// anything is still a 500, and with no logger configured too.
func TestALatePanicIsBrokenOffThroughTheAppRouter(t *testing.T) {
	routes := func(mux *chi.Mux) {
		mux.Get("/flush-then-panic", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			fmt.Fprint(w, "data: one\n\n")
			w.(http.Flusher).Flush()
			panic("stream bug")
		})
		mux.Get("/write-then-panic", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "part one\n")
			w.(http.Flusher).Flush()
			panic("late bug")
		})
		mux.Get("/panic-first", func(w http.ResponseWriter, r *http.Request) { panic("early bug") })
	}
	mux, _ := recoverRouter(t)
	routes(mux)

	bare := &Tjo{HTTP: &HTTPService{Router: chi.NewRouter(), Session: scs.New()}, Config: &config.Config{}}
	noLogger, err := bare.routes()
	if err != nil {
		t.Fatal(err)
	}
	routes(noLogger)

	h1 := httptest.NewServer(mux)
	defer h1.Close()
	h1bare := httptest.NewServer(noLogger)
	defer h1bare.Close()
	h2 := httptest.NewUnstartedServer(mux)
	h2.EnableHTTP2 = true
	h2.StartTLS()
	defer h2.Close()
	c2 := h2.Client()
	c2.Transport.(*http.Transport).TLSClientConfig = &tls.Config{InsecureSkipVerify: true}

	for _, s := range []struct {
		name  string
		url   string
		c     *http.Client
		proto string
	}{
		{"HTTP/1.1", h1.URL, h1.Client(), "HTTP/1.1"},
		{"HTTP/1.1 without a logger", h1bare.URL, h1bare.Client(), "HTTP/1.1"},
		{"HTTP/2", h2.URL, c2, "HTTP/2.0"},
	} {
		for _, path := range []string{"/flush-then-panic", "/write-then-panic"} {
			res, body, err := readAll(s.c, "GET", s.url+path, nil, nil)
			if res != nil && res.Proto != s.proto {
				t.Fatalf("%s: served as %s", s.name, res.Proto)
			}
			if err == nil || strings.Contains(body, "Internal Server Error") {
				t.Errorf("%s %s: a panic after the response began ended cleanly with %q", s.name, path, body)
			}
		}
		res, _, err := readAll(s.c, "GET", s.url+"/panic-first", nil, nil)
		if err != nil || res.StatusCode != http.StatusInternalServerError {
			t.Errorf("%s: a panic before the response = %v %v, want 500", s.name, res, err)
		}
	}
}

type recoverWidget struct {
	ID   int    `db:"id,omitempty"`
	Name string `db:"name"`
}

// An export whose authorizer panics on its second page, through the app
// router: the file has begun, so the download fails rather than ending
// with the first page as if that were all.
func TestAnExportThatPanicsMidwayIsBrokenOffThroughTheAppRouter(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE widgets (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i := range 700 {
		db.Exec(`INSERT INTO widgets (name) VALUES (?)`, fmt.Sprintf("w%d", i))
	}
	mux, session := recoverRouter(t)
	var armed atomic.Bool
	var views atomic.Int32
	panel := admin.New(admin.Config{
		DB: db, Driver: "sqlite",
		Authorizer: admin.AuthorizerFunc(func(_ admin.Context, q admin.Query) error {
			if armed.Load() && q.Action == admin.ActionView && q.Record != nil && views.Add(1) == 600 {
				panic("authorizer bug on page two")
			}
			return nil
		}),
		CSRFToken: func(r *http.Request) string { return CSRFToken(session, r) },
	})
	panel.Register(admin.Resource{Model: recoverWidget{}, Table: "widgets"})
	mux.Mount("/admin", http.StripPrefix("/admin", panel.Handler("/admin")))

	h1 := httptest.NewServer(mux)
	defer h1.Close()
	h2 := httptest.NewUnstartedServer(mux)
	h2.EnableHTTP2 = true
	h2.StartTLS()
	defer h2.Close()
	for name, s := range map[string]*httptest.Server{"HTTP/1.1": h1, "HTTP/2": h2} {
		jar, _ := cookiejar.New(nil)
		c := s.Client()
		c.Jar = jar
		views.Store(0)
		armed.Store(false)
		_, page, _ := readAll(c, "GET", s.URL+"/admin/r/widgets", nil, nil)
		m := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`).FindStringSubmatch(page)
		if m == nil {
			t.Fatalf("%s: no token", name)
		}
		armed.Store(true)
		res, body, err := readAll(c, "POST", s.URL+"/admin/export/widgets",
			strings.NewReader(url.Values{"csrf_token": {m[1]}}.Encode()),
			map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Sec-Fetch-Site": "same-origin"})
		if res == nil || res.StatusCode != http.StatusOK || !strings.Contains(body, "w0") {
			t.Errorf("%s: the export did not begin: %v %v", name, res, err)
			continue
		}
		if err == nil {
			t.Errorf("%s: an export the authorizer panicked in the middle of ended cleanly (%d bytes)", name, len(body))
		}
	}
}
