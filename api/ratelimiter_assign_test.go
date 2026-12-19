package api

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// denyAll refuses every request and counts how often it was asked.
type denyAll struct{ calls atomic.Int32 }

func (d *denyAll) Allow(string) (bool, *RateLimitInfo) {
	d.calls.Add(1)
	return false, &RateLimitInfo{Limit: 1, Reset: time.Now().Add(time.Minute), RetryAfter: 60}
}
func (d *denyAll) Reset(string) {}

func get(a *API) int {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.RemoteAddr = "198.51.100.7:1234"
	a.ServeHTTP(rec, req)
	return rec.Code
}

// docs/extending.md assigns a custom limiter after New. New had already
// mounted the middleware with the limiter of that moment (none, or its own
// TokenBucket), so the assigned one was never asked: with RateLimitPerMin 0
// the API ran with no limit at all (#346).
func TestALimiterAssignedAfterNewIsUsed(t *testing.T) {
	for _, perMin := range []int{0, 60} {
		a := New(&APIConfig{Version: "v1", RateLimitPerMin: perMin})
		a.Router.Get("/ping", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
		if b, ok := a.RateLimiter.(*TokenBucket); ok {
			b.Stop()
		}
		limiter := &denyAll{}
		a.RateLimiter = limiter // as docs/extending.md shows

		if code := get(a); code != http.StatusTooManyRequests {
			t.Errorf("RateLimitPerMin %d: got %d, want 429 from the assigned limiter", perMin, code)
		}
		if limiter.calls.Load() == 0 {
			t.Errorf("RateLimitPerMin %d: the assigned limiter was never asked", perMin)
		}
	}
}

func TestALimiterInTheConfigIsUsed(t *testing.T) {
	limiter := &denyAll{}
	a := New(&APIConfig{Version: "v1", RateLimiter: limiter})
	a.Router.Get("/ping", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	if code := get(a); code != http.StatusTooManyRequests || limiter.calls.Load() == 0 {
		t.Fatalf("got %d after %d calls, want 429 from the configured limiter", code, limiter.calls.Load())
	}
	if a.RateLimiter != limiter {
		t.Fatal("API.RateLimiter is not the configured limiter")
	}
}

func TestSettingTheLimiterToNilTurnsLimitingOff(t *testing.T) {
	a := New(&APIConfig{Version: "v1", RateLimitPerMin: 1})
	a.Router.Get("/ping", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	a.RateLimiter.(*TokenBucket).Stop()
	a.RateLimiter = nil
	for i := 0; i < 3; i++ {
		if code := get(a); code != http.StatusOK {
			t.Fatalf("request %d with no limiter got %d", i+1, code)
		}
	}
}
