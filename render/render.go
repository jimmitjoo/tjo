package render

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"text/template/parse"

	"github.com/alexedwards/scs/v2"
	"github.com/jimmitjoo/tjo/authz"
	"github.com/jimmitjoo/tjo/i18n"
	"github.com/jimmitjoo/tjo/internal/httpheader"
)

// Render renders HTML views using Go's standard html/template package.
//
// Templates are read from Views (an fs.FS) or from RootPath/views on disk when
// Views is nil. When Debug is false, parsed templates are cached in memory per
// view name; when Debug is true, templates are re-parsed on every request.
type Render struct {
	RootPath   string
	Secure     bool
	Debug      bool
	Port       string
	ServerName string

	// Views is where templates are read from. Nil means RootPath/views on disk.
	Views fs.FS

	// Funcs registers application-defined template functions. Built-in i18n
	// functions ("t" and "n") are always available per request.
	Funcs template.FuncMap

	// RequestFuncs registers template functions bound to the request being
	// rendered, as the built-in t, n and can are. Each factory is called once
	// per render with the request and returns the function the views call,
	// so it can read the request's context:
	//
	//	app.HTTP.Render.RequestFuncs = map[string]func(*http.Request) any{
	//		"flag": func(r *http.Request) any {
	//			return func(name string) bool { return flags.Enabled(r.Context(), name) }
	//		},
	//	}
	//
	// A name here replaces the same name in Funcs, and never t, n or can. A
	// factory that returns something html/template cannot call is an error
	// of the render. Set it before serving, as Funcs (#174).
	RequestFuncs map[string]func(*http.Request) any

	Session *scs.SessionManager

	// Gate, when set, is used by the built-in "can" template function when no
	// authz.Gate was attached to the request context via middleware.
	Gate *authz.Gate

	// OnError, when set, is told about every view that failed to render,
	// before the error goes back to the handler. The handlers tjo generates
	// log that error and return, or answer 500: tjotest sets this to fail the
	// test instead, and an application can set it to count or report failures.
	OnError func(view string, err error)

	cacheMu sync.RWMutex
	cache   map[string]*cachedTemplate
}

type cachedTemplate struct {
	tmpl     *template.Template
	execName string
}

// failed tells OnError about err, if there is one, and passes it on.
func (g *Render) failed(view string, err error) error {
	if err != nil && g.OnError != nil {
		g.OnError(view, err)
	}
	return err
}

// TemplateData is the root value passed to every HTML template.
//
// Request-derived fields are populated automatically on every render:
//   - CSRFToken: CSRF protection token for forms (<input type="hidden" name="csrf_token" value="{{.CSRFToken}}">)
//   - Flash: One-time flash message from session (auto-removed after display)
//   - Error: One-time error message from session (auto-removed after display)
//   - IsAuthenticated: True if "userID" exists in session
//   - Lang: Negotiated BCP 47 tag, for <html lang="{{.Lang}}">
//   - Dir: "ltr" or "rtl", for <html dir="{{.Dir}}">
//   - Secure: Whether the connection is HTTPS
//   - ServerName: The server name from configuration
//   - Port: The port the server is running on
//
// Pass any typed Go struct directly to Page(w, r, view, myStruct); it is
// wrapped in TemplateData and exposed to the template as .Data:
//
//	type homePage struct {
//	    Title string
//	}
//	err := h.App.HTTP.Render.Page(w, r, "home", homePage{Title: "Welcome"})
//
// In the template:
//
//	<h1>{{ .Data.Title }}</h1>
//	{{ if .Flash }}<div class="alert">{{ .Flash }}</div>{{ end }}
//	<input type="hidden" name="csrf_token" value="{{ .CSRFToken }}">
type TemplateData struct {
	IsAuthenticated bool   // True if user is logged in (userID in session)
	CSRFToken       string // CSRF protection token for forms

	// Lang is the negotiated BCP 47 tag, for <html lang="...">.
	Lang string
	// Dir is "ltr" or "rtl", for <html dir="...">. A right-to-left reader
	// needs the layout mirrored, not only the words replaced.
	Dir        string
	Port       string // Server port
	ServerName string // Server name
	Secure     bool   // True if HTTPS
	Error      string // One-time error message (from session)
	Flash      string // One-time flash message (from session)

	// Errors and Old are a failed form's field messages and submitted values,
	// set once after tjo's RedirectWithErrors. Indexing a missing field gives
	// "", so templates can use {{ index .Old "email" }} unconditionally.
	Errors map[string]string
	Old    map[string]string

	// Data holds the typed page-specific value passed by the handler.
	Data any
}

