// Package reqid gives a request its ID and carries it in a context, without
// github.com/go-chi/chi/v5/middleware, which imports net/http/pprof and
// registers /debug/pprof/ on http.DefaultServeMux in its init (#596).
package reqid

import "context"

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
