package reqid

import (
	"crypto/rand"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
)

// Header is the request header an incoming request ID is read from, as
// chi's middleware.RequestIDHeader is by default.
const Header = "X-Request-Id"

// maxIncoming is the longest incoming request ID kept. A longer one, or one
// with anything but printable ASCII without spaces, is replaced: the ID goes into logs and
// activity rows as it is (#596).
const maxIncoming = 128

var (
	prefix  = newPrefix()
	counter atomic.Uint64
)

// newPrefix is host/<10 base62 characters>, unique to this process, as
// chi's request IDs start.
func newPrefix() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "localhost"
	}
	const base62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	var b [10]byte
	_, _ = rand.Read(b[:])
	for i := range b {
		b[i] = base62[int(b[i])%len(base62)]
	}
	return host + "/" + string(b[:])
}

// Middleware gives each request an ID, readable with From: the incoming
// X-Request-Id when it is one that can be logged as it is, otherwise
// host/random-000001 with a counter for this process. A request that has
// one already, from an outer router that runs Middleware too, keeps it. It
// replaces chi's middleware.RequestID, whose package links net/http/pprof.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if From(r.Context()) != "" {
			next.ServeHTTP(w, r)
			return
		}
		id := r.Header.Get(Header)
		if !loggable(id) {
			id = fmt.Sprintf("%s-%06d", prefix, counter.Add(1))
		}
		next.ServeHTTP(w, r.WithContext(With(r.Context(), id)))
	})
}

// loggable reports an incoming ID of 1 to maxIncoming printable ASCII
// characters without spaces.
func loggable(id string) bool {
	if id == "" || len(id) > maxIncoming {
		return false
	}
	return !strings.ContainsFunc(id, func(c rune) bool { return c <= ' ' || c > '~' })
}
