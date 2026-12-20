package inertia_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/inertia"
	"github.com/jimmitjoo/tjo/render"
	"github.com/jimmitjoo/tjo/tjotest"
	"github.com/jimmitjoo/tjo/validate"
	"github.com/jimmitjoo/tjo/vite"
)

const testRootView = `<!doctype html>
<html lang="{{ .Lang }}" dir="{{ .Dir }}">
<head>
  <title>{{ if .Data.Data }}{{ .Data.Data.Title }}{{ else }}App{{ end }}</title>
  {{ vite "src/main.tsx" }}
</head>
<body>
  <div id="app" data-page="{{ .Data.PageJSON }}"></div>
</body>
</html>`

func newTestRenderer(t *testing.T, viewHTML string) *render.Render {
	t.Helper()
	v, err := vite.New(vite.Config{
		Manifest: fstest.MapFS{
			".vite/manifest.json": &fstest.MapFile{
				Data: []byte(`{"src/main.tsx":{"file":"assets/main-abc123.js","isEntry":true,"css":["assets/main-abc123.css"]}}`),
			},
		},
		Base: "/public/build/",
	})
	if err != nil {
		t.Fatalf("vite.New: %v", err)
	}
	return &render.Render{
		Views: fstest.MapFS{
			"app.html": &fstest.MapFile{Data: []byte(viewHTML)},
		},
		Funcs: v.Funcs(),
	}
}

var dataPageRe = regexp.MustCompile(`data-page="([^"]*)"`)

func extractDataPage(t *testing.T, body string) inertia.Page {
	t.Helper()
	m := dataPageRe.FindStringSubmatch(body)
	if len(m) != 2 {
		t.Fatalf("data-page attribute not found in body:\n%s", body)
	}
	raw := html.UnescapeString(m[1])
	var page inertia.Page
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		t.Fatalf("unmarshal data-page %q: %v", raw, err)
	}
	return page
}

func TestNewValidation(t *testing.T) {
	r := newTestRenderer(t, testRootView)

	if _, err := inertia.New(inertia.Config{RootView: "app"}); err == nil {
		t.Fatal("New without Render succeeded, want error")
	}
	if _, err := inertia.New(inertia.Config{Render: r}); err == nil {
		t.Fatal("New without RootView succeeded, want error")
	}
	if _, err := inertia.New(inertia.Config{
		Render:      r,
		RootView:    "app",
		Version:     "v1",
		VersionFunc: func() string { return "v2" },
	}); err == nil {
		t.Fatal("New with both Version and VersionFunc succeeded, want error")
	}
	if _, err := inertia.New(inertia.Config{Render: r, RootView: "app", Version: "v1"}); err != nil {
		t.Fatalf("valid New failed: %v", err)
	}
}

