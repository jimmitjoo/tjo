// Package admin is a model-driven CRUD panel: register a struct, get a working
// list and edit screen.
//
// Django's admin is still the canonical reason people pick Django, and Go has
// had nothing maintained -- the largest project in the space had not been
// pushed to in fourteen months when this was written. This is the useful 90%
// of it: reflection over the structs an application already has, rendered
// server-side with the query builder and the standard library.
//
// # Three lines
//
//	panel := admin.New(admin.Config{DB: db, Driver: "sqlite", Authorizer: myRules})
//	panel.Register(admin.Resource{Model: User{}, Table: "users"})
//	mux.Mount("/admin", panel.Handler("/admin"))
//
// That is a list with search, filters, sorting and pagination, and a form with
// an input per column chosen from the field's type.
//
// # It refuses to work until you say who may use it
//
// The zero value of Config has no authorizer, and a panel without one answers
// every request with 404. There is no permissive default, because the failure
// mode of one is a CRUD interface to the entire database published to the
// internet by someone who was going to configure it later.
//
// 404 rather than 403, and for an unauthenticated visitor rather than 403 with
// a login prompt: an admin panel that confirms its own existence has told a
// scanner exactly where to point the credential stuffing.
//
// # What it deliberately is not
//
// Filament is a framework inside a framework -- form builders, widgets, charts,
// a plugin ecosystem -- and that is both why it has three million installs and
// why it is somebody's full-time job. This is model-driven CRUD plus a slot for
// custom pages, and it stops there. The custom-page slot is half the value: the
// admin is where internal tooling ends up living.
//
// # No build step
//
// Server-rendered HTML, one stylesheet and one small script, both embedded and
// served by the panel itself under {mount}/_static/. The script does three
// things: select-all, opening the column filters, and asking before a form
// with data-confirm is sent. No npm, no bundler, no CDN, and no inline style,
// script or handler, so the panel works under the framework's production CSP
// (script-src 'self'; style-src 'self') without an exception. A custom page
// is held to the same rule: style it with the panel's classes, and confirm
// with data-confirm, which the panel's script handles on every screen.
//
// Rendering is html/template rather than the framework's Jet. Jet escapes, but
// html/template escapes *contextually* -- differently inside an attribute, a
// URL and a script -- and this package renders arbitrary database content into
// all three. That is the whole argument; it is also one fewer dependency.
package admin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jimmitjoo/tjo/database"
)

// Config configures a panel.
type Config struct {
	// DB is the database the resources live in.
	DB *sql.DB

	// Driver is the application's DATABASE_TYPE: "sqlite", "mysql",
	// "mariadb", "postgres". It selects both the placeholder syntax and the
	// audit table's schema.
	Driver string

	// Authorizer decides who may do what. Without one nothing is permitted.
	Authorizer Authorizer

	// Title is shown in the header. Defaults to "Admin".
	Title string

	// Actor names the person behind a request, for the audit trail. Optional;
	// without it the trail records the action and not who took it, which is
	// half a trail.
	Actor func(ctx Context) string

	// Audit records who changed what. Nil disables it.
	//
	// Enabled by default when a DB is present: an admin panel is where someone
	// eventually asks "who deleted that", and the answer has to have been
	// recorded before the question.
	Audit *Audit

	// Uploads receives files from file fields. Without it, a file field falls
	// back to a plain text input for a path.
	Uploads Uploader

	// CSRFToken returns the application's CSRF token for a request. When set,
	// every POST form the panel renders carries it as a hidden csrf_token
	// field, and custom pages can render it with CSRFField. A panel mounted
	// behind tjo's CSRF middleware needs it, or every write is refused:
	//
	//	CSRFToken: func(r *http.Request) string {
	//	    return tjo.CSRFToken(app.HTTP.Session, r)
	//	},
	//
	// Without it the panel relies on its cross-origin protection alone.
	CSRFToken func(*http.Request) string

	// Tenancy says which of the panel's tables are tenant-owned (#171), as
	// database.QueryBuilder.WithTenancy takes it. Every query the panel makes
	// is then scoped. With it, TenantMode is required. Without it, the panel
	// is not scoped at all.
	Tenancy *database.TenantScope

	// TenantMode is admin.CrossTenant(reason), the operator's panel, or
	// admin.RequestTenant, a customer's back office. It is required with
	// Tenancy, and refused without it.
	TenantMode *TenantMode

	// Location is the time zone a person filters dates in: a date filter
	// ?f_created_at.to=2026-12-19 is up to the end of that day here, and an
	// export is named after the day it is here. Nil is UTC. The list's
	// cells and an export's times are not converted: they are shown as the
	// database returns them, and exported in UTC.
	Location *time.Location
}

