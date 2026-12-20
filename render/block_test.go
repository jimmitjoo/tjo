package render

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// A handler answers an htmx request with one block of its view and any
// other request with the whole page, through the router; the block has the
// page's defaults, CSRF token included, and the response says it varies by
// HX-Request (#176).
func TestRender_BlockThroughTheRouter(t *testing.T) {
	var heard []string
	renderer := &Render{RootPath: "./testdata", OnError: func(view string, err error) { heard = append(heard, view) }}
	contacts := []string{"Ada", "Grace"}
	mux := chi.NewRouter()
	mux.Get("/contacts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Accept-Encoding")
		td := &TemplateData{CSRFToken: "tok-123", Data: contacts}
		var err error
		if r.Header.Get("HX-Request") == "true" {
			err = renderer.Block(w, r, "contacts", "rows", td)
		} else {
			err = renderer.Page(w, r, "contacts", td)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	mux.Get("/missing-block", func(w http.ResponseWriter, r *http.Request) {
		if err := renderer.Block(w, r, "contacts", "no-such-block", nil); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	get := func(path string, htmx bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if htmx {
			req.Header.Set("HX-Request", "true")
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}

	page := get("/contacts", false)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "<html") || !strings.Contains(page.Body.String(), "<td>Ada</td>") {
		t.Fatalf("the page: %d\n%s", page.Code, page.Body.String())
	}

	block := get("/contacts", true)
	body := block.Body.String()
	if block.Code != http.StatusOK {
		t.Fatalf("the block: %d %s", block.Code, body)
	}
	if strings.Contains(body, "<html") || strings.Contains(body, "<h1>") || strings.Contains(body, "<table") {
		t.Errorf("the block has the layout or the page around it:\n%s", body)
	}
	if body != `<tr><td>Ada</td></tr><tr><td>Grace</td></tr><input type="hidden" name="csrf_token" value="tok-123">` {
		t.Errorf("the block is not the rows with the token:\n%s", body)
	}
	if got := block.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("Content-Type %q", got)
	}
	if got := block.Header().Values("Vary"); len(got) != 2 || got[0] != "Accept-Encoding" || got[1] != "HX-Request" {
		t.Errorf("Vary %q, want Accept-Encoding kept and HX-Request added: the block and the page share a URL", got)
	}
	if got := page.Header().Values("Vary"); len(got) != 1 {
		t.Errorf("the page's Vary %q: Page leaves it to the handler", got)
	}

	heard = nil
	if err := renderer.Block(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil), "contacts", "", nil); err == nil || len(heard) != 1 {
		t.Errorf("an empty block name: %v, heard %v", err, heard)
	}

	heard = nil
	missing := get("/missing-block", true)
	if missing.Code != http.StatusInternalServerError || !strings.Contains(missing.Body.String(), `"no-such-block"`) {
		t.Errorf("an undefined block: %d %s", missing.Code, missing.Body.String())
	}
	if len(heard) != 1 || heard[0] != "contacts" {
		t.Errorf("OnError heard %v, want the view once", heard)
	}
}
