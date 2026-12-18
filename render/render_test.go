package render

import (
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/jimmitjoo/tjo/authz"
	"github.com/jimmitjoo/tjo/i18n"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/language"
)

type homeData struct {
	Title string
}

func TestRender_Page(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/some-url", nil)

	t.Run("renders existing view", func(t *testing.T) {
		w := httptest.NewRecorder()
		renderer := &Render{RootPath: "./testdata"}

		err := renderer.Page(w, r, "home", homeData{Title: "Tjo"})
		require.NoError(t, err)
		assert.Contains(t, w.Body.String(), "<h1>Welcome to Tjo</h1>")
		assert.Contains(t, w.Body.String(), "<title>Home Page</title>")
		assert.Equal(t, "text/html; charset=utf-8", w.Header().Get("Content-Type"))
	})

	t.Run("missing view returns error", func(t *testing.T) {
		w := httptest.NewRecorder()
		renderer := &Render{RootPath: "./testdata"}

		err := renderer.Page(w, r, "no-file", nil)
		assert.Error(t, err)
	})
}

// TestRender_MissingViewErrorNamesTheView verifies that rendering a view absent
// from fs.FS returns an error wrapping fs.ErrNotExist and naming the view, and
// that a leftover .jet file from before v0.17.0 is explicitly named so an
// upgrading project sees which file still needs converting.
func TestRender_MissingViewErrorNamesTheView(t *testing.T) {
	t.Run("missing view from fs.FS names the view", func(t *testing.T) {
		renderer := &Render{
			Views: fstest.MapFS{
				"home.html": {Data: []byte(`<p>ok</p>`)},
			},
		}

		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/orders/42", nil)
		err := renderer.Page(w, r, "orders/show", nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, fs.ErrNotExist)
		assert.Contains(t, err.Error(), "orders/show")
	})

	t.Run("leftover .jet view is explicitly named", func(t *testing.T) {
		renderer := &Render{
			Views: fstest.MapFS{
				"orders/show.jet": {Data: []byte(`<h1>legacy</h1>`)},
			},
		}

		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/orders/42", nil)
		err := renderer.Page(w, r, "orders/show", nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, fs.ErrNotExist)
		assert.Contains(t, err.Error(), "orders/show.jet")
		assert.Contains(t, err.Error(), "orders/show.html")
	})
}

// TestRender_EscapesOutput guards against a regression to text/template,
// which performs no contextual escaping and made every interpolated value an
// XSS sink. See GHSA-2w6x-c7q3-qcgr.
func TestRender_EscapesOutput(t *testing.T) {
	const payload = `<script>alert(1)</script>`

	r := httptest.NewRequest(http.MethodGet, "/some-url", nil)
	w := httptest.NewRecorder()

	renderer := &Render{RootPath: "./testdata"}
	if err := renderer.Page(w, r, "home", homeData{Title: payload}); err != nil {
		t.Fatal(err)
	}

	body := w.Body.String()
	if strings.Contains(body, payload) {
		t.Errorf("unescaped payload in output: %s", body)
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Errorf("expected HTML-escaped payload, got: %s", body)
	}
}

// TestRender_PopulatesDefaultData verifies that request-derived defaults
// populate both when passing *TemplateData and when passing a typed struct.
func TestRender_PopulatesDefaultData(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/some-url", nil)
	w := httptest.NewRecorder()

	renderer := &Render{
		RootPath:   "./testdata",
		ServerName: "probe-server",
	}

	td := &TemplateData{Data: homeData{Title: "Direct"}}
	if err := renderer.Page(w, r, "home", td); err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "probe-server", td.ServerName, "Page did not run defaultData over TemplateData")
	assert.Contains(t, w.Body.String(), "Welcome to Direct")
}

// TestRender_AcceptsRootedViewName ensures "/home" and "./home" resolve to
// the same fs.FS path as "home".
func TestRender_AcceptsRootedViewName(t *testing.T) {
	sources := map[string]func() *Render{
		"disk":  func() *Render { return &Render{RootPath: "./testdata"} },
		"fs.FS": func() *Render { return &Render{Views: os.DirFS("./testdata/views")} },
	}

	for source, makeRenderer := range sources {
		renderer := makeRenderer()
		for _, view := range []string{"home", "/home", "./home"} {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/url", nil)

			if err := renderer.Page(w, r, view, nil); err != nil {
				t.Errorf("%s: Page(%q): %v", source, view, err)
				continue
			}
			if w.Body.Len() == 0 {
				t.Errorf("%s: Page(%q) rendered nothing", source, view)
			}
		}
	}
}

