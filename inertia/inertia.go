// Package inertia implements the Inertia.js server protocol over net/http and
// render.Render (#392). It is opt in and adds nothing to tjo's core closure.
//
// An adapter renders a root html/template view through render.Render on first
// visits (carrying the HTML-attribute-escaped page JSON in data-page so strict
// production CSP holds) and JSON page objects on X-Inertia: true visits.
// docs/inertia.md has the complete setup, including CSRF and Vite wiring.
package inertia

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/jimmitjoo/tjo/internal/httpheader"
	"github.com/jimmitjoo/tjo/render"
	"github.com/jimmitjoo/tjo/validate"
)

const (
	headerInertia          = "X-Inertia"
	headerVersion          = "X-Inertia-Version"
	headerLocation         = "X-Inertia-Location"
	headerPartialData      = "X-Inertia-Partial-Data"
	headerPartialExcept    = "X-Inertia-Partial-Except"
	headerPartialComponent = "X-Inertia-Partial-Component"
	headerErrorBag         = "X-Inertia-Error-Bag"
)

// ErrBadHeaderValue is returned when a redirect URL contains CR, LF, or NUL.
var ErrBadHeaderValue = errors.New("inertia: header value cannot contain CR, LF, or NUL")

// Props is the JSON object passed as a page's props. Nil marshals as {}.
type Props = map[string]any

// Page is the Inertia page object written to data-page on first visits and as
// JSON on Inertia XHR visits.
type Page struct {
	Component string `json:"component"`
	Props     Props  `json:"props"`
	URL       string `json:"url"`
	Version   string `json:"version"`
}

// RootData is passed as TemplateData.Data to the root HTML view on first visits.
// Place {{ .Data.PageJSON }} inside a double-quoted data-page attribute:
// html/template escapes it automatically so no inline script is needed.
type RootData struct {
	Page     Page
	PageJSON string
	Data     map[string]any
}

type propKind uint8

const (
	propLazy propKind = iota + 1
	propOptional
	propAlways
)

// Prop controls when a prop value is evaluated and included during partial reloads.
// Construct one with Lazy, Optional, Always, or AlwaysFunc.
type Prop struct {
	kind  propKind
	val   any
	fn    func(context.Context) (any, error)
	hasFn bool
}

// Lazy wraps a callback that is evaluated on full visits and when selected on
// partial reloads, and skipped without running when excluded by a partial reload.
func Lazy(fn func(context.Context) (any, error)) Prop {
	return Prop{kind: propLazy, fn: fn, hasFn: true}
}

// Optional wraps a callback that is excluded on full visits and evaluated only
// when explicitly requested in X-Inertia-Partial-Data (and not excluded by
// X-Inertia-Partial-Except).
func Optional(fn func(context.Context) (any, error)) Prop {
	return Prop{kind: propOptional, fn: fn, hasFn: true}
}

// Always wraps a value that is included on both full visits and partial reloads
// (ignoring X-Inertia-Partial-Data and X-Inertia-Partial-Except). Passing a
// callback-backed Prop (such as Always(Lazy(fn))) evaluates it on every render.
func Always(v any) Prop {
	if p, ok := v.(Prop); ok && p.hasFn {
		return Prop{kind: propAlways, fn: p.fn, hasFn: true}
	}
	return Prop{kind: propAlways, val: v}
}

// AlwaysFunc wraps a callback that is always evaluated and included on both
// full visits and partial reloads.
func AlwaysFunc(fn func(context.Context) (any, error)) Prop {
	return Prop{kind: propAlways, fn: fn, hasFn: true}
}

// Config configures an Inertia Adapter.
type Config struct {
	// Render renders the root HTML view on first visits, sharing Debug reload,
	// template caching, Vite Funcs, i18n t/n, authz can, and Render.OnError.
	Render *render.Render

	// RootView is the view name passed to Render.Page on first visits
	// (for example "app" for views/app.html).
	RootView string

	// Version is the static asset version string for 409 mismatch checks.
	// Leave empty (and VersionFunc nil) to disable version checks.
	Version string

	// VersionFunc returns the current asset version dynamically. Setting both
	// Version and VersionFunc is an error.
	VersionFunc func() string

	// OnError is notified whenever Render or RenderStatus fails before writing
	// a response (prop callback error, JSON error, or root view error).
	OnError func(component string, err error)
}

