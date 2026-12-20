package vite_test

import (
	"html/template"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/go-chi/chi/v5"

	"github.com/jimmitjoo/tjo/render"
	"github.com/jimmitjoo/tjo/security"
	"github.com/jimmitjoo/tjo/vite"
)

// A manifest as Vite 5 writes it: a script entry with its CSS, a shared
// chunk with CSS of its own that two chunks import (and that imports one
// back, as Rollup can), and a CSS entry.
const manifest = `{
  "resources/js/app.js": {"file": "assets/app-B1x.js", "src": "resources/js/app.js", "isEntry": true,
    "imports": ["_shared-C2y.js", "_vendor-D3z.js"], "css": ["assets/app-E4a.css"]},
  "resources/js/admin.js": {"file": "assets/admin-F5b.js", "src": "resources/js/admin.js", "isEntry": true,
    "imports": ["_shared-C2y.js"], "css": ["assets/shared-G6c.css"]},
  "_shared-C2y.js": {"file": "assets/shared-C2y.js", "css": ["assets/shared-G6c.css"], "imports": ["_vendor-D3z.js"]},
  "_vendor-D3z.js": {"file": "assets/vendor-D3z.js", "imports": ["_shared-C2y.js"]},
  "resources/css/print.css": {"file": "assets/print-H7d.css", "src": "resources/css/print.css", "isEntry": true}
}`

func build(m string) fstest.MapFS {
	return fstest.MapFS{".vite/manifest.json": {Data: []byte(m)}}
}

