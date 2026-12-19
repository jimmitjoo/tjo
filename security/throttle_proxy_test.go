package security

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

// A reverse proxy (nginx with $proxy_add_x_forwarded_for, Caddy, most load
// balancers) appends the peer it saw to the right of whatever the client
// sent, so only the entries from the right, up to the first one that is not
// a trusted proxy, were written by someone the application trusts. The
// throttle read from the left and took the client's own claim (#345).

func throttledRouter(cfg ThrottleConfig) http.Handler {
	r := chi.NewRouter()
	r.Use(IPThrottleMiddleware(cfg))
	r.Get("/", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	r.Get("/missing", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	return r
}

func TestTheThrottleCannotBeBypassedBehindAnAppendingProxy(t *testing.T) {
	cfg := DefaultThrottleConfig()
	cfg.RequestsPerMinute = 2
	cfg.BurstSize = 2
	cfg.EnableSubnetLimiting = false
	cfg.EnableProgressive = false
	cfg.EnableSuspiciousDetection = false
	h := throttledRouter(cfg) // trusts 127.0.0.1: nginx on the same host

	allowed := 0
	for i := 0; i < 10; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:40000"
		// The client sent "X-Forwarded-For: 203.0.113.<i>"; nginx appended its peer.
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d, 198.51.100.7", i+1))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			allowed++
		}
	}
	if allowed > 2 {
		t.Fatalf("one client (198.51.100.7) got %d of 10 requests through a limit of 2 by varying the leftmost X-Forwarded-For entry", allowed)
	}
}

func TestTheThrottleCannotBeAimedAtSomeoneElse(t *testing.T) {
	cfg := DefaultThrottleConfig()
	cfg.EnableSubnetLimiting = false
	h := throttledRouter(cfg)

	// The attacker, 198.51.100.7, claims to be the victim and collects 404s.
	for i := 0; i < 25; i++ {
		req := httptest.NewRequest(http.MethodGet, "/missing", nil)
		req.RemoteAddr = "127.0.0.1:40000"
		req.Header.Set("X-Forwarded-For", "203.0.113.50, 198.51.100.7")
		h.ServeHTTP(httptest.NewRecorder(), req)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:40001"
	req.Header.Set("X-Forwarded-For", "203.0.113.50")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("the victim, 203.0.113.50, got %d (%s) after an attacker used its address", rec.Code, rec.Body.String())
	}
}