func TestFirstVisitAndInertiaVisitThroughRouter(t *testing.T) {
	in, err := inertia.New(inertia.Config{
		Render:   newTestRenderer(t, testRootView),
		RootView: "app",
		Version:  "v1",
	})
	if err != nil {
		t.Fatal(err)
	}

	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Vary", "Accept-Encoding")
			next.ServeHTTP(w, r)
		})
	})
	router.Use(in.Middleware)
	router.Get("/tasks", func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(inertia.WithViewData(r.Context(), map[string]any{"Title": "Tasks"}))
		if err := in.Render(w, r, "Tasks/Index", inertia.Props{
			"xss": `"><script>alert(1)</script>`,
		}); err != nil {
			t.Errorf("Render: %v", err)
		}
	})
	router.Get("/empty", func(w http.ResponseWriter, r *http.Request) {
		if err := in.Render(w, r, "Empty", nil); err != nil {
			t.Errorf("Render nil props: %v", err)
		}
	})

	// 1. First visit returns root HTML with escaped data-page and no inline script.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tasks?filter=open", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("first visit status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("first visit Content-Type = %q, want text/html", ct)
	}
	if got := rec.Header().Get("X-Inertia"); got != "" {
		t.Fatalf("first visit set X-Inertia = %q, want empty", got)
	}
	vary := strings.Join(rec.Header().Values("Vary"), ", ")
	if !strings.Contains(vary, "Accept-Encoding") || !strings.Contains(vary, "X-Inertia") {
		t.Fatalf("first visit Vary = %q, want both Accept-Encoding and X-Inertia", vary)
	}
	body := rec.Body.String()
	if strings.Contains(body, "<script>alert(1)") {
		t.Fatalf("unescaped script payload leaked into HTML:\n%s", body)
	}
	if !strings.Contains(body, "<title>Tasks</title>") {
		t.Fatalf("root view missing WithViewData Title:\n%s", body)
	}
	if !strings.Contains(body, `src="/public/build/assets/main-abc123.js"`) {
		t.Fatalf("root view missing Vite script tag:\n%s", body)
	}
	page := extractDataPage(t, body)
	if page.Component != "Tasks/Index" || page.URL != "/tasks?filter=open" || page.Version != "v1" {
		t.Fatalf("first visit page = %+v", page)
	}
	if page.Props["xss"] != `"><script>alert(1)</script>` {
		t.Fatalf("decoded xss prop = %q", page.Props["xss"])
	}

	// 2. Inertia XHR visit returns JSON page object with X-Inertia: true and Vary.
	req := httptest.NewRequest(http.MethodGet, "/tasks?filter=open", nil)
	req.Header.Set("X-Inertia", "true")
	req.Header.Set("X-Inertia-Version", "v1")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("inertia visit status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("inertia visit Content-Type = %q, want application/json", ct)
	}
	if rec.Header().Get("X-Inertia") != "true" {
		t.Fatalf("inertia visit X-Inertia = %q, want true", rec.Header().Get("X-Inertia"))
	}
	vary = strings.Join(rec.Header().Values("Vary"), ", ")
	if !strings.Contains(vary, "Accept-Encoding") || !strings.Contains(vary, "X-Inertia") {
		t.Fatalf("inertia visit Vary = %q, want both Accept-Encoding and X-Inertia", vary)
	}
	var jsonPage inertia.Page
	if err := json.Unmarshal(rec.Body.Bytes(), &jsonPage); err != nil {
		t.Fatalf("unmarshal JSON page: %v", err)
	}
	if jsonPage.Component != "Tasks/Index" || jsonPage.URL != "/tasks?filter=open" || jsonPage.Version != "v1" {
		t.Fatalf("JSON page = %+v", jsonPage)
	}

	// 3. Nil props marshals as {} (never JSON null).
	req = httptest.NewRequest(http.MethodGet, "/empty", nil)
	req.Header.Set("X-Inertia", "true")
	req.Header.Set("X-Inertia-Version", "v1")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"props":{}`) {
		t.Fatalf("nil props body = %s, want \"props\":{}", rec.Body.String())
	}
}

func TestVersionMismatch409AndSafeSameOriginLocation(t *testing.T) {
	var version atomic.Value
	version.Store("v2")

	in, err := inertia.New(inertia.Config{
		Render:      newTestRenderer(t, testRootView),
		RootView:    "app",
		VersionFunc: func() string { return version.Load().(string) },
	})
	if err != nil {
		t.Fatal(err)
	}

	var handlerCalls atomic.Int32
	var shareCalls atomic.Int32

	// Middleware mounted OUTSIDE Share so a 409 reload never pops session flashes.
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		handlerCalls.Add(1)
		_ = in.Render(w, r, "Page", nil)
	})
	h := in.Middleware(inertia.Share(func(*http.Request) inertia.Props {
		shareCalls.Add(1)
		return inertia.Props{"flash": "saved"}
	})(mux))

	// Stale version on GET -> 409 Conflict, handler and Share NOT called.
	req := httptest.NewRequest(http.MethodGet, "/tasks?page=2", nil)
	req.Header.Set("X-Inertia", "true")
	req.Header.Set("X-Inertia-Version", "v1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale GET status = %d, want 409", rec.Code)
	}
	if loc := rec.Header().Get("X-Inertia-Location"); loc != "/tasks?page=2" {
		t.Fatalf("X-Inertia-Location = %q, want /tasks?page=2", loc)
	}
	if !strings.Contains(strings.Join(rec.Header().Values("Vary"), ","), "X-Inertia") {
		t.Fatalf("409 Vary = %v, want X-Inertia", rec.Header().Values("Vary"))
	}
	if handlerCalls.Load() != 0 || shareCalls.Load() != 0 {
		t.Fatalf("409 ran downstream: handlerCalls=%d shareCalls=%d", handlerCalls.Load(), shareCalls.Load())
	}

	// Missing X-Inertia-Version on GET when version is set -> 409 Conflict.
	req = httptest.NewRequest(http.MethodGet, "/tasks", nil)
	req.Header.Set("X-Inertia", "true")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("missing version GET status = %d, want 409", rec.Code)
	}

	// Stale version on POST -> does NOT 409; reaches handler.
	req = httptest.NewRequest(http.MethodPost, "/tasks", nil)
	req.Header.Set("X-Inertia", "true")
	req.Header.Set("X-Inertia-Version", "v1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || handlerCalls.Load() != 1 {
		t.Fatalf("stale POST status=%d handlerCalls=%d, want 200 and 1", rec.Code, handlerCalls.Load())
	}

	// Protocol-relative and backslash tricks must be normalized in BOTH 409 X-Inertia-Location and Page.URL.
	// Use direct ServeHTTP with a handler (bypassing ServeMux path cleaning) so raw URLs reach the adapter.
	rawHandler := in.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = in.Render(w, r, "Page", nil)
	}))
	for _, tc := range []struct {
		rawURI string
		want   string
	}{
		{"//evil.com/x", "/evil.com/x"},
		{`/\evil.com/x`, "/evil.com/x"},
		{`/\/evil.com/x`, "/evil.com/x"},
		{`\\evil.com/x`, "/evil.com/x"},
		{"/%5C%5Cevil.com/x?a=1", "/evil.com/x?a=1"},
		{"/%2f/evil.com", "/evil.com"},
	} {
		// Parse through net/http.ReadRequest so URL.Path and URL.RawPath match a live HTTP server.
		rawHTTP := "GET " + tc.rawURI + " HTTP/1.1\r\nHost: example.test\r\nX-Inertia: true\r\nX-Inertia-Version: stale\r\n\r\n"
		req409, err := http.ReadRequest(bufio.NewReader(strings.NewReader(rawHTTP)))
		if err != nil {
			// Go's HTTP parser may reject raw backslashes before routing; fallback to explicit URL fields.
			req409 = httptest.NewRequest(http.MethodGet, "/", nil)
			pathPart, q, _ := strings.Cut(tc.rawURI, "?")
			req409.URL.Path = pathPart
			req409.URL.RawQuery = q
			req409.Header.Set("X-Inertia", "true")
			req409.Header.Set("X-Inertia-Version", "stale")
		}
		rec409 := httptest.NewRecorder()
		rawHandler.ServeHTTP(rec409, req409)
		if rec409.Code != http.StatusConflict {
			t.Fatalf("%q: status = %d, want 409", tc.rawURI, rec409.Code)
		}
		if got := rec409.Header().Get("X-Inertia-Location"); got != tc.want {
			t.Fatalf("%q: X-Inertia-Location = %q, want %q", tc.rawURI, got, tc.want)
		}

		// 200 Page.URL check
		req200 := req409.Clone(context.Background())
		req200.Header.Set("X-Inertia-Version", "v2")
		rec200 := httptest.NewRecorder()
		rawHandler.ServeHTTP(rec200, req200)
		var p inertia.Page
		if err := json.Unmarshal(rec200.Body.Bytes(), &p); err != nil {
			t.Fatalf("%q: unmarshal page: %v", tc.rawURI, err)
		}
		if p.URL != tc.want {
			t.Fatalf("%q: Page.URL = %q, want %q", tc.rawURI, p.URL, tc.want)
		}
	}

	// Empty version disables 409 mismatch checks.
	version.Store("")
	req = httptest.NewRequest(http.MethodGet, "/tasks", nil)
	req.Header.Set("X-Inertia", "true")
	req.Header.Set("X-Inertia-Version", "old")
	rec = httptest.NewRecorder()
	rawHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty server version status = %d, want 200", rec.Code)
	}
}

func TestPartialReloadsAndPropWrappers(t *testing.T) {
	in, err := inertia.New(inertia.Config{
		Render:   newTestRenderer(t, testRootView),
		RootView: "app",
	})
	if err != nil {
		t.Fatal(err)
	}

	var lazyACalls, lazyBCalls, optCalls, alwaysFnCalls atomic.Int32
	router := chi.NewRouter()
	router.Use(in.Middleware)
	router.Get("/dashboard", func(w http.ResponseWriter, r *http.Request) {
		err := in.Render(w, r, "Dashboard", inertia.Props{
			"title": "Home",
			"lazyA": inertia.Lazy(func(context.Context) (any, error) {
				lazyACalls.Add(1)
				return "A", nil
			}),
			"lazyB": inertia.Lazy(func(context.Context) (any, error) {
				lazyBCalls.Add(1)
				return "B", nil
			}),
			"extra": inertia.Optional(func(context.Context) (any, error) {
				optCalls.Add(1)
				return "secret-stats", nil
			}),
			"flash": inertia.Always("hi"),
			"csrf": inertia.AlwaysFunc(func(context.Context) (any, error) {
				alwaysFnCalls.Add(1)
				return "tok-1", nil
			}),
			"alwaysWrapped": inertia.Always(inertia.Lazy(func(context.Context) (any, error) {
				return "wrapped", nil
			})),
			"nullable": inertia.Always(nil),
		})
		if err != nil {
			t.Errorf("Render: %v", err)
		}
	})

	// 1. Full Inertia visit: regular + Lazy + Always included; Optional NOT called.
	req := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	req.Header.Set("X-Inertia", "true")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var p inertia.Page
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if p.Props["title"] != "Home" || p.Props["lazyA"] != "A" || p.Props["lazyB"] != "B" || p.Props["flash"] != "hi" || p.Props["csrf"] != "tok-1" || p.Props["alwaysWrapped"] != "wrapped" {
		t.Fatalf("full visit props = %#v", p.Props)
	}
	if _, exists := p.Props["extra"]; exists || optCalls.Load() != 0 {
		t.Fatalf("Optional prop ran on full visit: exists=%v calls=%d", exists, optCalls.Load())
	}
	if _, exists := p.Props["nullable"]; !exists || p.Props["nullable"] != nil {
		t.Fatalf("Always(nil) missing or non-nil: %#v", p.Props)
	}

	// 2. Partial reload selecting lazyA and extra: lazyB NOT called, Optional IS called, Always included.
	lazyACalls.Store(0)
	lazyBCalls.Store(0)
	optCalls.Store(0)
	req = httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	req.Header.Set("X-Inertia", "true")
	req.Header.Set("X-Inertia-Partial-Component", "Dashboard")
	req.Header.Set("X-Inertia-Partial-Data", " lazyA , extra ")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	p = inertia.Page{}
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if lazyACalls.Load() != 1 || lazyBCalls.Load() != 0 || optCalls.Load() != 1 {
		t.Fatalf("partial calls: lazyA=%d lazyB=%d opt=%d, want 1/0/1", lazyACalls.Load(), lazyBCalls.Load(), optCalls.Load())
	}
	if _, hasTitle := p.Props["title"]; hasTitle {
		t.Fatalf("unselected regular prop included on partial reload: %#v", p.Props)
	}
	if p.Props["lazyA"] != "A" || p.Props["extra"] != "secret-stats" || p.Props["flash"] != "hi" || p.Props["csrf"] != "tok-1" {
		t.Fatalf("partial visit props = %#v", p.Props)
	}

	// 3. Partial reload with Except only: excludes lazyB without calling it, keeps Optional excluded, keeps Always.
	lazyACalls.Store(0)
	lazyBCalls.Store(0)
	optCalls.Store(0)
	req = httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	req.Header.Set("X-Inertia", "true")
	req.Header.Set("X-Inertia-Partial-Component", "Dashboard")
	req.Header.Set("X-Inertia-Partial-Except", "lazyB, flash")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	p = inertia.Page{}
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if lazyACalls.Load() != 1 || lazyBCalls.Load() != 0 || optCalls.Load() != 0 {
		t.Fatalf("except calls: lazyA=%d lazyB=%d opt=%d, want 1/0/0", lazyACalls.Load(), lazyBCalls.Load(), optCalls.Load())
	}
	if p.Props["title"] != "Home" || p.Props["lazyA"] != "A" || p.Props["flash"] != "hi" {
		t.Fatalf("except props = %#v (Always must ignore Except)", p.Props)
	}

	// 3b. Partial reload with both Data and Except: Except takes precedence over Data, Always still included.
	lazyACalls.Store(0)
	optCalls.Store(0)
	req = httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	req.Header.Set("X-Inertia", "true")
	req.Header.Set("X-Inertia-Partial-Component", "Dashboard")
	req.Header.Set("X-Inertia-Partial-Data", "lazyA, extra")
	req.Header.Set("X-Inertia-Partial-Except", "extra")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	p = inertia.Page{}
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if lazyACalls.Load() != 1 || optCalls.Load() != 0 {
		t.Fatalf("data+except calls: lazyA=%d opt=%d, want 1/0", lazyACalls.Load(), optCalls.Load())
	}
	if _, hasExtra := p.Props["extra"]; hasExtra || p.Props["lazyA"] != "A" || p.Props["flash"] != "hi" {
		t.Fatalf("data+except props = %#v", p.Props)
	}

	// 4. Mismatched Partial-Component falls back to full visit.
	lazyBCalls.Store(0)
	optCalls.Store(0)
	req = httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	req.Header.Set("X-Inertia", "true")
	req.Header.Set("X-Inertia-Partial-Component", "OtherComponent")
	req.Header.Set("X-Inertia-Partial-Data", "extra")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	p = inertia.Page{}
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if p.Props["title"] != "Home" || lazyBCalls.Load() != 1 || optCalls.Load() != 0 {
		t.Fatalf("mismatched component did not fall back to full visit: props=%#v optCalls=%d", p.Props, optCalls.Load())
	}
}

func TestBareFunctionsAndNilCallbacksFailClosedNamingKey(t *testing.T) {
	var onErrComp string
	var onErr error
	in, err := inertia.New(inertia.Config{
		Render:   newTestRenderer(t, testRootView),
		RootView: "app",
		OnError: func(comp string, err error) {
			onErrComp = comp
			onErr = err
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		props    inertia.Props
		key      string
		wantHint string
	}{
		{"bare_func_any", inertia.Props{"stats": func() any { return 1 }}, "stats", "inertia.Lazy"},
		{"bare_func_err", inertia.Props{"stats": func() (any, error) { return 1, nil }}, "stats", "inertia.Lazy"},
		{"bare_func_ctx", inertia.Props{"stats": func(context.Context) (any, error) { return 1, nil }}, "stats", "inertia.Lazy"},
		{"bare_typed_func", inertia.Props{"users": func() []string { return nil }}, "users", "marshal prop"},
		{"nil_lazy", inertia.Props{"broken": inertia.Lazy(nil)}, "broken", "nil callback"},
		{"nil_always_func", inertia.Props{"broken": inertia.AlwaysFunc(nil)}, "broken", "nil callback"},
		{"callback_error", inertia.Props{"db": inertia.Lazy(func(context.Context) (any, error) { return nil, errors.New("boom") })}, "db", "boom"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			onErrComp, onErr = "", nil
			req := httptest.NewRequest(http.MethodGet, "/test", nil)
			req.Header.Set("X-Inertia", "true")
			rec := httptest.NewRecorder()
			err := in.Render(rec, req, "TestPage", tc.props)
			if err == nil {
				t.Fatalf("Render(%s) succeeded, want error", tc.name)
			}
			if !strings.Contains(err.Error(), tc.key) || !strings.Contains(err.Error(), tc.wantHint) {
				t.Fatalf("error %q does not contain key %q and hint %q", err.Error(), tc.key, tc.wantHint)
			}
			if onErrComp != "TestPage" || onErr == nil {
				t.Fatalf("OnError not notified: comp=%q err=%v", onErrComp, onErr)
			}
			if rec.Body.Len() != 0 {
				t.Fatalf("failed Render wrote %d bytes to response", rec.Body.Len())
			}
		})
	}
}

func TestRedirect303AfterPutPatchDeleteThroughRouter(t *testing.T) {
	in, err := inertia.New(inertia.Config{
		Render:   newTestRenderer(t, testRootView),
		RootView: "app",
	})
	if err != nil {
		t.Fatal(err)
	}

	router := chi.NewRouter()
	router.Use(in.Middleware)
	redirectHandler := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/tasks", http.StatusFound)
	}
	router.Get("/tasks", redirectHandler)
	router.Post("/tasks", redirectHandler)
	router.Put("/tasks/1", redirectHandler)
	router.Patch("/tasks/1", redirectHandler)
	router.Delete("/tasks/1", redirectHandler)
	router.Put("/tasks/204", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	router.Get("/flush", func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.Flush(); err != nil {
			t.Errorf("ResponseController.Flush: %v", err)
		}
		_, _ = w.Write([]byte("ok"))
	})

	for _, tc := range []struct {
		method  string
		path    string
		inertia bool
		want    int
	}{
		{http.MethodPut, "/tasks/1", true, http.StatusSeeOther},
		{http.MethodPatch, "/tasks/1", true, http.StatusSeeOther},
		{http.MethodDelete, "/tasks/1", true, http.StatusSeeOther},
		{http.MethodPost, "/tasks", true, http.StatusFound},
		{http.MethodGet, "/tasks", true, http.StatusFound},
		{http.MethodPut, "/tasks/1", false, http.StatusFound},
		{http.MethodPut, "/tasks/204", true, http.StatusNoContent},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.inertia {
			req.Header.Set("X-Inertia", "true")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s %s (inertia=%v) = %d, want %d", tc.method, tc.path, tc.inertia, rec.Code, tc.want)
		}
	}

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/flush", nil))
	if !rec.Flushed || rec.Body.String() != "ok" {
		t.Fatalf("Flush through Middleware failed: flushed=%v body=%q", rec.Flushed, rec.Body.String())
	}
}

func TestSharedPropsMergeOrderImmutabilityAndConcurrency(t *testing.T) {
	in, err := inertia.New(inertia.Config{
		Render:   newTestRenderer(t, testRootView),
		RootView: "app",
	})
	if err != nil {
		t.Fatal(err)
	}

	sharedPkgMap := inertia.Props{"app": "tjo", "override": "outer"}
	router := chi.NewRouter()
	router.Use(in.Middleware)
	router.Use(inertia.Share(func(*http.Request) inertia.Props { return sharedPkgMap }))
	router.Use(inertia.Share(func(*http.Request) inertia.Props {
		return inertia.Props{"override": "inner", "role": "member"}
	}))
	router.Get("/profile", func(w http.ResponseWriter, r *http.Request) {
		_ = in.Render(w, r, "Profile", inertia.Props{"role": "admin", "pageOnly": true})
	})

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/profile", nil)
			req.Header.Set("X-Inertia", "true")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			var p inertia.Page
			if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
				t.Errorf("unmarshal: %v", err)
				return
			}
			if p.Props["app"] != "tjo" || p.Props["override"] != "inner" || p.Props["role"] != "admin" || p.Props["pageOnly"] != true {
				t.Errorf("merge order wrong: %#v", p.Props)
			}
		}()
	}
	wg.Wait()

	// Package-level map returned by Share must never be mutated.
	if len(sharedPkgMap) != 2 || sharedPkgMap["override"] != "outer" {
		t.Fatalf("shared package map was mutated: %#v", sharedPkgMap)
	}
}

func TestErrorBagsAndValidateErrors(t *testing.T) {
	in, err := inertia.New(inertia.Config{
		Render:   newTestRenderer(t, testRootView),
		RootView: "app",
	})
	if err != nil {
		t.Fatal(err)
	}

	router := chi.NewRouter()
	router.Use(in.Middleware)
	router.Post("/users", func(w http.ResponseWriter, r *http.Request) {
		errs := validate.Errors{"email": "must be an email"}
		if r.URL.Query().Get("empty") == "1" {
			errs = validate.Errors{}
		}
		_ = in.Render(w, r, "Users/New", inertia.Props{
			"bagSeen": inertia.ErrorBag(r),
			"errors":  inertia.Always(errs),
		})
	})

	// Non-empty validate.Errors with X-Inertia-Error-Bag nests under bag name.
	req := httptest.NewRequest(http.MethodPost, "/users", nil)
	req.Header.Set("X-Inertia", "true")
	req.Header.Set("X-Inertia-Error-Bag", "createUser")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var p inertia.Page
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if p.Props["bagSeen"] != "createUser" {
		t.Fatalf("ErrorBag = %v, want createUser", p.Props["bagSeen"])
	}
	errsMap, ok := p.Props["errors"].(map[string]any)
	if !ok {
		t.Fatalf("errors = %#v, want nested map", p.Props["errors"])
	}
	bagMap, ok := errsMap["createUser"].(map[string]any)
	if !ok || bagMap["email"] != "must be an email" {
		t.Fatalf("scoped errors = %#v, want createUser.email", errsMap)
	}

	// Empty validate.Errors stays {} even when X-Inertia-Error-Bag is set.
	req = httptest.NewRequest(http.MethodPost, "/users?empty=1", nil)
	req.Header.Set("X-Inertia", "true")
	req.Header.Set("X-Inertia-Error-Bag", "createUser")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"errors":{}`) {
		t.Fatalf("empty errors with bag = %s, want \"errors\":{}", rec.Body.String())
	}
}