// Adapter implements the Inertia.js server protocol. Its methods are safe for
// concurrent use.
type Adapter struct {
	renderer    *render.Render
	rootView    string
	versionStr  string
	versionFunc func() string
	onError     func(component string, err error)
}

// New validates cfg and returns an Adapter.
func New(cfg Config) (*Adapter, error) {
	if cfg.Render == nil {
		return nil, errors.New("inertia: Render is required")
	}
	rootView := strings.TrimSpace(cfg.RootView)
	if rootView == "" {
		return nil, errors.New("inertia: RootView is required")
	}
	if cfg.Version != "" && cfg.VersionFunc != nil {
		return nil, errors.New("inertia: set either Version or VersionFunc, not both")
	}
	return &Adapter{
		renderer:    cfg.Render,
		rootView:    rootView,
		versionStr:  cfg.Version,
		versionFunc: cfg.VersionFunc,
		onError:     cfg.OnError,
	}, nil
}

func (a *Adapter) version() string {
	if a.versionFunc != nil {
		return a.versionFunc()
	}
	return a.versionStr
}

func (a *Adapter) failed(component string, err error) error {
	if err != nil && a.onError != nil {
		a.onError(component, err)
	}
	return err
}

// IsRequest reports whether r is an Inertia XHR visit (X-Inertia: true).
func IsRequest(r *http.Request) bool {
	return r != nil && r.Header.Get(headerInertia) == "true"
}

// ErrorBag returns the trimmed X-Inertia-Error-Bag header from r, if any.
func ErrorBag(r *http.Request) string {
	if r == nil {
		return ""
	}
	return strings.TrimSpace(r.Header.Get(headerErrorBag))
}

// Middleware handles the request/response parts of the Inertia protocol:
//   - appends X-Inertia to Vary so caches keep HTML and JSON visits apart;
//   - answers 409 Conflict with X-Inertia-Location on GET visits carrying a
//     stale X-Inertia-Version without running downstream handlers;
//   - rewrites 302 Found to 303 See Other for Inertia PUT, PATCH, and DELETE
//     requests so the browser follows redirects with GET.
//
// Mount Middleware outside any Share middleware that pops session flashes, so
// a 409 version reload does not consume a flash before the full reload.
func (a *Adapter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ver := a.version(); ver != "" && r.Method == http.MethodGet && IsRequest(r) && r.Header.Get(headerVersion) != ver {
			httpheader.AddVary(w.Header(), headerInertia)
			w.Header().Set(headerLocation, safeRequestURI(r))
			w.WriteHeader(http.StatusConflict)
			return
		}

		rewrite302 := IsRequest(r) && (r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodDelete)
		mw := &middlewareWriter{
			ResponseWriter: w,
			rewrite302:     rewrite302,
		}
		next.ServeHTTP(mw, r)
	})
}

type middlewareWriter struct {
	http.ResponseWriter
	rewrite302  bool
	wroteHeader bool
}