func TestProductionTagsComeFromTheManifest(t *testing.T) {
	v, err := vite.New(vite.Config{Manifest: build(manifest), Base: "/public/build/"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := v.Tags("resources/js/app.js", "resources/js/admin.js", "resources/css/print.css")
	if err != nil {
		t.Fatal(err)
	}
	want := `<link rel="stylesheet" href="/public/build/assets/app-E4a.css">` +
		`<link rel="stylesheet" href="/public/build/assets/shared-G6c.css">` +
		`<link rel="stylesheet" href="/public/build/assets/print-H7d.css">` +
		`<script type="module" src="/public/build/assets/app-B1x.js"></script>` +
		`<script type="module" src="/public/build/assets/admin-F5b.js"></script>` +
		`<link rel="modulepreload" href="/public/build/assets/shared-C2y.js">` +
		`<link rel="modulepreload" href="/public/build/assets/vendor-D3z.js">`
	if string(got) != want {
		t.Errorf("tags:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(string(got), "<style") || strings.Contains(string(got), "<script>") {
		t.Error("an inline script or style, which the production CSP blocks")
	}

	if _, err := v.Tags("resources/js/missing.js"); err == nil || !strings.Contains(err.Error(), "not in the manifest") {
		t.Errorf("an entry not in the manifest: %v", err)
	}
	if v.DevCSP() != nil {
		t.Error("DevCSP outside Dev would widen the production CSP")
	}

	amp, err := vite.New(vite.Config{Manifest: build(`{"a.js": {"file": "assets/a&b.js", "isEntry": true}}`), Base: "/b/"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := amp.Tags("a.js"); string(got) != `<script type="module" src="/b/assets/a&amp;b.js"></script>` {
		t.Errorf("a file name with & is not escaped: %s", got)
	}

	old, err := vite.New(vite.Config{Manifest: fstest.MapFS{"manifest.json": {Data: []byte(manifest)}}, Base: "https://cdn.example/build/"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := old.Tags("resources/css/print.css"); string(got) != `<link rel="stylesheet" href="https://cdn.example/build/assets/print-H7d.css">` {
		t.Errorf("a Vite 4 manifest on a CDN base: %s", got)
	}
}

func TestDevTagsPointAtTheDevServer(t *testing.T) {
	v, err := vite.New(vite.Config{Dev: true, DevServer: "http://localhost:5173/"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := v.Tags("resources/js/app.js", "resources/css/print.css")
	if err != nil {
		t.Fatal(err)
	}
	want := `<script type="module" src="http://localhost:5173/@vite/client"></script>` +
		`<script type="module" src="http://localhost:5173/resources/js/app.js"></script>` +
		`<link rel="stylesheet" href="http://localhost:5173/resources/css/print.css">`
	if string(got) != want {
		t.Errorf("dev tags:\n%s\nwant:\n%s", got, want)
	}
	csp := v.DevCSP()
	if csp["script-src"][0] != "http://localhost:5173" || csp["connect-src"][1] != "ws://localhost:5173" {
		t.Errorf("DevCSP %v", csp)
	}
	// It is what security.ExtendCSP takes, which panics on a source it refuses.
	_ = security.ExtendCSP(csp)

	if got, _ := v.Tags("src/a&b.js"); !strings.Contains(string(got), `src="http://localhost:5173/src/a&amp;b.js"`) {
		t.Errorf("a dev entry with & is not escaped: %s", got)
	}
	if _, err := v.Tags("../etc/passwd"); err == nil {
		t.Error("an entry outside the project was written")
	}
}

func TestNewRefusesWhatCouldLeaveAnAttribute(t *testing.T) {
	for _, dev := range []string{"localhost:5173", "http://localhost:5173/src", "http://u:p@localhost:5173", "http://localhost:5173?x=1",
		"javascript:alert(1)", `http://localhost:5173"><script>`, "ftp://localhost"} {
		if _, err := vite.New(vite.Config{Dev: true, DevServer: dev}); err == nil {
			t.Errorf("DevServer %q accepted", dev)
		}
	}
	for _, base := range []string{"", "public/build/", "/public/build", "//evil.example/", "http://cdn.example/", "/a?x=1/", `/a"b/`, "javascript:/x/"} {
		if _, err := vite.New(vite.Config{Manifest: build(manifest), Base: base}); err == nil {
			t.Errorf("Base %q accepted", base)
		}
	}
	for _, file := range []string{"/etc/app.js", "../app.js", "javascript:alert(1)", `assets/a"b.js`, "https://evil.example/a.js", "assets//a.js"} {
		m := `{"a.js": {"file": "` + strings.ReplaceAll(file, `"`, `\"`) + `", "isEntry": true}}`
		if _, err := vite.New(vite.Config{Manifest: build(m), Base: "/b/"}); err == nil {
			t.Errorf("manifest file %q accepted", file)
		}
	}
	if _, err := vite.New(vite.Config{Manifest: fstest.MapFS{}, Base: "/b/"}); err == nil || !strings.Contains(err.Error(), "build.manifest") {
		t.Errorf("a missing manifest: %v", err)
	}
	if _, err := vite.New(vite.Config{Manifest: build("{"), Base: "/b/"}); err == nil {
		t.Error("a broken manifest accepted")
	}
}

// Through the router: a page whose layout calls {{ vite ... }} has the
// hashed file in production and the dev server's in debug.
func TestAViteAssetRendersThroughTheRouter(t *testing.T) {
	views := fstest.MapFS{"home.html": {Data: []byte(`<!doctype html><head>{{ vite "resources/js/app.js" }}</head><body>hi</body>`)}}
	serve := func(cfg vite.Config) string {
		t.Helper()
		v, err := vite.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		funcs := template.FuncMap{}
		maps.Copy(funcs, v.Funcs())
		r := &render.Render{Views: views, Funcs: funcs, Debug: cfg.Dev}
		mux := chi.NewRouter()
		mux.Get("/", func(w http.ResponseWriter, req *http.Request) {
			if err := r.Page(w, req, "home", nil); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
		})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}

	prod := serve(vite.Config{Manifest: build(manifest), Base: "/public/build/"})
	if !strings.Contains(prod, `<script type="module" src="/public/build/assets/app-B1x.js"></script>`) || strings.Contains(prod, "5173") {
		t.Errorf("production page:\n%s", prod)
	}
	dev := serve(vite.Config{Dev: true})
	if !strings.Contains(dev, `<script type="module" src="http://localhost:5173/resources/js/app.js"></script>`) || strings.Contains(dev, "assets/app-B1x.js") {
		t.Errorf("debug page:\n%s", dev)
	}
}