func TestErrorBagAcrossReal303RedirectNestsOnce(t *testing.T) {
	in, err := inertia.New(inertia.Config{
		Render:   newTestRenderer(t, testRootView),
		RootView: "app",
	})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var flashed validate.Errors

	router := chi.NewRouter()
	router.Use(in.Middleware)
	router.Use(inertia.Share(func(*http.Request) inertia.Props {
		return inertia.Props{
			"errors": inertia.AlwaysFunc(func(context.Context) (any, error) {
				mu.Lock()
				defer mu.Unlock()
				out := flashed
				flashed = nil
				if out == nil {
					return validate.Errors{}, nil
				}
				return out, nil
			}),
		}
	}))
	router.Post("/users", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		flashed = validate.Errors{"name": "required"}
		mu.Unlock()
		http.Redirect(w, r, "/users/new", http.StatusSeeOther)
	})
	router.Get("/users/new", func(w http.ResponseWriter, r *http.Request) {
		_ = in.Render(w, r, "Users/New", nil)
	})

	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/users", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Inertia", "true")
	req.Header.Set("X-Inertia-Error-Bag", "createUser")

	// Default http.Client follows the 303 redirect and preserves author headers
	// on the same-origin GET, matching browser fetch/XHR behavior.
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("POST /users: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("final status = %d, want 200", resp.StatusCode)
	}
	var p inertia.Page
	if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	errsMap, ok := p.Props["errors"].(map[string]any)
	if !ok {
		t.Fatalf("errors = %#v, want nested map", p.Props["errors"])
	}
	bagMap, ok := errsMap["createUser"].(map[string]any)
	if !ok || bagMap["name"] != "required" {
		t.Fatalf("errors after 303 = %#v, want single-nested createUser.name=required", errsMap)
	}
}

