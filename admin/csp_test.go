package admin

import (
	"database/sql"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/internal/csphtml"
)

// Production sends script-src 'self' and style-src 'self'. Under it an inline
// <style> leaves the panel unstyled, and an inline handler does not run, so
// select-all is dead and a delete is sent without its confirmation (#253).
func TestTemplatesPassProductionCSP(t *testing.T) {
	err := fs.WalkDir(templateFiles, "templates", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := fs.ReadFile(templateFiles, path)
		if err != nil {
			return err
		}
		for _, v := range csphtml.Check(string(raw)) {
			t.Errorf("%s violates production CSP: %s", path, v)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// staticPanel is a panel with nothing but a custom page, which is all the
// static route needs: somebody who may open something in the panel.
func staticPanel(authorizer Authorizer) *Panel {
	panel := New(Config{Authorizer: authorizer})
	panel.AddPage(Page{Path: "hello", Title: "Hello", Body: func(Context) (Content, error) { return "hi", nil }})
	return panel
}

func TestStaticFilesAreServedWithTheirTypes(t *testing.T) {
	h := staticPanel(AllowAll).Handler("/admin")

	for _, tc := range []struct{ path, contentType string }{
		{"/_static/panel.css", "text/css; charset=utf-8"},
		{"/_static/panel.js", "text/javascript; charset=utf-8"},
	} {
		rec := get(t, h, tc.path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", tc.path, rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != tc.contentType {
			t.Errorf("GET %s Content-Type = %q, want %q", tc.path, got, tc.contentType)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("GET %s X-Content-Type-Options = %q, want nosniff", tc.path, got)
		}
		if rec.Body.Len() == 0 {
			t.Errorf("GET %s: empty body", tc.path)
		}
		// Not versioned: the browser has to ask again, or a deploy leaves it
		// running last release's script.
		if got := rec.Header().Get("Cache-Control"); got != "private, no-cache" {
			t.Errorf("GET %s Cache-Control = %q, want private, no-cache", tc.path, got)
		}
	}
}

// The URL the layout links carries a hash of the file, so it can be cached
// for good; a stale or made-up hash cannot.
func TestVersionedStaticURLsAreCachedAndRevalidate(t *testing.T) {
	h := staticPanel(AllowAll).Handler("/admin")

	url := staticURL("", "panel.css")
	rec := get(t, h, url)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d", url, rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, max-age=31536000, immutable" {
		t.Errorf("versioned Cache-Control = %q", got)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag")
	}

	if got := get(t, h, "/_static/panel.css?v=stale").Header().Get("Cache-Control"); got != "private, no-cache" {
		t.Errorf("a stale version is cached: %q", got)
	}

	req := httptest.NewRequest("GET", "/_static/panel.css", nil)
	req.Header.Set("If-None-Match", etag)
	again := httptest.NewRecorder()
	h.ServeHTTP(again, req)
	if again.Code != http.StatusNotModified {
		t.Errorf("revalidation with the ETag: %d, want 304", again.Code)
	}
}

func TestAnUnknownStaticFileIs404(t *testing.T) {
	h := staticPanel(AllowAll).Handler("/admin")
	for _, path := range []string{"/_static/nope.css", "/_static/", "/_static/..%2fadmin.go", "/_static/templates/layout.html"} {
		if code := get(t, h, path).Code; code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", path, code)
		}
	}
}

// The static files are part of the panel, behind its authorizer, and answer
// as the dashboard does: an anonymous visitor gets 404, so a scanner cannot
// find the panel by asking for its stylesheet; a known account that may open
// nothing gets 403.
func TestStaticFilesAreBehindThePanelsAuthorizer(t *testing.T) {
	for _, path := range []string{"/_static/panel.css", "/_static/panel.js", staticURL("", "panel.js")} {
		if code := get(t, staticPanel(DenyAll).Handler("/admin"), path).Code; code != http.StatusNotFound {
			t.Errorf("anonymous GET %s: %d, want 404", path, code)
		}
		if code := get(t, New(Config{}).Handler("/admin"), path).Code; code != http.StatusNotFound {
			t.Errorf("GET %s from a panel with no authorizer: %d, want 404", path, code)
		}
		forbidden := staticPanel(AuthorizerFunc(func(Context, Query) error { return ErrForbidden }))
		if code := get(t, forbidden.Handler("/admin"), path).Code; code != http.StatusForbidden {
			t.Errorf("forbidden GET %s: %d, want 403", path, code)
		}
	}
}

var (
	stylesheetLink = regexp.MustCompile(`<link rel="stylesheet" href="([^"]+)">`)
	scriptTag      = regexp.MustCompile(`<script src="([^"]+)" defer></script>`)
)

// The list and form screens, through the router at a non-root mount and at
// the root: no inline style or script, the confirmations as data-confirm
// attributes, and the stylesheet and script linked under the mount, where
// the same router serves them.
func TestRenderedScreensPassProductionCSP(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		for _, mount := range []string{"/admin", ""} {
			t.Run("mount="+mount, func(t *testing.T) {
				panel := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
				panel.Register(
					Resource{Model: Article{}, Table: "articles", BulkActions: []BulkAction{
						{Name: "publish", Label: `Pub"lish <it>`, Confirm: true, Run: func(Context, []string) error { return nil }},
						{Name: "touch", Label: "Touch", Run: func(Context, []string) error { return nil }},
					}},
					Resource{Model: Author{}, Table: "authors"},
				)

				mux := http.NewServeMux()
				if mount == "" {
					mux.Handle("/", panel.Handler("/"))
				} else {
					mux.Handle(mount+"/", http.StripPrefix(mount, panel.Handler(mount)))
				}

				for _, path := range []string{"/", "/r/articles", "/r/articles/new", "/r/articles/1"} {
					rec := get(t, mux, mount+path)
					if rec.Code != http.StatusOK {
						t.Fatalf("GET %s: %d", mount+path, rec.Code)
					}
					body := rec.Body.String()

					for _, v := range csphtml.Check(body) {
						t.Errorf("GET %s violates production CSP: %s", mount+path, v)
					}

					for name, re := range map[string]*regexp.Regexp{"stylesheet": stylesheetLink, "script": scriptTag} {
						m := re.FindStringSubmatch(body)
						if m == nil {
							t.Errorf("GET %s links no %s", mount+path, name)
							continue
						}
						href := strings.ReplaceAll(m[1], "&amp;", "&")
						if !strings.HasPrefix(href, mount+"/_static/") {
							t.Errorf("GET %s: %s %q is not under the mount %q", mount+path, name, href, mount)
						}
						asset := get(t, mux, href)
						if asset.Code != http.StatusOK || asset.Header().Get("Cache-Control") != "private, max-age=31536000, immutable" {
							t.Errorf("GET %s (linked from %s): %d, Cache-Control %q", href, mount+path, asset.Code, asset.Header().Get("Cache-Control"))
						}
					}
				}

				list := get(t, mux, mount+"/r/articles").Body.String()
				for _, want := range []string{
					`data-confirm="Delete the selected records? This cannot be undone."`,
					// A label goes through the attribute context and is
					// escaped there, never into a JavaScript string.
					`data-confirm="Pub&#34;lish &lt;it&gt; the selected records?"`,
					`data-opens="column-filters"`,
					`id="all"`,
				} {
					if !strings.Contains(list, want) {
						t.Errorf("the list does not contain %s", want)
					}
				}
				if strings.Count(list, "data-confirm=") != 2 {
					t.Errorf("the list has %d data-confirm attributes, want 2 (delete and publish, not touch)", strings.Count(list, "data-confirm="))
				}

				form := get(t, mux, mount+"/r/articles/1").Body.String()
				if !strings.Contains(form, `data-confirm="Delete this Article? This cannot be undone."`) {
					t.Error("the edit screen's delete form asks nothing first")
				}
			})
		}
	})
}
