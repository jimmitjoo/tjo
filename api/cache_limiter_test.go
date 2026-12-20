package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/gomodule/redigo/redis"

	"github.com/jimmitjoo/tjo/cache"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

type limiterClock struct{ at atomic.Pointer[time.Time] }

func newLimiterClock(t time.Time) *limiterClock {
	c := &limiterClock{}
	c.set(t)
	return c
}
func (c *limiterClock) set(t time.Time)     { c.at.Store(&t) }
func (c *limiterClock) now() time.Time      { return *c.at.Load() }
func (c *limiterClock) add(d time.Duration) { c.set(c.now().Add(d)) }

// limitedServer is one application instance: its own limiter on counter,
// behind the router.
func limitedServer(t *testing.T, counter Counter, cfg CacheLimiterConfig) *httptest.Server {
	t.Helper()
	limiter, err := NewCacheLimiter(counter, cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Use(RateLimitMiddleware(limiter, func(*http.Request) string { return "one-client" }))
	r.Get("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv
}

// Two instances sharing one backend let the limit through together, not
// each: 60 concurrent requests across both with a limit of 25 get exactly 25
// answers (#400).
func TestCacheLimiterHoldsAcrossInstances(t *testing.T) {
	clock := newLimiterClock(time.Date(2026, 6, 1, 12, 0, 30, 0, time.UTC))
	cfg := CacheLimiterConfig{Limit: 25, Window: time.Minute, Clock: clock.now}
	run := func(t *testing.T, a, b Counter) {
		servers := []*httptest.Server{limitedServer(t, a, cfg), limitedServer(t, b, cfg)}
		var ok, limited, other atomic.Int64
		var wg sync.WaitGroup
		for i := range 60 {
			srv := servers[i%2]
			wg.Go(func() {
				res, err := srv.Client().Get(srv.URL)
				if err != nil {
					other.Add(1)
					return
				}
				res.Body.Close()
				switch res.StatusCode {
				case http.StatusOK:
					ok.Add(1)
				case http.StatusTooManyRequests:
					limited.Add(1)
				default:
					other.Add(1)
				}
			})
		}
		wg.Wait()
		if ok.Load() != 25 || limited.Load() != 35 || other.Load() != 0 {
			t.Errorf("ok %d, limited %d, other %d; want 25, 35, 0", ok.Load(), limited.Load(), other.Load())
		}
	}

	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		dsn := e.DSN(t)
		var caches [2]Counter
		for i := range caches {
			db, err := sql.Open(e.Driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			d := cache.DialectSQLite
			switch e.Kind {
			case testdb.KindPostgres:
				d = cache.DialectPostgres
			case testdb.KindMySQL:
				d = cache.DialectMySQL
			}
			c := cache.NewSQLCache(db, d, "app:")
			c.SetClock(clock.now)
			if err := c.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			caches[i] = c
		}
		run(t, caches[0], caches[1])
	})

	t.Run("redis", func(t *testing.T) {
		s := miniredis.RunT(t)
		pool := func() *redis.Pool {
			p := &redis.Pool{MaxActive: 100, Dial: func() (redis.Conn, error) { return redis.Dial("tcp", s.Addr()) }}
			t.Cleanup(func() { p.Close() })
			return p
		}
		run(t, &cache.RedisCache{Conn: pool(), Prefix: "app:"}, &cache.RedisCache{Conn: pool(), Prefix: "app:"})
	})
}

// mapCounter is a Counter in memory, with an error to fail with.
type mapCounter struct {
	mu   sync.Mutex
	n    map[string]int64
	fail error
	keys []string
}

func (m *mapCounter) Incr(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return 0, m.fail
	}
	if m.n == nil {
		m.n = map[string]int64{}
	}
	m.keys = append(m.keys, key)
	m.n[key]++
	return m.n[key], nil
}

func (m *mapCounter) ResetCounter(ctx context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.n, key)
	return m.fail
}

func getLimited(t *testing.T, h http.Handler) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	return w
}