func TestSharedAlwaysFuncIsDeferredUntilRender(t *testing.T) {
	in, err := inertia.New(inertia.Config{
		Render:   newTestRenderer(t, testRootView),
		RootView: "app",
	})
	if err != nil {
		t.Fatal(err)
	}

	var popCalls atomic.Int32
	router := chi.NewRouter()
	router.Use(in.Middleware)
	router.Use(inertia.Share(func(*http.Request) inertia.Props {
		return inertia.Props{
			"flash": inertia.AlwaysFunc(func(context.Context) (any, error) {
				popCalls.Add(1)
				return "saved", nil
			}),
		}
	}))
	router.Get("/bounce", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/land", http.StatusSeeOther)
	})
	router.Get("/land", func(w http.ResponseWriter, r *http.Request) {
		_ = in.Render(w, r, "Land", nil)
	})

	// A request that redirects without calling Render must never invoke AlwaysFunc.
	req := httptest.NewRequest(http.MethodGet, "/bounce", nil)
	req.Header.Set("X-Inertia", "true")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("GET /bounce = %d, want 303", rec.Code)
	}
	if popCalls.Load() != 0 {
		t.Fatalf("AlwaysFunc ran %d times on a redirecting request, want 0", popCalls.Load())
	}

	// The page that actually renders invokes AlwaysFunc once.
	req = httptest.NewRequest(http.MethodGet, "/land", nil)
	req.Header.Set("X-Inertia", "true")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if popCalls.Load() != 1 {
		t.Fatalf("AlwaysFunc ran %d times after /land, want 1", popCalls.Load())
	}
}

