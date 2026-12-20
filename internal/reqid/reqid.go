// Package reqid carries a request's ID in a context without pulling in
// github.com/go-chi/chi/v5/middleware (which imports net/http/pprof and
// registers /debug/pprof/ on http.DefaultServeMux via init).
package reqid

import (
	"context"
	"net/http"
)

type key struct{}

// With returns ctx carrying id. An empty id leaves ctx unchanged.
func With(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, key{}, id)
}

// From returns the request ID stored in ctx by With, or "".
func From(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(key{}).(string)
	return id
}

// Bridge returns middleware that reads a request ID using get (such as chi's
// middleware.GetReqID) and mirrors it into this package's context key so
// packages like activity and admin can read it without importing chi middleware.
func Bridge(get func(context.Context) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if id := get(r.Context()); id != "" {
				r = r.WithContext(With(r.Context(), id))
			}
			next.ServeHTTP(w, r)
		})
	}
}
