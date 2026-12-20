package tjo

import (
	"context"

	"github.com/jimmitjoo/tjo/internal/reqid"
)

// RequestID is the ID of the request ctx belongs to, or "" outside one.
//
// tjo's router and api.New give every request an ID: the incoming
// X-Request-Id header when it is 1 to 128 printable ASCII characters
// without spaces, and a new one otherwise. Log lines and activity rows carry the same ID. It
// replaces chi's middleware.GetReqID, which tjo's routers no longer feed
// (since v0.24.0, so that net/http/pprof is not linked into every
// application). On a router of its own, an application sets the ID with
// activity.WithRequestID.
func RequestID(ctx context.Context) string {
	return reqid.From(ctx)
}