func (w *middlewareWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	httpheader.AddVary(w.Header(), headerInertia)
	if w.rewrite302 && code == http.StatusFound {
		code = http.StatusSeeOther
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *middlewareWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *middlewareWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *middlewareWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// Render renders component with props and status 200 OK.
func (a *Adapter) Render(w http.ResponseWriter, r *http.Request, component string, props Props) error {
	return a.RenderStatus(w, r, http.StatusOK, component, props)
}

// RenderStatus renders component with props and the given HTTP status code.
// Prop callbacks, JSON marshaling, and root HTML template execution all
// complete before any header or body byte is written to w.
func (a *Adapter) RenderStatus(w http.ResponseWriter, r *http.Request, status int, component string, props Props) error {
	if status <= 0 {
		status = http.StatusOK
	}

	merged := mergeProps(propsFromContext(r.Context()), props)
	resolved, err := resolveProps(r.Context(), r, component, merged)
	if err != nil {
		return a.failed(component, err)
	}

	if bag := ErrorBag(r); bag != "" {
		if errs, ok := resolved["errors"]; ok && !isEmptyErrors(errs) {
			resolved["errors"] = map[string]any{bag: errs}
		}
	}

	page := Page{
		Component: component,
		Props:     resolved,
		URL:       safeRequestURI(r),
		Version:   a.version(),
	}
	pageBytes, err := marshalPage(page)
	if err != nil {
		return a.failed(component, err)
	}

	if IsRequest(r) {
		httpheader.AddVary(w.Header(), headerInertia)
		w.Header().Set(headerInertia, "true")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_, err = w.Write(pageBytes)
		return a.failed(component, err)
	}

	sw := &statusWriter{
		ResponseWriter: w,
		status:         status,
	}
	rootData := RootData{
		Page:     page,
		PageJSON: string(pageBytes),
		Data:     viewDataFromContext(r.Context()),
	}
	if err := a.renderer.Page(sw, r, a.rootView, rootData); err != nil {
		if a.renderer.OnError == nil {
			return a.failed(component, err)
		}
		return err
	}
	return nil
}

func isEmptyErrors(v any) bool {
	if v == nil {
		return true
	}
	switch m := v.(type) {
	case validate.Errors:
		return len(m) == 0
	case map[string]string:
		return len(m) == 0
	case map[string]any:
		return len(m) == 0
	default:
		return false
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (s *statusWriter) WriteHeader(code int) {
	if s.wrote {
		return
	}
	s.wrote = true
	httpheader.AddVary(s.Header(), headerInertia)
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if !s.wrote {
		s.WriteHeader(s.status)
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusWriter) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

// Location redirects the browser to target, using 409 Conflict with
// X-Inertia-Location on Inertia visits so the client performs a full external
// or hard redirect, and 302 Found on ordinary visits.
func Location(w http.ResponseWriter, r *http.Request, target string) error {
	if strings.ContainsAny(target, "\r\n\x00") {
		return ErrBadHeaderValue
	}
	if IsRequest(r) {
		httpheader.AddVary(w.Header(), headerInertia)
		w.Header().Set(headerLocation, target)
		w.WriteHeader(http.StatusConflict)
		return nil
	}
	http.Redirect(w, r, target, http.StatusFound)
	return nil
}

type propsContextKey struct{}
type viewDataContextKey struct{}

// Share returns middleware that attaches the props returned by fn to r.Context().
// Multiple Share middlewares compose in mount order (later keys override earlier
// ones), and per-handler props override shared props. The returned map is copied
// and never mutated.
func Share(fn func(*http.Request) Props) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if fn != nil {
				if shared := fn(r); len(shared) > 0 {
					r = r.WithContext(WithProps(r.Context(), shared))
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// WithProps returns a derived context carrying props merged over any props
// already in ctx. Neither ctx's map nor props is mutated.
func WithProps(ctx context.Context, props Props) context.Context {
	if len(props) == 0 {
		return ctx
	}
	return context.WithValue(ctx, propsContextKey{}, mergeProps(propsFromContext(ctx), props))
}

// WithViewData returns a derived context carrying root-view data (exposed as
// .Data.Data in the root HTML template) merged over any existing view data.
func WithViewData(ctx context.Context, data map[string]any) context.Context {
	if len(data) == 0 {
		return ctx
	}
	return context.WithValue(ctx, viewDataContextKey{}, mergeProps(viewDataFromContext(ctx), data))
}

func propsFromContext(ctx context.Context) Props {
	if ctx == nil {
		return nil
	}
	p, _ := ctx.Value(propsContextKey{}).(Props)
	return p
}

func viewDataFromContext(ctx context.Context) map[string]any {
	if ctx == nil {
		return nil
	}
	d, _ := ctx.Value(viewDataContextKey{}).(map[string]any)
	return d
}

func mergeProps(base, overlay Props) Props {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	out := make(Props, len(base)+len(overlay))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		out[k] = v
	}
	return out
}

func resolveProps(ctx context.Context, r *http.Request, component string, merged Props) (Props, error) {
	resolved := make(Props, len(merged))
	if len(merged) == 0 {
		return resolved, nil
	}

	only := parseHeaderList(r.Header.Get(headerPartialData))
	except := parseHeaderList(r.Header.Get(headerPartialExcept))
	isPartial := IsRequest(r) &&
		r.Header.Get(headerPartialComponent) == component &&
		(len(only) > 0 || len(except) > 0)

	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	for _, k := range keys {
		raw := merged[k]
		switch v := raw.(type) {
		case func() any, func() (any, error), func(context.Context) (any, error):
			return nil, fmt.Errorf("inertia: prop %q is a bare function; wrap it in inertia.Lazy, inertia.Optional, or inertia.AlwaysFunc", k)

		case Prop:
			switch v.kind {
			case propAlways:
				val, err := evalProp(ctx, k, v)
				if err != nil {
					return nil, err
				}
				resolved[k] = val

			case propOptional:
				if !isPartial || len(only) == 0 || !only[k] || except[k] {
					continue
				}
				val, err := evalProp(ctx, k, v)
				if err != nil {
					return nil, err
				}
				resolved[k] = val

			case propLazy:
				if isPartial && ((len(only) > 0 && !only[k]) || except[k]) {
					continue
				}
				val, err := evalProp(ctx, k, v)
				if err != nil {
					return nil, err
				}
				resolved[k] = val

			default:
				return nil, fmt.Errorf("inertia: prop %q has invalid Prop wrapper", k)
			}

		default:
			if isPartial && ((len(only) > 0 && !only[k]) || except[k]) {
				continue
			}
			resolved[k] = raw
		}
	}
	return resolved, nil
}

func evalProp(ctx context.Context, key string, p Prop) (any, error) {
	if !p.hasFn {
		return p.val, nil
	}
	if p.fn == nil {
		return nil, fmt.Errorf("inertia: prop %q has nil callback", key)
	}
	val, err := p.fn(ctx)
	if err != nil {
		return nil, fmt.Errorf("inertia: resolve prop %q: %w", key, err)
	}
	return val, nil
}

func marshalPage(page Page) ([]byte, error) {
	b, err := json.Marshal(page)
	if err == nil {
		return b, nil
	}
	// On error, locate the offending prop key deterministically so callers see
	// which prop failed (for example a bare typed function like func() []User).
	keys := make([]string, 0, len(page.Props))
	for k := range page.Props {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if _, keyErr := json.Marshal(page.Props[k]); keyErr != nil {
			return nil, fmt.Errorf("inertia: marshal prop %q: %w", k, keyErr)
		}
	}
	return nil, fmt.Errorf("inertia: marshal page: %w", err)
}

func parseHeaderList(raw string) map[string]bool {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out map[string]bool
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if out == nil {
			out = make(map[string]bool)
		}
		out[part] = true
	}
	return out
}

// safeRequestURI returns r's request URI normalized as a same-origin path
// starting with a single "/", stripping any leading slashes, backslashes, or
// percent-encoded slashes/backslashes so browsers cannot read it as a
// protocol-relative external URL in X-Inertia-Location or history.pushState.
func safeRequestURI(r *http.Request) string {
	if r == nil || r.URL == nil {
		return "/"
	}
	raw := r.URL.RequestURI()
	if strings.ContainsAny(raw, "\r\n\x00") {
		raw = strings.NewReplacer("\r", "", "\n", "", "\x00", "").Replace(raw)
	}
	pathPart, query, hasQuery := strings.Cut(raw, "?")
	for {
		switch {
		case strings.HasPrefix(pathPart, "/"), strings.HasPrefix(pathPart, "\\"):
			pathPart = pathPart[1:]
		case len(pathPart) >= 3 && (strings.EqualFold(pathPart[:3], "%2f") || strings.EqualFold(pathPart[:3], "%5c")):
			pathPart = pathPart[3:]
		default:
			out := "/" + pathPart
			if hasQuery {
				out += "?" + query
			}
			return out
		}
	}
}