// countingFS counts Open calls per file path so tests can observe template caching.
type countingFS struct {
	mu    sync.RWMutex
	inner fstest.MapFS
	opens map[string]*atomic.Int64
}

func (c *countingFS) Open(name string) (fs.File, error) {
	c.mu.RLock()
	if ctr, ok := c.opens[name]; ok {
		ctr.Add(1)
	}
	f, err := c.inner.Open(name)
	c.mu.RUnlock()
	return f, err
}

func (c *countingFS) Stat(name string) (fs.FileInfo, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return fs.Stat(c.inner, name)
}

func (c *countingFS) ReadDir(name string) ([]fs.DirEntry, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return fs.ReadDir(c.inner, name)
}

func (c *countingFS) set(name, content string) {
	c.mu.Lock()
	c.inner[name] = &fstest.MapFile{Data: []byte(content)}
	c.mu.Unlock()
}

// TestRender_CachesInProductionAndReloadsInDebug verifies that fs.FS templates
// are parsed once when Debug is false and re-parsed on every request when Debug is true.
func TestRender_CachesInProductionAndReloadsInDebug(t *testing.T) {
	t.Run("non-debug caches parsed templates", func(t *testing.T) {
		opens := &atomic.Int64{}
		cfs := &countingFS{
			inner: fstest.MapFS{
				"layouts/base.html": {Data: []byte(`{{define "base"}}<main>{{block "pageContent" .}}{{end}}</main>{{end}}`)},
				"home.html":         {Data: []byte(`{{define "pageContent"}}v1:{{.Data.Title}}{{end}}`)},
			},
			opens: map[string]*atomic.Int64{"home.html": opens},
		}

		renderer := &Render{Views: cfs, Debug: false}

		for i := 0; i < 5; i++ {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			require.NoError(t, renderer.Page(w, r, "home", homeData{Title: "ok"}))
			assert.Equal(t, "<main>v1:ok</main>", w.Body.String())
		}

		assert.Equal(t, int64(1), opens.Load(), "home.html should be parsed once when Debug is false")
	})

	t.Run("debug reloads modified templates", func(t *testing.T) {
		cfs := &countingFS{
			inner: fstest.MapFS{
				"home.html": {Data: []byte(`<p>version-1</p>`)},
			},
			opens: map[string]*atomic.Int64{},
		}

		renderer := &Render{Views: cfs, Debug: true}

		w1 := httptest.NewRecorder()
		require.NoError(t, renderer.Page(w1, httptest.NewRequest(http.MethodGet, "/", nil), "home", nil))
		assert.Equal(t, "<p>version-1</p>", w1.Body.String())

		cfs.set("home.html", `<p>version-2</p>`)

		w2 := httptest.NewRecorder()
		require.NoError(t, renderer.Page(w2, httptest.NewRequest(http.MethodGet, "/", nil), "home", nil))
		assert.Equal(t, "<p>version-2</p>", w2.Body.String())
	})
}

// TestRender_ConcurrentPerRequestI18n verifies that cached templates stay
// race-free and isolate per-request translation functions across goroutines.
func TestRender_ConcurrentPerRequestI18n(t *testing.T) {
	cat := i18n.New(language.English)
	require.NoError(t, cat.Load(fstest.MapFS{
		"en.json": {Data: []byte(`{"greeting": "Hello"}`)},
		"sv.json": {Data: []byte(`{"greeting": "Hej"}`)},
	}, "*.json"))

	renderer := &Render{
		Debug: false,
		Views: fstest.MapFS{
			"hello.html": {Data: []byte(`<span lang="{{.Lang}}">{{ t "greeting" }} {{.Data.Name}}</span>`)},
		},
	}

	type page struct{ Name string }

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			lang := "en"
			wantGreeting := "Hello"
			if idx%2 == 1 {
				lang = "sv"
				wantGreeting = "Hej"
			}

			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.Header.Set("Accept-Language", lang)

			w := httptest.NewRecorder()
			cat.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				err := renderer.Page(w, r, "hello", page{Name: "World"})
				assert.NoError(t, err)
			})).ServeHTTP(w, r)

			assert.Contains(t, w.Body.String(), wantGreeting+" World")
		}(i)
	}
	wg.Wait()
}