// Panel is a mounted admin.
type Panel struct {
	db         *sql.DB
	dialect    database.Dialect
	sqlite     bool
	authorizer Authorizer
	title      string
	actor      func(ctx Context) string
	audit      *Audit
	uploads    Uploader
	csrfToken  func(*http.Request) string

	mu        sync.RWMutex
	resources []*Resource
	byName    map[string]*Resource
	pages     []*Page
	byPath    map[string]*Page

	// metrics are the dashboard's cards, in order, each with its cache.
	metrics      []*metricState
	metricByName map[string]*metricState

	// mount is the path the panel is served under, so links are absolute.
	mount string

	// registerErr is the first registration failure, reported by Handler
	// rather than panicking at init.
	registerErr error

	// untypedWarned holds the resources whose rows were found unreadable as
	// their model, so that is logged once rather than once per row.
	untypedWarned sync.Map

	// tenancy is Config.Tenancy, and tenantMode Config.TenantMode, once
	// both are checked.
	tenancy    *database.TenantScope
	tenantMode *TenantMode

	// location is Config.Location, never nil.
	location *time.Location

	// exports holds a token per export running: at most
	// MaxConcurrentExports at once.
	exports chan struct{}

	// now is the clock an export's file name is dated by, and a metric's
	// CacheFor is measured on.
	now func() time.Time

	// exportWriteTimeout is how long an export waits for the browser to
	// take a page: ExportWriteTimeout.
	exportWriteTimeout time.Duration
}

// Page is a custom screen: the half of an admin panel that is not CRUD.
type Page struct {
	// Path is the URL segment, e.g. "reports".
	Path string

	// Title is the nav entry and heading.
	Title string

	// Body renders the page's content, which the panel wraps in its chrome.
	//
	// Returning HTML rather than writing to the ResponseWriter is what makes
	// the page look like the rest of the panel without every page having to
	// reproduce the layout.
	Body func(ctx Context) (Content, error)

	// Handler takes the whole request instead, for a page that streams, or
	// redirects, or is not HTML. Set one or the other; Handler wins.
	Handler http.Handler

	// Post handles a form submitted from this page and returns where to send
	// the browser next. An empty redirect returns to the page itself.
	//
	// A page without one accepts no writes at all: an internal tool that only
	// reads should not have a POST endpoint just because pages can have them.
	Post func(ctx Context) (redirect string, err error)

	// Action is the permission checked before the page is shown. Defaults to
	// ActionList.
	Action Action

	// PostAction is the permission checked before Post runs. Defaults to
	// ActionUpdate, so a page that reads with one role and writes with another
	// gets that without configuration.
	PostAction Action
}

// New returns a panel.
func New(cfg Config) *Panel {
	title := cfg.Title
	if title == "" {
		title = "Admin"
	}

	authorizer := cfg.Authorizer
	if authorizer == nil {
		authorizer = DenyAll
	}

	audit := cfg.Audit
	if audit == nil && cfg.DB != nil {
		audit = NewAudit(cfg.DB, cfg.Driver)
	}

	location := cfg.Location
	if location == nil {
		location = time.UTC
	}

	p := &Panel{
		location: location,
		exports:  make(chan struct{}, MaxConcurrentExports),
		now:      time.Now,

		exportWriteTimeout: ExportWriteTimeout,
		db:                 cfg.DB,
		dialect:            database.DialectFor(cfg.Driver),
		sqlite:             strings.HasPrefix(strings.ToLower(cfg.Driver), "sqlite"),
		authorizer:         authorizer,
		title:              title,
		actor:              cfg.Actor,
		audit:              audit,
		uploads:            cfg.Uploads,
		csrfToken:          cfg.CSRFToken,
		byName:             map[string]*Resource{},
		byPath:             map[string]*Page{},
		metricByName:       map[string]*metricState{},
	}
	p.configureTenancy(cfg)
	if p.tenancy != nil && cfg.Audit == nil && p.audit != nil {
		p.audit.TenantOwned()
	}
	return p
}