func (g *Render) defaultData(td *TemplateData, r *http.Request) *TemplateData {
	td.Secure = g.Secure
	td.ServerName = g.ServerName
	td.Port = g.Port

	// The token lives in the session, so the renderer reads it from there
	// rather than from a package-level helper that depends on being inside a
	// particular middleware. See csrf.go.
	if g.Session != nil {
		td.CSRFToken = g.Session.GetString(r.Context(), "_csrf_token")
		if g.Session.Exists(r.Context(), "userID") {
			td.IsAuthenticated = true
		}
		td.Error = g.Session.PopString(r.Context(), "error")
		td.Flash = g.Session.PopString(r.Context(), "flash")
		td.Errors = popJSONMap(g.Session, r, SessionErrorsKey)
		td.Old = popJSONMap(g.Session, r, SessionOldKey)
	}

	printer := i18n.From(r.Context())
	td.Lang = printer.Tag().String()
	td.Dir = string(printer.Dir())

	return td
}

// Session keys RedirectWithErrors writes and the next render reads.
const (
	SessionErrorsKey = "_errors"
	SessionOldKey    = "_old"
)

func popJSONMap(s *scs.SessionManager, r *http.Request, key string) map[string]string {
	raw := s.PopString(r.Context(), key)
	if raw == "" {
		return nil
	}
	var m map[string]string
	if json.Unmarshal([]byte(raw), &m) != nil {
		return nil
	}
	return m
}

// Page renders an HTML template view with typed page data.
//
// data may be nil, a *TemplateData / TemplateData, or any typed Go struct or
// value (which is placed into TemplateData.Data alongside the automatic
// request-derived fields).
func (g *Render) Page(w http.ResponseWriter, r *http.Request, view string, data any) error {
	return g.failed(view, g.page(w, r, view, "", data))
}

// Block renders one named template of a view, such as {{ define "rows" }}
// in contacts.html, with the same data Page gives the whole view: an htmx
// request swapped into part of the page gets that part, not the layout
// around it (#176).
//
//	htmx.Vary(w) // the page and its block share this URL
//	if htmx.IsRequest(r) {
//	    return h.App.HTTP.Render.Block(w, r, "contacts", "rows", data)
//	}
//	return h.App.HTTP.Render.Page(w, r, "contacts", data)
//
// It adds HX-Request to Vary, keeping what is there, because the page and
// its block share a URL and a cache must not hand out one for the other;
// htmx.Vary before the branch says so for the page too. A view that does
// not define block is an error, which OnError hears as for Page.
func (g *Render) Block(w http.ResponseWriter, r *http.Request, view, block string, data any) error {
	if block == "" {
		return g.failed(view, fmt.Errorf("render: Block(%q) needs the name of a block", view))
	}
	return g.failed(view, g.page(w, r, view, block, data))
}

// page renders view, or only its template named block when block is set.
func (g *Render) page(w http.ResponseWriter, r *http.Request, view, block string, data any) error {
	views := g.Views
	if views == nil {
		views = os.DirFS(filepath.Join(g.RootPath, "views"))
	}

	// An fs.FS name is unrooted: "/home" and "./home" are invalid there, so
	// normalize before stat/parse.
	name := strings.TrimPrefix(path.Clean("/"+view), "/")

	ct, err := g.loadTemplate(views, name)
	if err != nil {
		return err
	}
	execName := ct.execName
	if block != "" {
		if ct.tmpl.Lookup(block) == nil {
			return fmt.Errorf("render: view %q defines no block %q", view, block)
		}
		execName = block
	}

	var td *TemplateData
	switch v := data.(type) {
	case nil:
		td = &TemplateData{}
	case *TemplateData:
		if v == nil {
			td = &TemplateData{}
		} else {
			td = v
		}
	case TemplateData:
		copyVal := v
		td = &copyVal
	default:
		td = &TemplateData{Data: v}
	}
	td = g.defaultData(td, r)

	// Clone before binding request-scoped translation helpers so the cached
	// template is never executed or mutated directly across concurrent requests.
	execTmpl, err := ct.tmpl.Clone()
	if err != nil {
		return err
	}

	printer := i18n.From(r.Context())
	reqCtx := r.Context()
	if _, ok := authz.GateFrom(reqCtx); !ok && g.Gate != nil {
		reqCtx = authz.WithGate(reqCtx, g.Gate)
	}
	for name, factory := range g.RequestFuncs {
		if factory == nil || builtinFuncs[name] {
			continue
		}
		if err := addFunc(execTmpl, name, factory(r)); err != nil {
			return err
		}
	}
	execTmpl.Funcs(template.FuncMap{
		"t": func(key string, args ...any) string { return printer.T(key, args...) },
		"n": func(key string, count int, args ...any) string { return printer.N(key, count, args...) },
		"can": func(ability string, subject ...any) bool {
			var target any
			if len(subject) > 0 {
				target = subject[0]
			}
			return authz.Allows(reqCtx, ability, target)
		},
	})

	// Execute into a buffer rather than directly to w: a template that fails
	// halfway would otherwise have already committed HTTP 200 and partial HTML
	// before the handler can respond with Error500.
	var buf bytes.Buffer
	if err := execTmpl.ExecuteTemplate(&buf, execName, td); err != nil {
		return err
	}

	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	}
	if block != "" {
		httpheader.AddVary(w.Header(), "HX-Request")
	}
	_, err = buf.WriteTo(w)
	return err
}

