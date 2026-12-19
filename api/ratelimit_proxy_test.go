package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

// Behind a trusted proxy GetClientIP took the leftmost X-Forwarded-For entry,
// the one the client wrote, and an X-Real-IP of any string before it (#345).

func limitedBehind(proxies ...string) http.Handler {
	limiter := NewTokenBucket(2, 2, time.Minute)
	r := chi.NewRouter()
	r.Use(RateLimitMiddleware(limiter, TrustedProxyIPKeyFunc(proxies)))
	r.Post("/v1/login", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	return r
}

func throughLimit(t *testing.T, h http.Handler, remote string, headers func(i int) map[string]string) int {
	t.Helper()
	allowed := 0
	for i := 0; i < 10; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/login", nil)
		req.RemoteAddr = remote
		for k, v := range headers(i) {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			allowed++
		}
	}
	return allowed
}

func TestTheTrustedProxyLimitCannotBeBypassedWithTheLeftmostEntry(t *testing.T) {
	n := throughLimit(t, limitedBehind("10.0.0.1"), "10.0.0.1:5555", func(i int) map[string]string {
		return map[string]string{"X-Forwarded-For": fmt.Sprintf("203.0.113.%d, 198.51.100.7", i+1)}
	})
	if n > 2 {
		t.Fatalf("one client (198.51.100.7) got %d of 10 requests through a limit of 2", n)
	}
}

func TestTheTrustedProxyLimitIgnoresAnXRealIPThatIsNoAddress(t *testing.T) {
	n := throughLimit(t, limitedBehind("10.0.0.1"), "10.0.0.1:5555", func(i int) map[string]string {
		return map[string]string{"X-Real-IP": fmt.Sprintf("not-an-ip-%d", i), "X-Forwarded-For": "198.51.100.7"}
	})
	if n > 2 {
		t.Fatalf("one client got %d of 10 requests through by varying X-Real-IP", n)
	}
}

// An IPv6 proxy's RemoteAddr is "[::1]:port". Cutting at the last colon kept
// the brackets, so "[::1]" never matched a trusted "::1" and every client
// behind it shared the proxy's one bucket.
func TestAnIPv6TrustedProxyIsRecognised(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "[::1]:5555"
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got := GetClientIP(req, []string{"::1"}); got != "198.51.100.7" {
		t.Fatalf("GetClientIP behind [::1] = %q, want the client 198.51.100.7", got)
	}
}
