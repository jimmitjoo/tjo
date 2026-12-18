// Package clock carries the application's time source on a context, so code
// that decides whether something has expired asks the request what time it is
// rather than the machine, and a test can move that time (tjotest's Travel).
package clock

import (
	"context"
	"time"
)

type key struct{}

// With returns ctx carrying now as its time source.
func With(ctx context.Context, now func() time.Time) context.Context {
	return context.WithValue(ctx, key{}, now)
}

// Now is the time according to ctx's time source, or time.Now without one.
func Now(ctx context.Context) time.Time {
	if ctx != nil {
		if now, ok := ctx.Value(key{}).(func() time.Time); ok && now != nil {
			return now()
		}
	}
	return time.Now()
}