func TestLocationExternalRedirectAndHeaderInjection(t *testing.T) {
	// Inertia visit -> 409 with X-Inertia-Location and Vary.
	req := httptest.NewRequest(http.MethodPost, "/checkout", nil)
	req.Header.Set("X-Inertia", "true")
	rec := httptest.NewRecorder()
	if err := inertia.Location(rec, req, "https://checkout.stripe.com/pay/cs_123"); err != nil {
		t.Fatalf("Location: %v", err)
	}
	if rec.Code != http.StatusConflict || rec.Header().Get("X-Inertia-Location") != "https://checkout.stripe.com/pay/cs_123" {
		t.Fatalf("inertia Location = %d %q", rec.Code, rec.Header().Get("X-Inertia-Location"))
	}
	if !strings.Contains(strings.Join(rec.Header().Values("Vary"), ","), "X-Inertia") {
		t.Fatalf("inertia Location missing Vary: X-Inertia")
	}

	// Normal visit -> 302 redirect.
	req = httptest.NewRequest(http.MethodGet, "/checkout", nil)
	rec = httptest.NewRecorder()
	if err := inertia.Location(rec, req, "https://checkout.stripe.com/pay/cs_123"); err != nil {
		t.Fatalf("Location normal: %v", err)
	}
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://checkout.stripe.com/pay/cs_123" {
		t.Fatalf("normal Location = %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// Header injection characters rejected with ErrBadHeaderValue.
	for _, bad := range []string{"/ok\r\nEvil: 1", "/ok\n", "/ok\x00"} {
		rec = httptest.NewRecorder()
		if err := inertia.Location(rec, req, bad); !errors.Is(err, inertia.ErrBadHeaderValue) {
			t.Fatalf("Location(%q) err = %v, want ErrBadHeaderValue", bad, err)
		}
		if rec.Body.Len() != 0 || rec.Header().Get("Location") != "" || rec.Header().Get("X-Inertia-Location") != "" {
			t.Fatalf("Location(%q) mutated response on error", bad)
		}
	}
}

func TestRenderStatusAndAtomicRootFailure(t *testing.T) {
	in, err := inertia.New(inertia.Config{
		Render:   newTestRenderer(t, testRootView),
		RootView: "app",
	})
	if err != nil {
		t.Fatal(err)
	}

	// First visit 404 HTML
	rec := httptest.NewRecorder()
	if err := in.RenderStatus(rec, httptest.NewRequest(http.MethodGet, "/missing", nil), http.StatusNotFound, "Errors/404", inertia.Props{"status": 404}); err != nil {
		t.Fatalf("RenderStatus HTML: %v", err)
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("RenderStatus HTML code = %d, want 404", rec.Code)
	}
	p := extractDataPage(t, rec.Body.String())
	if p.Component != "Errors/404" {
		t.Fatalf("RenderStatus HTML page = %+v", p)
	}

	// Inertia visit 404 JSON
	req := httptest.NewRequest(http.MethodGet, "/missing", nil)
	req.Header.Set("X-Inertia", "true")
	rec = httptest.NewRecorder()
	if err := in.RenderStatus(rec, req, http.StatusNotFound, "Errors/404", inertia.Props{"status": 404}); err != nil {
		t.Fatalf("RenderStatus JSON: %v", err)
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("RenderStatus JSON code = %d, want 404", rec.Code)
	}

	// Missing root view fails atomically without writing anything, and notifies
	// OnError only once even when both Render.OnError and Adapter.OnError are set.
	var onErrCalls atomic.Int32
	sharedRenderer := newTestRenderer(t, testRootView)
	sharedRenderer.OnError = func(string, error) { onErrCalls.Add(1) }
	badIn, err := inertia.New(inertia.Config{
		Render:   sharedRenderer,
		RootView: "does-not-exist",
		OnError:  func(string, error) { onErrCalls.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	if err := badIn.Render(rec, httptest.NewRequest(http.MethodGet, "/", nil), "Home", nil); err == nil {
		t.Fatal("missing RootView succeeded, want error")
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("missing RootView wrote %d bytes", rec.Body.Len())
	}
	if onErrCalls.Load() != 1 {
		t.Fatalf("root view error invoked OnError %d times, want 1", onErrCalls.Load())
	}
}

func TestCSRFIntegrationWithTjoThroughRouter(t *testing.T) {
	app := tjotest.New(t)
	app.HTTP.Render.Views = fstest.MapFS{
		"app.html": &fstest.MapFile{Data: []byte(`<!doctype html><html><body><div id="app" data-page="{{ .Data.PageJSON }}"></div></body></html>`)},
	}
	in, err := inertia.New(inertia.Config{
		Render:   app.HTTP.Render,
		RootView: "app",
		Version:  "v1",
	})
	if err != nil {
		t.Fatal(err)
	}

	r := app.Router()
	r.Group(func(ir chi.Router) {
		ir.Use(in.Middleware)
		ir.Use(inertia.Share(func(req *http.Request) inertia.Props {
			return inertia.Props{
				"csrf_token": inertia.Always(tjo.CSRFToken(app.HTTP.Session, req)),
			}
		}))
		ir.Get("/login", func(w http.ResponseWriter, req *http.Request) {
			_ = in.Render(w, req, "Auth/Login", nil)
		})
		ir.Post("/login", func(w http.ResponseWriter, req *http.Request) {
			tjo.RotateCSRFToken(app.HTTP.Session, req)
			http.Redirect(w, req, "/dashboard", http.StatusSeeOther)
		})
		ir.Get("/dashboard", func(w http.ResponseWriter, req *http.Request) {
			_ = in.Render(w, req, "Dashboard", nil)
		})
	})

	// 1. First visit issues CSRF token in data-page.
	res := app.Get("/login")
	if res.Code != http.StatusOK {
		t.Fatalf("GET /login = %d, want 200", res.Code)
	}
	loginPage := extractDataPage(t, res.Body.String())
	tok1, _ := loginPage.Props["csrf_token"].(string)
	if tok1 == "" {
		t.Fatalf("missing csrf_token in data-page: %#v", loginPage.Props)
	}

	// 2. Inertia POST without X-CSRF-Token is rejected (403).
	badPost := httptest.NewRequest(http.MethodPost, "/login", nil)
	badPost.Header.Set("X-Inertia", "true")
	if res := app.Do(badPost); res.Code != http.StatusForbidden {
		t.Fatalf("POST /login without X-CSRF-Token = %d, want 403", res.Code)
	}

	// 3. Inertia POST with X-CSRF-Token succeeds, rotates token, and redirects 303.
	goodPost := httptest.NewRequest(http.MethodPost, "/login", nil)
	goodPost.Header.Set("X-Inertia", "true")
	goodPost.Header.Set("X-CSRF-Token", tok1)
	if res := app.Do(goodPost); res.Code != http.StatusSeeOther {
		t.Fatalf("POST /login with X-CSRF-Token = %d, want 303", res.Code)
	}

	// 4. Follow-up Inertia GET carries the newly rotated CSRF token.
	dashReq := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	dashReq.Header.Set("X-Inertia", "true")
	dashReq.Header.Set("X-Inertia-Version", "v1")
	dashRes := app.Do(dashReq)
	if dashRes.Code != http.StatusOK {
		t.Fatalf("GET /dashboard = %d, want 200", dashRes.Code)
	}
	var dashPage inertia.Page
	if err := json.Unmarshal(dashRes.Body.Bytes(), &dashPage); err != nil {
		t.Fatal(err)
	}
	tok2, _ := dashPage.Props["csrf_token"].(string)
	if tok2 == "" || tok2 == tok1 {
		t.Fatalf("csrf_token did not rotate after login: tok1=%q tok2=%q", tok1, tok2)
	}
}
