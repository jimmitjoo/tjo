package render_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/jimmitjoo/tjo/render"
)

type discardRW struct {
	header http.Header
}

func (w *discardRW) reset()                      { clear(w.header) }
func (w *discardRW) Header() http.Header         { return w.header }
func (w *discardRW) WriteHeader(int)             {}
func (w *discardRW) Write(p []byte) (int, error) { return len(p), nil }

func newBenchRender() *render.Render {
	return &render.Render{
		Views: fstest.MapFS{
			"layouts/base.html": &fstest.MapFile{
				Data: []byte(`{{ define "base" }}<!doctype html><html lang="{{ .Lang }}"><body>{{ template "content" . }}</body></html>{{ end }}`),
			},
			"items.html": &fstest.MapFile{
				Data: []byte(`{{ define "content" }}<h1>{{ .Data.Title }}</h1>{{ template "rows" . }}{{ end }}{{ define "rows" }}<ul>{{ range .Data.Items }}<li>{{ . }}</li>{{ end }}</ul>{{ end }}`),
			},
		},
	}
}

// BenchmarkTjoRenderPage measures cached html/template layout + page rendering
// through render.Render.Page.
func BenchmarkTjoRenderPage(b *testing.B) {
	r := newBenchRender()
	req := httptest.NewRequest(http.MethodGet, "/items", nil)
	data := struct {
		Title string
		Items []string
	}{
		Title: "Catalog",
		Items: []string{"Alpha", "Beta", "Gamma", "Delta", "Epsilon"},
	}
	rw := &discardRW{header: make(http.Header, 4)}

	// Warm the template cache as production serves it.
	if err := r.Page(rw, req, "items", data); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rw.reset()
		if err := r.Page(rw, req, "items", data); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkTjoRenderBlock measures cached fragment block rendering through
// render.Render.Block.
func BenchmarkTjoRenderBlock(b *testing.B) {
	r := newBenchRender()
	req := httptest.NewRequest(http.MethodGet, "/items", nil)
	data := struct {
		Title string
		Items []string
	}{
		Title: "Catalog",
		Items: []string{"Alpha", "Beta", "Gamma", "Delta", "Epsilon"},
	}
	rw := &discardRW{header: make(http.Header, 4)}

	if err := r.Block(rw, req, "items", "rows", data); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rw.reset()
		if err := r.Block(rw, req, "items", "rows", data); err != nil {
			b.Fatal(err)
		}
	}
}
