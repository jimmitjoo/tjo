package render

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

// planFunc is a request function: the plan the request's X-Plan header
// names, as a feature flag or a user's role would come from its context.
func planFunc(r *http.Request) any {
	return func(want string) bool { return r.Header.Get("X-Plan") == want }
}

func renderWithPlan(t *testing.T, g *Render, view, plan string) (string, error) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("X-Plan", plan)
	w := httptest.NewRecorder()
	err := g.Page(w, r, view, nil)
	return w.Body.String(), err
}

// A function from RequestFuncs is bound to the request being rendered, in
// the view and in the layout and partials it uses, and each of requests
// rendered at once gets its own (#174).
func TestRequestFuncsAreBoundToTheRequest(t *testing.T) {
	g := &Render{
		Views: fstest.MapFS{
			"layouts/base.html": {Data: []byte(`{{define "base"}}<nav>{{if plan "pro"}}pro-nav{{end}}</nav>{{template "content" .}}{{end}}`)},
			"home.html":         {Data: []byte(`{{template "base" .}}{{define "content"}}<p>{{if plan "pro"}}pro{{else}}free{{end}}</p>{{end}}`)},
		},
		RequestFuncs: map[string]func(*http.Request) any{"plan": planFunc},
	}

	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			plan, want := "free", "<nav></nav><p>free</p>"
			if i%2 == 0 {
				plan, want = "pro", "<nav>pro-nav</nav><p>pro</p>"
			}
			got, err := renderWithPlan(t, g, "home", plan)
			if err != nil {
				t.Errorf("render: %v", err)
				return
			}
			if !strings.Contains(got, want) {
				t.Errorf("a %s request rendered %q, want %q", plan, got, want)
			}
		}()
	}
	wg.Wait()
}

// The built-in t, n and can stay what they are: a request function by one
// of those names does not replace them.
func TestRequestFuncsDoNotReplaceTheBuiltIns(t *testing.T) {
	g := &Render{
		Views:        fstest.MapFS{"home.html": {Data: []byte(`{{ t "greeting" }}`)}},
		RequestFuncs: map[string]func(*http.Request) any{"t": func(*http.Request) any { return func(string) string { return "REPLACED" } }},
	}
	got, err := renderWithPlan(t, g, "home", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "REPLACED") || !strings.Contains(got, "greeting") {
		t.Errorf("the built-in t was replaced: %q", got)
	}
}

// A factory that returns something that is not a function is an error of
// the render, named, and not a panic in html/template. A nil factory is
// not a function the views can call.
func TestARequestFuncThatIsNotAFunctionIsAnError(t *testing.T) {
	var heard string
	g := &Render{
		Views:        fstest.MapFS{"home.html": {Data: []byte(`{{ plan "pro" }}`)}},
		RequestFuncs: map[string]func(*http.Request) any{"plan": func(*http.Request) any { return nil }},
		OnError:      func(view string, err error) { heard = err.Error() },
	}
	if _, err := renderWithPlan(t, g, "home", "pro"); err == nil || !strings.Contains(err.Error(), `"plan"`) {
		t.Errorf("a factory returning nil rendered, or the error does not name it: %v", err)
	}
	if heard == "" {
		t.Error("OnError did not hear the failure")
	}

	g = &Render{
		Views:        fstest.MapFS{"home.html": {Data: []byte(`{{ plan "pro" }}`)}},
		RequestFuncs: map[string]func(*http.Request) any{"plan": nil},
	}
	if _, err := renderWithPlan(t, g, "home", "pro"); err == nil {
		t.Error("a view rendered a function whose factory is nil")
	}
}

// Block renders through the same path as Page, so a block swapped in by
// htmx calls the request's functions too (#524).
func TestRequestFuncsAreBoundInABlock(t *testing.T) {
	g := &Render{
		Views: fstest.MapFS{
			"home.html": {Data: []byte(`<main>{{block "rows" .}}<tr>{{if plan "pro"}}pro{{else}}free{{end}}</tr>{{end}}</main>`)},
		},
		RequestFuncs: map[string]func(*http.Request) any{"plan": planFunc},
	}
	for plan, want := range map[string]string{"pro": "<tr>pro</tr>", "free": "<tr>free</tr>"} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("X-Plan", plan)
		w := httptest.NewRecorder()
		if err := g.Block(w, r, "home", "rows", nil); err != nil {
			t.Fatal(err)
		}
		if got := w.Body.String(); got != want {
			t.Errorf("a %s block rendered %q, want %q", plan, got, want)
		}
	}
}