// Register adds a resource. The first invalid one is reported by Handler.
func (p *Panel) Register(resources ...Resource) *Panel {
	p.mu.Lock()
	defer p.mu.Unlock()

	for i := range resources {
		r := resources[i]

		p.hideTenantColumn(&r)
		if err := r.validate(); err != nil {
			if p.registerErr == nil {
				p.registerErr = err
			}
			continue
		}
		if _, taken := p.byName[r.slug()]; taken {
			if p.registerErr == nil {
				p.registerErr = fmt.Errorf("admin: two resources are both called %q", r.slug())
			}
			continue
		}

		p.resources = append(p.resources, &r)
		p.byName[r.slug()] = &r
	}

	return p
}

// AddPage registers a custom screen.
func (p *Panel) AddPage(pages ...Page) *Panel {
	p.mu.Lock()
	defer p.mu.Unlock()

	for i := range pages {
		page := pages[i]

		if page.Path == "" || strings.ContainsAny(page.Path, "/?#") {
			if p.registerErr == nil {
				p.registerErr = fmt.Errorf("admin: page path %q must be a single URL segment", page.Path)
			}
			continue
		}
		if page.Action == "" {
			page.Action = ActionList
		}
		if page.PostAction == "" {
			page.PostAction = ActionUpdate
		}

		p.pages = append(p.pages, &page)
		p.byPath[page.Path] = &page
	}

	return p
}

// Err reports a registration problem, if there was one: a resource that
// cannot work, a relation naming a resource the panel does not have, or a
// metric naming a resource, a column, a page or a filter it does not have.
func (p *Panel) Err() error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.registerErr != nil {
		return p.registerErr
	}
	if err := p.checkLinksLocked(); err != nil {
		return err
	}
	return p.checkMetricsLocked()
}

// Audit returns the trail, so an application can migrate it, prune it, or read
// it from a page of its own.
func (p *Panel) Audit() *Audit { return p.audit }

// Handler returns the panel's routes, to be mounted at mount.
//
// mount is needed because every link the panel writes is absolute: a panel that
// guessed its own prefix from the request would break the moment it was mounted
// behind a path-rewriting proxy, and guessing wrong means every link is broken
// rather than one.
func (p *Panel) Handler(mount string) http.Handler {
	p.mu.Lock()
	p.mount = strings.TrimSuffix(mount, "/")
	p.mu.Unlock()
	err := p.Err()

	if err != nil {
		// Refusing to serve is the right outcome: a panel that dropped the
		// resource it could not validate would be a panel quietly missing a
		// screen someone is relying on.
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "admin: "+err.Error(), http.StatusInternalServerError)
		})
	}

	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", p.handleDashboard)
	mux.HandleFunc("GET /_static/{file}", p.handleStatic)
	mux.HandleFunc("GET /r/{resource}", p.handleList)
	// The create form is outside /r/{resource}/ too, so a record keyed
	// "new" can be shown. /r/{resource}/new, where it used to be, is a 303
	// to it unless such a record exists (#305).
	mux.HandleFunc("GET /new/{resource}", p.handleForm)
	mux.HandleFunc("POST /r/{resource}", p.handleCreate)
	mux.HandleFunc("GET /r/{resource}/{id}", p.handleForm)
	mux.HandleFunc("POST /r/{resource}/{id}", p.handleUpdate)
	mux.HandleFunc("POST /r/{resource}/{id}/delete", p.handleDelete)
	mux.HandleFunc("POST /r/{resource}/{id}/run/{action}", p.handleRun)
	// What acts on a list rather than a record is outside /r/{resource}/,
	// where its name would be a record's key: a record keyed "bulk" or
	// "export" is saved by POST /r/{resource}/{id} like any other.
	mux.HandleFunc("POST /bulk/{resource}", p.handleBulk)
	mux.HandleFunc("POST /export/{resource}", p.handleExport)
	mux.HandleFunc("GET /p/{page}", p.handlePage)
	mux.HandleFunc("POST /p/{page}", p.handlePagePost)

	// A page with a Handler may serve a subtree, which is what lets one page
	// expose something with paths of its own -- the profiler, whose endpoints
	// are /heap, /profile, /trace and the rest. Authorized identically: the
	// suffix is part of the page, not a way around it.
	mux.HandleFunc("GET /p/{page}/{rest...}", p.handlePageSubtree)

	// POST too, and to the same handler rather than to handlePagePost: a page
	// that owns a subtree owns its methods. go tool pprof posts a list of
	// addresses to the profiler's symbol endpoint, which is a read.
	//
	// Not a hole in the form protection: the whole mux is wrapped in
	// http.CrossOriginProtection below, so a POST from another origin is
	// refused whether or not the application mounted CSRF middleware -- and a
	// command-line tool, which sends neither Sec-Fetch-Site nor Origin, is
	// allowed through.
	mux.HandleFunc("POST /p/{page}/{rest...}", p.handlePageSubtree)

	// Cross-origin protection covers every mutating request whether or not the
	// application mounted its own CSRF middleware. It is not a replacement for
	// token CSRF -- it deliberately allows requests carrying neither
	// Sec-Fetch-Site nor Origin -- but a panel that is safe standalone is worth
	// more than a panel with a deployment note.
	protection := http.NewCrossOriginProtection()
	protection.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
	}))

	return protection.Handler(p.withCSRFToken(p.withTenantMode(mux)))
}