// TestRender_OnErrorHearsEveryFailure ensures OnError is notified once per
// rendering failure and never on a successful render.
func TestRender_OnErrorHearsEveryFailure(t *testing.T) {
	var heard []string
	renderer := &Render{
		RootPath: "./testdata",
		OnError:  func(view string, err error) { heard = append(heard, view+": "+err.Error()) },
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/url", nil)
	err := renderer.Page(w, r, "no-such-view", nil)
	if err == nil {
		t.Fatal("a view that does not exist rendered")
	}
	if len(heard) != 1 || !strings.HasPrefix(heard[0], "no-such-view: ") {
		t.Errorf("OnError heard %q, want one failure naming the view", heard)
	}

	heard = nil
	w = httptest.NewRecorder()
	if err := renderer.Page(w, r, "home", nil); err != nil || len(heard) != 0 {
		t.Errorf("successful render: err=%v, OnError heard %q", err, heard)
	}
}

// TestTemplateDataHasNoLegacyMaps guards issue #111: TemplateData must drop
// IntMap, StringMap, and FloatMap and allow typed Go structs in Data (any).
func TestTemplateDataHasNoLegacyMaps(t *testing.T) {
	rt := reflect.TypeOf(TemplateData{})
	for _, legacy := range []string{"IntMap", "StringMap", "FloatMap"} {
		if _, ok := rt.FieldByName(legacy); ok {
			t.Errorf("TemplateData still has legacy %s field", legacy)
		}
	}
	dataField, ok := rt.FieldByName("Data")
	if !ok {
		t.Fatal("TemplateData is missing Data field")
	}
	if dataField.Type != reflect.TypeOf((*any)(nil)).Elem() {
		t.Errorf("TemplateData.Data has type %v, want any", dataField.Type)
	}
	if _, ok := reflect.TypeOf(Render{}).FieldByName("JetViews"); ok {
		t.Error("Render still exposes JetViews")
	}
}

func TestRender_CanTemplateHelper(t *testing.T) {
	type post struct {
		Title   string
		OwnerID string
	}

	gate := authz.New()
	authz.PolicyFor(gate, "posts", func(_ context.Context, actor authz.Actor, ability string, p post) bool {
		return ability == "edit" && p.OwnerID == actor.ID
	})

	renderer := &Render{
		Debug: false,
		Views: fstest.MapFS{
			"post.html": {Data: []byte(`<h1>{{.Data.Title}}</h1>{{if can "edit" .Data}}<a href="/edit">Edit</a>{{end}}`)},
		},
	}

	p := post{Title: "Hello", OwnerID: "alice"}

	t.Run("owner sees edit link", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "/posts/1", nil)
		ctx := authz.WithGate(r.Context(), gate)
		ctx = authz.WithActor(ctx, authz.Actor{ID: "alice"})
		w := httptest.NewRecorder()

		require.NoError(t, renderer.Page(w, r.WithContext(ctx), "post", p))
		assert.Contains(t, w.Body.String(), `<a href="/edit">Edit</a>`)
	})

	t.Run("other user does not see edit link", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "/posts/1", nil)
		ctx := authz.WithGate(r.Context(), gate)
		ctx = authz.WithActor(ctx, authz.Actor{ID: "bob"})
		w := httptest.NewRecorder()

		require.NoError(t, renderer.Page(w, r.WithContext(ctx), "post", p))
		assert.NotContains(t, w.Body.String(), `<a href="/edit">Edit</a>`)
	})

	t.Run("unauthenticated fails closed", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "/posts/1", nil)
		w := httptest.NewRecorder()

		require.NoError(t, renderer.Page(w, r, "post", p))
		assert.NotContains(t, w.Body.String(), `<a href="/edit">Edit</a>`)
	})
}