func limitedHandler(t *testing.T, limiter RateLimiter) http.Handler {
	t.Helper()
	return RateLimitMiddleware(limiter, func(*http.Request) string { return "client" })(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
}

func TestCacheLimiterHeadersWindowAndReset(t *testing.T) {
	clock := newLimiterClock(time.Date(2026, 6, 1, 12, 0, 40, 0, time.UTC))
	counter := &mapCounter{}
	limiter, err := NewCacheLimiter(counter, CacheLimiterConfig{Limit: 2, Window: time.Minute, Clock: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	h := limitedHandler(t, limiter)
	windowEnd := time.Date(2026, 6, 1, 12, 1, 0, 0, time.UTC)

	for i, remaining := range []string{"1", "0"} {
		w := getLimited(t, h)
		if w.Code != http.StatusOK || w.Header().Get("X-RateLimit-Remaining") != remaining ||
			w.Header().Get("X-RateLimit-Limit") != "2" || w.Header().Get("X-RateLimit-Reset") != strconv.FormatInt(windowEnd.Unix(), 10) {
			t.Fatalf("request %d: %d %v", i+1, w.Code, w.Header())
		}
	}
	w := getLimited(t, h)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "20" {
		t.Fatalf("over the limit: %d, Retry-After %q, want 429 and the 20 s left of the window", w.Code, w.Header().Get("Retry-After"))
	}

	limiter.Reset("client")
	if w := getLimited(t, h); w.Code != http.StatusOK {
		t.Errorf("after Reset: %d", w.Code)
	}

	clock.set(windowEnd)
	if w := getLimited(t, h); w.Code != http.StatusOK || w.Header().Get("X-RateLimit-Remaining") != "1" {
		t.Errorf("next window: %d, remaining %q", w.Code, w.Header().Get("X-RateLimit-Remaining"))
	}

	// The client's key is not in the counter's key, only its hash.
	for _, k := range counter.keys {
		if len(k) == 0 || k == "client" || containsString(k, "client") {
			t.Errorf("counter key %q carries the client key", k)
		}
	}
}

func containsString(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// A window below a second is keyed by its own start, so two of them in one
// second are two windows.
func TestCacheLimiterSubSecondWindows(t *testing.T) {
	clock := newLimiterClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	limiter, err := NewCacheLimiter(&mapCounter{}, CacheLimiterConfig{Limit: 1, Window: 250 * time.Millisecond, Clock: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := limiter.Allow("k"); !ok {
		t.Fatal("first request refused")
	}
	if ok, _ := limiter.Allow("k"); ok {
		t.Fatal("second request in the window allowed")
	}
	clock.add(300 * time.Millisecond)
	if ok, _ := limiter.Allow("k"); !ok {
		t.Error("the next 250 ms window, in the same second, is still counted as the first")
	}
}

// A backend that fails refuses with 503 under FailClosed, the default, and
// lets the request through under FailOpen; both say so through Log.
func TestCacheLimiterFailMode(t *testing.T) {
	outage := errors.New("connection refused")
	for _, c := range []struct {
		name string
		mode FailMode
		want int
	}{{"closed by default", FailClosed, http.StatusServiceUnavailable}, {"open", FailOpen, http.StatusOK}} {
		t.Run(c.name, func(t *testing.T) {
			var logged []error
			limiter, err := NewCacheLimiter(&mapCounter{fail: outage}, CacheLimiterConfig{
				Limit: 10, Window: time.Minute, OnError: c.mode,
				Log: func(key string, err error) { logged = append(logged, err) },
			})
			if err != nil {
				t.Fatal(err)
			}
			w := getLimited(t, limitedHandler(t, limiter))
			if w.Code != c.want {
				t.Fatalf("status %d, want %d", w.Code, c.want)
			}
			if w.Header().Get("X-RateLimit-Remaining") != "" {
				t.Error("rate-limit headers set without a count")
			}
			if c.want == http.StatusServiceUnavailable && (w.Header().Get("Retry-After") != "1" || !containsString(w.Body.String(), "RATE_LIMIT_UNAVAILABLE")) {
				t.Errorf("503 without Retry-After 1 or the code: %v %s", w.Header(), w.Body.String())
			}
			if len(logged) != 1 || !errors.Is(logged[0], outage) {
				t.Errorf("logged %v, want the outage once", logged)
			}
			ok, info := limiter.Allow("other")
			if info == nil || ok != (c.mode == FailOpen) {
				t.Errorf("Allow on an outage: %v, info %v", ok, info)
			}
		})
	}
}

// blockingCounter waits for its context to end.
type blockingCounter struct{}

func (blockingCounter) Incr(ctx context.Context, _ string, _ time.Duration) (int64, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}
func (blockingCounter) ResetCounter(ctx context.Context, _ string) error { return nil }

// Allow has no context, so it gives up after Timeout.
func TestCacheLimiterAllowHonoursTimeout(t *testing.T) {
	limiter, err := NewCacheLimiter(blockingCounter{}, CacheLimiterConfig{Limit: 1, Window: time.Minute, Timeout: 20 * time.Millisecond, Log: func(string, error) {}})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	ok, info := limiter.Allow("k")
	if ok || info == nil || time.Since(start) > time.Second {
		t.Errorf("Allow against a stuck backend: %v, %v after %v", ok, info, time.Since(start))
	}
}

func TestNewCacheLimiterRefusesABadConfig(t *testing.T) {
	for name, c := range map[string]struct {
		counter Counter
		cfg     CacheLimiterConfig
	}{
		"no counter":       {nil, CacheLimiterConfig{Limit: 1, Window: time.Minute}},
		"no limit":         {&mapCounter{}, CacheLimiterConfig{Window: time.Minute}},
		"no window":        {&mapCounter{}, CacheLimiterConfig{Limit: 1}},
		"window under 1ms": {&mapCounter{}, CacheLimiterConfig{Limit: 1, Window: time.Microsecond}},
		"unknown mode":     {&mapCounter{}, CacheLimiterConfig{Limit: 1, Window: time.Minute, OnError: 7}},
	} {
		if _, err := NewCacheLimiter(c.counter, c.cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

type nilInfoLimiter struct{}

func (nilInfoLimiter) Allow(string) (bool, *RateLimitInfo) { return true, nil }
func (nilInfoLimiter) Reset(string)                        {}

// A limiter of the application's own that gives no info does not panic the
// middleware.
func TestRateLimitMiddlewareTakesANilInfo(t *testing.T) {
	if w := getLimited(t, limitedHandler(t, nilInfoLimiter{})); w.Code != http.StatusOK {
		t.Errorf("status %d", w.Code)
	}
}