// csrfTokenKey carries the request's CSRF token in its context.
type csrfTokenKey struct{}

// withCSRFToken looks the token up once per request, for the panel's own
// forms and for custom pages through CSRFField.
func (p *Panel) withCSRFToken(next http.Handler) http.Handler {
	if p.csrfToken == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := p.csrfToken(r)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), csrfTokenKey{}, token)))
	})
}

// CSRFToken returns the CSRF token of the panel request behind ctx, or "" when
// the panel has no Config.CSRFToken or ctx is not from a panel request.
func CSRFToken(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	token, _ := ctx.Value(csrfTokenKey{}).(string)
	return token
}

// CSRFField renders the hidden csrf_token input for a custom page's own POST
// form. It renders nothing when there is no token, so a page can include it
// unconditionally.
func CSRFField(ctx context.Context) Content {
	token := CSRFToken(ctx)
	if token == "" {
		return ""
	}
	return Content(`<input type="hidden" name="csrf_token" value="` + template.HTMLEscapeString(token) + `">`)
}

// Resources returns the registered resources, for a nav or a test.
func (p *Panel) Resources() []*Resource {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]*Resource(nil), p.resources...)
}

func (p *Panel) resource(name string) *Resource {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.byName[name]
}

func (p *Panel) page(path string) *Page {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.byPath[path]
}

// context wraps a request.
func (p *Panel) context(r *http.Request) Context {
	return Context{Context: r.Context(), Request: r}
}

// deny answers a refused request.
//
// 403 when the authorizer refused a known account, 404 for everything else --
// an anonymous visitor, a resource that does not exist, a record that does not.
// Those three are indistinguishable on purpose: each of them would otherwise
// confirm something to somebody who has not identified themselves.
func (p *Panel) deny(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrForbidden) {
		http.Error(w, "403 forbidden", http.StatusForbidden)
		return
	}
	http.Error(w, "404 page not found", http.StatusNotFound)
}

// formError is a request body Go could not read as a form: more fields
// than it parses, a body over the server's limit, a broken multipart.
type formError struct{ err error }

func (e *formError) Error() string { return "admin: the form could not be read: " + e.err.Error() }
func (e *formError) Unwrap() error { return e.err }

// badForm answers a form that could not be read with 400, or 413 for a
// body over the server's limit (http.MaxBytesReader), and logs why: Go's
// words are for the log, not the page.
func (p *Panel) badForm(w http.ResponseWriter, ctx context.Context, err error) {
	slog.WarnContext(ctx, "admin: a form that could not be read", "error", err)
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		http.Error(w, "413 request entity too large", http.StatusRequestEntityTooLarge)
		return
	}
	http.Error(w, "400 bad request", http.StatusBadRequest)
}

// fail reports a server-side problem without leaking the query that caused it.
// fail answers a request that could not be served with a plain 500, and
// logs the error. Its text can carry a query, a table's name or a row's data,
// so it never goes on the page (#300).
func (p *Panel) fail(w http.ResponseWriter, err error) {
	slog.Error("admin: a request failed", "error", err)
	http.Error(w, "500 internal server error", http.StatusInternalServerError)
}

func (p *Panel) url(parts ...string) string {
	return p.mount + "/" + strings.Join(parts, "/")
}
