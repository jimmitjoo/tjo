package security

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// sharedCounter is one backend every throttler in a test counts on.
type sharedCounter struct {
	mu     sync.Mutex
	n      map[string]int64
	fail   error
	during func() // runs inside Incr
	keys   []string
}

func (c *sharedCounter) Incr(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	if c.during != nil {
		c.during()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail != nil {
		return 0, c.fail
	}
	if c.n == nil {
		c.n = map[string]int64{}
	}
	c.keys = append(c.keys, key)
	c.n[key]++
	return c.n[key], nil
}

func (c *sharedCounter) ResetCounter(ctx context.Context, key string) error { return nil }

func sharedConfig(counter Counter) ThrottleConfig {
	cfg := DefaultThrottleConfig()
	cfg.RequestsPerMinute = 10
	cfg.BurstSize = 2 // the shared count does not use it
	cfg.EnableSubnetLimiting = false
	cfg.Counter = counter
	at := time.Date(2026, 6, 1, 12, 0, 30, 0, time.UTC)
	cfg.Clock = func() time.Time { return at }
	return cfg
}

func fromIP(ip string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = ip + ":1234"
	return r
}

// Two instances, each with its own middleware, that share a Counter let one
// address's RequestsPerMinute through together, not each (#400).
func TestIPThrottleSharesTheBudgetAcrossInstances(t *testing.T) {
	counter := &sharedCounter{}
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	instances := []http.Handler{IPThrottleMiddleware(sharedConfig(counter))(ok), IPThrottleMiddleware(sharedConfig(counter))(ok)}

	var passed, limited, other atomic.Int64
	var wg sync.WaitGroup
	for i := range 30 {
		h := instances[i%2]
		wg.Go(func() {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, fromIP("203.0.113.7"))
			switch w.Code {
			case http.StatusOK:
				passed.Add(1)
			case http.StatusTooManyRequests:
				limited.Add(1)
			default:
				other.Add(1)
			}
		})
	}
	wg.Wait()
	if passed.Load() != 10 || limited.Load() != 20 || other.Load() != 0 {
		t.Errorf("passed %d, limited %d, other %d; want 10, 20, 0", passed.Load(), limited.Load(), other.Load())
	}

	// Another address has its own budget, and the counter never sees the
	// address itself.
	w := httptest.NewRecorder()
	instances[0].ServeHTTP(w, fromIP("198.51.100.1"))
	if w.Code != http.StatusOK {
		t.Errorf("another address: %d", w.Code)
	}
	for _, k := range counter.keys {
		if strings.Contains(k, "203.0.113.7") || strings.Contains(k, "198.51.100.1") {
			t.Errorf("counter key %q carries the address", k)
		}
	}
}

// A backend outage refuses with 503 by default and lets requests through
// with FailOpen; the black- and whitelists still work without it.
func TestIPThrottleSharedOutage(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	for _, open := range []bool{false, true} {
		cfg := sharedConfig(&sharedCounter{fail: errors.New("connection refused")})
		cfg.CounterFailOpen = open
		cfg.WhitelistedIPs = []string{"192.0.2.10"}
		cfg.BlacklistedIPs = []string{"192.0.2.66"}
		h := IPThrottleMiddleware(cfg)(ok)

		w := httptest.NewRecorder()
		h.ServeHTTP(w, fromIP("203.0.113.7"))
		want := http.StatusServiceUnavailable
		if open {
			want = http.StatusOK
		}
		if w.Code != want {
			t.Errorf("FailOpen %v: status %d, want %d", open, w.Code, want)
		}
		if !open && w.Header().Get("Retry-After") != "1" {
			t.Errorf("503 without Retry-After 1: %v", w.Header())
		}

		for ip, want := range map[string]int{"192.0.2.10": http.StatusOK, "192.0.2.66": http.StatusTooManyRequests} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, fromIP(ip))
			if w.Code != want {
				t.Errorf("FailOpen %v, %s: status %d, want %d", open, ip, w.Code, want)
			}
		}
	}
}

// Incr runs on the network, so it is never called with the throttler's
// locks held: a counter that reads the throttler's stats meanwhile would
// deadlock otherwise.
func TestIPThrottleCountsWithoutItsLocks(t *testing.T) {
	counter := &sharedCounter{}
	throttler := NewIPThrottler(sharedConfig(counter))
	t.Cleanup(throttler.Stop)
	counter.during = func() { _ = throttler.GetStats() }

	done := make(chan bool, 1)
	go func() {
		ok, _ := throttler.Allow(fromIP("203.0.113.7"))
		done <- ok
	}()
	select {
	case ok := <-done:
		if !ok {
			t.Error("the first request was refused")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Allow held a lock while counting: GetStats inside Incr deadlocked")
	}
}

// The shared budget is per window of the clock: the next minute starts a
// new count.
func TestIPThrottleSharedWindow(t *testing.T) {
	counter := &sharedCounter{}
	cfg := sharedConfig(counter)
	at := time.Date(2026, 6, 1, 12, 0, 59, 0, time.UTC)
	cfg.Clock = func() time.Time { return at }
	cfg.RequestsPerMinute = 1
	throttler := NewIPThrottler(cfg)
	t.Cleanup(throttler.Stop)

	if ok, _ := throttler.Allow(fromIP("203.0.113.7")); !ok {
		t.Fatal("first request refused")
	}
	if ok, why := throttler.Allow(fromIP("203.0.113.7")); ok || why != "Rate limit exceeded" {
		t.Fatalf("second request in the minute: %v %q", ok, why)
	}
	at = at.Add(time.Second)
	if ok, _ := throttler.Allow(fromIP("203.0.113.7")); !ok {
		t.Error("the next minute is still counted as the first")
	}
}
