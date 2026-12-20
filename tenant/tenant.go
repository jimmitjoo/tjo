// Package tenant carries the tenant a request is for, so data access can be
// scoped to it without every query remembering to (#171).
//
// A middleware resolves the tenant, from a subdomain, a route parameter or a
// header, and asks the application whether the caller may act for it. Then
// tenant.With puts it in the request's context, where database.QueryBuilder
// with WithTenancy reads it:
//
//	r.Use(tenant.Middleware(tenant.Config{
//		Resolve:   tenant.Subdomain("example.com"),
//		Authorize: auth.TenantMembers(orgs, accountID), // or the application's own
//	}))
//
// A context holds one scope: a tenant, every tenant (All, with a reason), or
// none. Data access fails closed on none.
package tenant

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"unicode"

	"github.com/go-chi/chi/v5"
)

// ErrUnauthenticated is what an Authorize function returns when there is no
// signed-in caller: the middleware answers 401 rather than 403.
var ErrUnauthenticated = errors.New("tenant: not signed in")

// MaxIDLength bounds a tenant ID, which ends up in keys, paths and indexed
// columns.
const MaxIDLength = 191

type scopeKey struct{}

// scope is the one value under scopeKey, so a context cannot hold a tenant
// and every tenant at once.
type scope struct {
	id     string
	all    bool
	reason string
}

// With returns ctx scoped to the tenant id. It replaces any earlier scope,
// All included. An invalid id gives a context with no tenant.
func With(ctx context.Context, id string) context.Context {
	if !Valid(id) {
		return context.WithValue(ctx, scopeKey{}, scope{})
	}
	return context.WithValue(ctx, scopeKey{}, scope{id: id})
}

// All returns ctx scoped to every tenant, for cross-tenant work such as a
// platform report. reason says why, and is logged where it is used; without
// one the context has no tenant at all.
func All(ctx context.Context, reason string) context.Context {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return context.WithValue(ctx, scopeKey{}, scope{})
	}
	return context.WithValue(ctx, scopeKey{}, scope{all: true, reason: reason})
}

// From is the tenant ctx is scoped to. It is false for no tenant and for All.
func From(ctx context.Context) (string, bool) {
	s, _ := ctx.Value(scopeKey{}).(scope)
	return s.id, s.id != ""
}

// Scope is ctx's whole scope: a tenant, or all with its reason, or neither.
func Scope(ctx context.Context) (id string, all bool, reason string) {
	s, _ := ctx.Value(scopeKey{}).(scope)
	return s.id, s.all, s.reason
}

// Valid reports whether id can be a tenant ID: not empty, at most
// MaxIDLength bytes, no control characters, and nothing that could leave a
// path it is put in (/, \ or ..).
func Valid(id string) bool {
	if id == "" || len(id) > MaxIDLength || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return false
	}
	for _, r := range id {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return false
		}
	}
	return true
}

// Resolver finds the tenant a request names, if it names one.
type Resolver func(r *http.Request) (string, bool)

// Subdomain resolves the label in front of base: acme.example.com is acme.
// The port, letter case and a trailing dot do not matter; the host itself,
// a deeper name (a.b.example.com) and any other domain resolve to none.
func Subdomain(base string) Resolver {
	suffix := "." + strings.TrimSuffix(strings.ToLower(strings.TrimSpace(base)), ".")
	return func(r *http.Request) (string, bool) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.TrimSuffix(strings.ToLower(host), ".")
		label, ok := strings.CutSuffix(host, suffix)
		if !ok || label == "" || strings.Contains(label, ".") {
			return "", false
		}
		return label, true
	}
}

// PathParam resolves chi's route parameter name. Mount the middleware inside
// the route that declares it (r.Route("/orgs/{org}", ...)), where chi has
// matched it.
func PathParam(name string) Resolver {
	return func(r *http.Request) (string, bool) {
		v := chi.URLParam(r, name)
		return v, v != ""
	}
}

// Header resolves a request header. A header is the caller's to set, so it
// is only as good as Authorize.
func Header(name string) Resolver {
	return func(r *http.Request) (string, bool) {
		v := strings.TrimSpace(r.Header.Get(name))
		return v, v != ""
	}
}

// Config is the middleware's.
type Config struct {
	// Resolve finds the tenant a request names. Required.
	Resolve Resolver
	// Authorize says whether the caller may act for the tenant: nil to go
	// on, ErrUnauthenticated (401) without a signed-in caller, any other
	// error (403) otherwise. Required: naming a tenant proves nothing.
	Authorize func(r *http.Request, id string) error
}

// Middleware puts the tenant a request names, once Authorize allows it, in
// the request's context. A request that names none goes on with no tenant,
// and tenant-owned data access then fails closed; Require refuses it
// outright. A name that is not a valid ID is 404. It panics without Resolve
// or Authorize.
func Middleware(cfg Config) func(http.Handler) http.Handler {
	if cfg.Resolve == nil || cfg.Authorize == nil {
		panic("tenant: Middleware needs Resolve and Authorize")
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, ok := cfg.Resolve(r)
			if !ok {
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), scopeKey{}, scope{})))
				return
			}
			if !Valid(id) {
				http.NotFound(w, r)
				return
			}
			if err := cfg.Authorize(r, id); err != nil {
				if errors.Is(err, ErrUnauthenticated) {
					http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
					return
				}
				http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r.WithContext(With(r.Context(), id)))
		})
	}
}

// Require answers 404 to a request without a tenant (All is not one), so the
// routes under it never run unscoped and a probe learns nothing.
func Require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := From(r.Context()); !ok {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