// builtinFuncs are the functions every render binds to its request, which
// RequestFuncs cannot replace.
var builtinFuncs = map[string]bool{"t": true, "n": true, "can": true}

// addFunc adds fn to t as name. html/template panics on a value it cannot
// call; that is an error of the render, naming the function, instead.
func addFunc(t *template.Template, name string, fn any) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("render: RequestFuncs[%q] returned %T, which a template cannot call: %v", name, fn, p)
		}
	}()
	t.Funcs(template.FuncMap{name: fn})
	return nil
}

func (g *Render) loadTemplate(views fs.FS, name string) (*cachedTemplate, error) {
	if !g.Debug {
		g.cacheMu.RLock()
		ct := g.cache[name]
		g.cacheMu.RUnlock()
		if ct != nil {
			return ct, nil
		}
	}

	ct, err := g.parseView(views, name)
	if err != nil {
		return nil, err
	}

	if !g.Debug {
		g.cacheMu.Lock()
		if g.cache == nil {
			g.cache = make(map[string]*cachedTemplate)
		}
		g.cache[name] = ct
		g.cacheMu.Unlock()
	}

	return ct, nil
}

func (g *Render) parseView(views fs.FS, name string) (*cachedTemplate, error) {
	pagePath, err := resolveViewPath(views, name)
	if err != nil {
		return nil, err
	}

	shared := collectSharedTemplates(views, pagePath)
	files := append(shared, pagePath)

	funcs := template.FuncMap{
		"t":   func(key string, args ...any) string { return key },
		"n":   func(key string, count int, args ...any) string { return key },
		"can": func(ability string, subject ...any) bool { return false },

		// The cookie banner's functions (gdpr.CookieConsent.RequestFuncs)
		// default to no banner, so a layout that shows it renders where it
		// is not mounted, such as in a handler's test.
		"consentAsked":    func() bool { return true },
		"consentPurposes": func() []string { return nil },
		"consentReturnTo": func() string { return "/" },
	}
	for k, v := range g.Funcs {
		funcs[k] = v
	}
	// RequestFuncs are bound per render; at parse time a view only needs
	// their names.
	for name, factory := range g.RequestFuncs {
		if factory != nil && !builtinFuncs[name] {
			funcs[name] = func(...any) any { return nil }
		}
	}

	pageBase := path.Base(pagePath)
	tmpl, err := template.New(pageBase).Funcs(funcs).ParseFS(views, files...)
	if err != nil {
		return nil, err
	}

	execName := pageBase
	if tmpl.Lookup("base") != nil && !templateHasBody(tmpl.Lookup(pageBase)) {
		execName = "base"
	}

	return &cachedTemplate{
		tmpl:     tmpl,
		execName: execName,
	}, nil
}

func resolveViewPath(views fs.FS, name string) (string, error) {
	var candidates []string
	switch path.Ext(name) {
	case ".html", ".gohtml", ".tmpl":
		candidates = []string{name}
	default:
		candidates = []string{name + ".html", name + ".gohtml", name + ".page.tmpl"}
	}

	for _, candidate := range candidates {
		info, err := fs.Stat(views, candidate)
		if err == nil && !info.IsDir() {
			return candidate, nil
		}
	}

	if path.Ext(name) == "" {
		legacy := name + ".jet"
		if info, err := fs.Stat(views, legacy); err == nil && !info.IsDir() {
			return "", fmt.Errorf("render: view %q not found as %s.html, found legacy %s (Jet was removed in v0.17.0; convert it to %s.html): %w",
				name, name, legacy, name, fs.ErrNotExist)
		}
	}

	return "", fmt.Errorf("render: view %q not found: %w", name, fs.ErrNotExist)
}

func collectSharedTemplates(views fs.FS, exclude string) []string {
	patterns := []string{
		"layouts/*.html",
		"layouts/*.gohtml",
		"layouts/*.tmpl",
		"partials/*.html",
		"partials/*.gohtml",
		"partials/*.tmpl",
	}

	var files []string
	seen := map[string]bool{exclude: true}
	for _, pattern := range patterns {
		matches, err := fs.Glob(views, pattern)
		if err != nil {
			continue
		}
		for _, m := range matches {
			if !seen[m] {
				seen[m] = true
				files = append(files, m)
			}
		}
	}
	return files
}

// templateHasBody reports whether t has any non-whitespace nodes at top level.
// A view file consisting purely of {{define "..."}} blocks for a shared base
// layout has an empty root tree and renders via the "base" template instead.
func templateHasBody(t *template.Template) bool {
	if t == nil || t.Tree == nil || t.Tree.Root == nil {
		return false
	}
	for _, node := range t.Tree.Root.Nodes {
		if txt, ok := node.(*parse.TextNode); ok && len(bytes.TrimSpace(txt.Text)) == 0 {
			continue
		}
		return true
	}
	return false
}
