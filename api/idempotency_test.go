package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alexedwards/scs/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	_ "github.com/go-sql-driver/mysql"
	"github.com/gomodule/redigo/redis"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jimmitjoo/tjo/authz"
	"github.com/jimmitjoo/tjo/cache"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/session"
	_ "modernc.org/sqlite"
)

func eachIdempotencyStore(t *testing.T, fn func(t *testing.T, store cache.Cache)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		dsn := "file:" + filepath.Join(t.TempDir(), "idemp.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = db.Close() })

		c := cache.NewSQLCache(db, cache.DialectSQLite, "idemp:")
		if err := c.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		fn(t, c)
	})

	t.Run("redis", func(t *testing.T) {
		mr := miniredis.RunT(t)
		runMiniredisInRealTime(t, mr)
		pool := &redis.Pool{
			Dial: func() (redis.Conn, error) {
				return redis.Dial("tcp", mr.Addr())
			},
		}
		t.Cleanup(func() { _ = pool.Close() })
		fn(t, &cache.RedisCache{Conn: pool, Prefix: "idemp:"})
	})

	if dsn := os.Getenv("TJO_TEST_POSTGRES_DSN"); dsn != "" {
		t.Run("postgres", func(t *testing.T) {
			db := testdb.Open(t, "pgx", dsn)
			c := cache.NewSQLCache(db, cache.DialectPostgres, fmt.Sprintf("idemp:%d:", time.Now().UnixNano()))
			if err := c.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			fn(t, c)
		})
	}

	if dsn := os.Getenv("TJO_TEST_MYSQL_DSN"); dsn != "" {
		t.Run("mysql", func(t *testing.T) {
			db := testdb.Open(t, "mysql", dsn)
			c := cache.NewSQLCache(db, cache.DialectMySQL, fmt.Sprintf("idemp:%d:", time.Now().UnixNano()))
			if err := c.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			fn(t, c)
		})
	}

	if dsn := os.Getenv("TJO_TEST_MARIADB_DSN"); dsn != "" {
		t.Run("mariadb", func(t *testing.T) {
			db := testdb.Open(t, "mysql", dsn)
			c := cache.NewSQLCache(db, cache.DialectMySQL, fmt.Sprintf("idemp:%d:", time.Now().UnixNano()))
			if err := c.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			fn(t, c)
		})
	}
}

// runMiniredisInRealTime moves mr's clock along with the wall clock until the
// test ends. miniredis expires keys only when FastForward is called, so
// without this a lock on it never expired and a test that waited past the
// lock's TTL passed with renewal switched off (#247).
func runMiniredisInRealTime(t *testing.T, mr *miniredis.Miniredis) {
	t.Helper()
	stop := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		last := time.Now()
		for {
			select {
			case <-stop:
				return
			case now := <-tick.C:
				mr.FastForward(now.Sub(last))
				last = now
			}
		}
	}()
	// Cleanups run last in, first out, so this stops before RunT closes mr.
	t.Cleanup(func() {
		close(stop)
		<-stopped
	})
}

func newIdempotencyRouter(store cache.Cache, handler http.HandlerFunc, opts ...IdempotencyOption) http.Handler {
	r := chi.NewRouter()
	// Simulate auth middleware attaching an authz.Actor from X-Test-User when present.
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if uid := r.Header.Get("X-Test-User"); uid != "" {
				r = r.WithContext(authz.WithActor(r.Context(), authz.Actor{
					ID:             uid,
					OrganizationID: r.Header.Get("X-Test-Org"),
				}))
			}
			next.ServeHTTP(w, r)
		})
	})
	r.Use(Idempotency(store, opts...))
	r.Post("/orders", handler)
	r.Post("/refunds", handler)
	r.Get("/orders", handler)
	return r
}

func authPost(path, body, key, user string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set(IdempotencyKeyHeader, key)
	}
	if user != "" {
		req.Header.Set("X-Test-User", user)
	}
	return req
}

// Two identical POSTs through the router produce one side effect and the exact
// same status, headers and body, with Idempotency-Replayed: true on the repeat.
func TestIdempotencyReplaysResponseAndRunsOnce(t *testing.T) {
	eachIdempotencyStore(t, func(t *testing.T, store cache.Cache) {
		var calls atomic.Int32
		r := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			raw, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Location", fmt.Sprintf("/orders/%d", n))
			w.Header().Set("X-Side-Effect", fmt.Sprintf("%d", n))
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"order_id": n, "echo": string(raw)})
		})

		body := `{"sku":"ABC-1","qty":2}`

		req1 := authPost("/orders", body, "order-key-1", "alice")
		req1.Header.Set("Authorization", "Bearer jwt-v1")
		rec1 := httptest.NewRecorder()
		r.ServeHTTP(rec1, req1)

		if rec1.Code != http.StatusCreated {
			t.Fatalf("first status = %d, want 201 (%s)", rec1.Code, rec1.Body.String())
		}
		if rec1.Header().Get(IdempotencyReplayedHeader) != "" {
			t.Fatalf("first response should not have %s header", IdempotencyReplayedHeader)
		}

		// Retry after JWT refresh (same authz.Actor ID, new bearer token) still replays.
		req2 := authPost("/orders", body, "order-key-1", "alice")
		req2.Header.Set("Authorization", "Bearer jwt-v2-refreshed")
		rec2 := httptest.NewRecorder()
		r.ServeHTTP(rec2, req2)

		if rec2.Code != http.StatusCreated {
			t.Fatalf("second status = %d, want 201 (%s)", rec2.Code, rec2.Body.String())
		}
		if rec2.Header().Get(IdempotencyReplayedHeader) != "true" {
			t.Fatalf("second response missing %s: true", IdempotencyReplayedHeader)
		}
		if rec2.Header().Get("Location") != "/orders/1" || rec2.Header().Get("X-Side-Effect") != "1" {
			t.Fatalf("replayed headers = %v", rec2.Header())
		}
		if rec2.Body.String() != rec1.Body.String() {
			t.Fatalf("replayed body = %q, want %q", rec2.Body.String(), rec1.Body.String())
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("handler ran %d times, want 1", got)
		}
	})
}

// Reusing an Idempotency-Key with a different body or different path returns
// 422 Unprocessable Entity without executing the handler again.
func TestIdempotencyRejectsDifferentBodyOrPathWith422(t *testing.T) {
	eachIdempotencyStore(t, func(t *testing.T, store cache.Cache) {
		var calls atomic.Int32
		r := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})

		req1 := authPost("/orders", `{"amount":100}`, "k-422", "alice")
		rec1 := httptest.NewRecorder()
		r.ServeHTTP(rec1, req1)
		if rec1.Code != http.StatusCreated {
			t.Fatalf("first status = %d, want 201", rec1.Code)
		}

		// Same key, different body -> 422.
		req2 := authPost("/orders", `{"amount":200}`, "k-422", "alice")
		rec2 := httptest.NewRecorder()
		r.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusUnprocessableEntity {
			t.Fatalf("different body status = %d, want 422 (%s)", rec2.Code, rec2.Body.String())
		}

		// Same key, same body, different endpoint path -> 422.
		req3 := authPost("/refunds", `{"amount":100}`, "k-422", "alice")
		rec3 := httptest.NewRecorder()
		r.ServeHTTP(rec3, req3)
		if rec3.Code != http.StatusUnprocessableEntity {
			t.Fatalf("different path status = %d, want 422 (%s)", rec3.Code, rec3.Body.String())
		}

		if got := calls.Load(); got != 1 {
			t.Fatalf("handler ran %d times, want 1", got)
		}
	})
}

// Distinct callers using the same Idempotency-Key must be isolated so one
// caller never receives another caller's response.
func TestIdempotencyIsolatesDistinctCallers(t *testing.T) {
	eachIdempotencyStore(t, func(t *testing.T, store cache.Cache) {
		var calls atomic.Int32
		r := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			actor, _ := authz.ActorFrom(r.Context())
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"caller":%q,"n":%d}`, actor.ID, n)
		})

		reqAlice := authPost("/orders", `{"item":1}`, "shared-key", "alice")
		recAlice := httptest.NewRecorder()
		r.ServeHTTP(recAlice, reqAlice)

		reqBob := authPost("/orders", `{"item":1}`, "shared-key", "bob")
		recBob := httptest.NewRecorder()
		r.ServeHTTP(recBob, reqBob)

		if recAlice.Code != http.StatusCreated || recBob.Code != http.StatusCreated {
			t.Fatalf("statuses = (%d, %d), want (201, 201)", recAlice.Code, recBob.Code)
		}
		if strings.Contains(recBob.Body.String(), "alice") {
			t.Fatalf("Bob received Alice's cached response: %s", recBob.Body.String())
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("handler ran %d times across 2 distinct callers, want 2", got)
		}
	})
}

// Concurrent identical POSTs with the same Idempotency-Key execute the handler
// once and return the identical response to every caller.
func TestIdempotencyConcurrentIdenticalPOSTsRunOnceAndReplay(t *testing.T) {
	eachIdempotencyStore(t, func(t *testing.T, store cache.Cache) {
		var calls atomic.Int32
		r := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			time.Sleep(80 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"order_id":%d}`, n)
		}, WithIdempotencyConcurrentWait(3*time.Second))

		const workers = 8
		start := make(chan struct{})
		results := make([]*httptest.ResponseRecorder, workers)
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func(idx int) {
				defer wg.Done()
				<-start
				req := authPost("/orders", `{"sku":"X"}`, "concurrent-1", "alice")
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)
				results[idx] = rec
			}(i)
		}
		close(start)
		wg.Wait()

		if got := calls.Load(); got != 1 {
			t.Fatalf("handler ran %d times under %d concurrent identical POSTs, want 1", got, workers)
		}
		replayedCount := 0
		for i, rec := range results {
			if rec.Code != http.StatusCreated {
				t.Fatalf("worker %d status = %d, want 201 (%s)", i, rec.Code, rec.Body.String())
			}
			if rec.Body.String() != `{"order_id":1}` {
				t.Fatalf("worker %d body = %q, want {\"order_id\":1}", i, rec.Body.String())
			}
			if rec.Header().Get(IdempotencyReplayedHeader) == "true" {
				replayedCount++
			}
		}
		if replayedCount != workers-1 {
			t.Fatalf("replayed responses = %d, want %d", replayedCount, workers-1)
		}
	})
}

// With ConcurrentWait == 0 (or when the wait budget expires), a concurrent
// duplicate gets 409 Conflict with Retry-After, and a later retry replays 201.
func TestIdempotencyConcurrentConflictReturns409WhenNotWaiting(t *testing.T) {
	eachIdempotencyStore(t, func(t *testing.T, store cache.Cache) {
		entered := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32

		r := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			close(entered)
			<-release
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"ord-1"}`))
		}, WithIdempotencyConcurrentWait(0))

		rec1 := httptest.NewRecorder()
		done1 := make(chan struct{})
		go func() {
			defer close(done1)
			req1 := authPost("/orders", `{"a":1}`, "in-flight-1", "alice")
			r.ServeHTTP(rec1, req1)
		}()

		<-entered

		req2 := authPost("/orders", `{"a":1}`, "in-flight-1", "alice")
		rec2 := httptest.NewRecorder()
		r.ServeHTTP(rec2, req2)

		if rec2.Code != http.StatusConflict {
			t.Fatalf("in-flight duplicate status = %d, want 409 (%s)", rec2.Code, rec2.Body.String())
		}
		if rec2.Header().Get("Retry-After") == "" {
			t.Errorf("409 response missing Retry-After header")
		}

		close(release)
		<-done1

		if rec1.Code != http.StatusCreated {
			t.Fatalf("first status = %d, want 201", rec1.Code)
		}

		// Retry after completion replays 201.
		req3 := authPost("/orders", `{"a":1}`, "in-flight-1", "alice")
		rec3 := httptest.NewRecorder()
		r.ServeHTTP(rec3, req3)
		if rec3.Code != http.StatusCreated || rec3.Header().Get(IdempotencyReplayedHeader) != "true" {
			t.Fatalf("post-completion retry = (%d, replayed=%q), want (201, true)",
				rec3.Code, rec3.Header().Get(IdempotencyReplayedHeader))
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("handler ran %d times, want 1", got)
		}
	})
}

// 5xx responses and panics must NOT be cached and must release the lock so a
// client retry with the same Idempotency-Key can succeed once the server recovers.
func TestIdempotencyDoesNotCache5xxOrPanicAndAllowsRetry(t *testing.T) {
	eachIdempotencyStore(t, func(t *testing.T, store cache.Cache) {
		var attempt atomic.Int32
		r := chi.NewRouter()
		r.Use(ErrorHandler(false))
		r.Use(Idempotency(store, WithIdempotencyCaller(func(*http.Request) string { return "alice" })))
		r.Post("/orders", func(w http.ResponseWriter, r *http.Request) {
			switch attempt.Add(1) {
			case 1:
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"db down"}`))
			case 2:
				panic("transient nil deref")
			default:
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}
		})

		do := func() *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(`{"x":1}`))
			req.Header.Set(IdempotencyKeyHeader, "retry-after-5xx")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			return rec
		}

		if rec := do(); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("attempt 1 status = %d, want 503", rec.Code)
		}
		if rec := do(); rec.Code != http.StatusInternalServerError {
			t.Fatalf("attempt 2 (panic) status = %d, want 500", rec.Code)
		}
		if rec := do(); rec.Code != http.StatusCreated || rec.Header().Get(IdempotencyReplayedHeader) != "" {
			t.Fatalf("attempt 3 status = %d (replayed=%q), want fresh 201", rec.Code, rec.Header().Get(IdempotencyReplayedHeader))
		}
		if rec := do(); rec.Code != http.StatusCreated || rec.Header().Get(IdempotencyReplayedHeader) != "true" {
			t.Fatalf("attempt 4 status = %d (replayed=%q), want replayed 201", rec.Code, rec.Header().Get(IdempotencyReplayedHeader))
		}
		if got := attempt.Load(); got != 3 {
			t.Fatalf("attempts = %d, want 3", got)
		}
	})
}

// If the first client disconnects right as the handler finishes, the response
// must still be persisted so the client's retry replays instead of duplicating.
func TestIdempotencyStoresResponseEvenIfFirstClientDisconnects(t *testing.T) {
	eachIdempotencyStore(t, func(t *testing.T, store cache.Cache) {
		var calls atomic.Int32
		ctx1, cancel1 := context.WithCancel(context.Background())

		r := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			cancel1() // Simulate client disconnect right after side effect commits.
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"order":"ord-99"}`))
		})

		req1 := authPost("/orders", `{"x":1}`, "disconnect-1", "alice").WithContext(ctx1)
		rec1 := httptest.NewRecorder()
		r.ServeHTTP(rec1, req1)

		req2 := authPost("/orders", `{"x":1}`, "disconnect-1", "alice")
		rec2 := httptest.NewRecorder()
		r.ServeHTTP(rec2, req2)

		if rec2.Code != http.StatusCreated || rec2.Header().Get(IdempotencyReplayedHeader) != "true" {
			t.Fatalf("retry after client disconnect = (%d, replayed=%q), want (201, true)",
				rec2.Code, rec2.Header().Get(IdempotencyReplayedHeader))
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("handler ran %d times after disconnect, want 1", got)
		}
	})
}

// Slow handlers automatically extend their distributed lock past lockTTL.
// SQL backends run inside a testing/synctest bubble so runner stalls cannot eat
// the 1.2s lock TTL (#562); Redis (miniredis) runs on its own real-time clock.
func TestIdempotencyExtendsLockForSlowHandler(t *testing.T) {
	run := func(t *testing.T, store cache.Cache, inBubble bool) {
		var calls atomic.Int32
		entered := make(chan struct{})
		r := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				close(entered)
			}
			// Exceed lockTTL (1.2s) so the lock must be extended to stay held.
			select {
			case <-time.After(2400 * time.Millisecond):
			case <-r.Context().Done():
				t.Errorf("handler context cancelled unexpectedly: %v", context.Cause(r.Context()))
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"slow":true}`))
		}, WithIdempotencyLockTTL(1200*time.Millisecond), WithIdempotencyConcurrentWait(0))

		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			req := authPost("/orders", `{}`, "slow-1", "alice")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			done <- rec
		}()

		<-entered

		// Wait past the initial lockTTL: the lock must still be held, so the
		// duplicate gets 409.
		time.Sleep(1500 * time.Millisecond)
		if inBubble {
			synctest.Wait()
		}
		reqDup := authPost("/orders", `{}`, "slow-1", "alice")
		recDup := httptest.NewRecorder()
		r.ServeHTTP(recDup, reqDup)
		if recDup.Code != http.StatusConflict {
			t.Fatalf("duplicate after initial lockTTL = %d, want 409 (lock was not extended)", recDup.Code)
		}

		rec1 := <-done
		if rec1.Code != http.StatusCreated {
			t.Fatalf("slow handler status = %d, want 201", rec1.Code)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
	}

	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		// Create the isolated database outside the bubble so driver global
		// resolvers belong to no bubble, then open and close sql.DB inside the
		// bubble so driver context-watcher goroutines (such as go-sql-driver/mysql)
		// share the bubble with synctest context channels (#562).
		dsn := e.DSN(t)
		dialect := cache.DialectSQLite
		switch e.Driver {
		case "pgx":
			dialect = cache.DialectPostgres
		case "mysql":
			dialect = cache.DialectMySQL
		}

		synctest.Test(t, func(t *testing.T) {
			db, err := sql.Open(e.Driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)

			c := cache.NewSQLCache(db, dialect, "idemp:")
			c.SetClock(time.Now)
			if err := c.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			run(t, c, true)
		})
	})

	t.Run("redis", func(t *testing.T) {
		mr := miniredis.RunT(t)
		runMiniredisInRealTime(t, mr)
		pool := &redis.Pool{
			Dial: func() (redis.Conn, error) {
				return redis.Dial("tcp", mr.Addr())
			},
		}
		t.Cleanup(func() { _ = pool.Close() })
		run(t, &cache.RedisCache{Conn: pool, Prefix: "idemp:"}, false)
	})
}

// Validation, opt-in/required key, safe methods, body/response limits, and
// fail-closed behavior when misconfigured or when the cache is down.
func TestIdempotencyValidationLimitsAndFailClosed(t *testing.T) {
	mr := miniredis.RunT(t)
	addr := mr.Addr()
	pool := &redis.Pool{
		Dial: func() (redis.Conn, error) { return redis.Dial("tcp", addr) },
	}
	t.Cleanup(func() { _ = pool.Close() })
	store := &cache.RedisCache{Conn: pool, Prefix: "val:"}

	// 1. NewIdempotency fails closed on nil store or store without cache.Locker.
	if _, err := NewIdempotency(nil); !errors.Is(err, ErrIdempotencyStoreRequired) {
		t.Fatalf("NewIdempotency(nil) = %v, want ErrIdempotencyStoreRequired", err)
	}
	if _, err := NewIdempotency(nonLockingCache{}); !errors.Is(err, ErrIdempotencyLockerRequired) {
		t.Fatalf("NewIdempotency(nonLocking) = %v, want ErrIdempotencyLockerRequired", err)
	}
	var ranMisconfigured atomic.Bool
	rBad := newIdempotencyRouter(nil, func(w http.ResponseWriter, r *http.Request) {
		ranMisconfigured.Store(true)
		w.WriteHeader(http.StatusOK)
	})
	reqBad := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(`{}`))
	reqBad.Header.Set(IdempotencyKeyHeader, "k1")
	recBad := httptest.NewRecorder()
	rBad.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusServiceUnavailable || ranMisconfigured.Load() {
		t.Fatalf("misconfigured middleware = (%d, ran=%v), want (503, false)", recBad.Code, ranMisconfigured.Load())
	}

	// 2. Safe methods pass through; missing key passes through by default and 400 with RequireKey.
	var calls atomic.Int32
	rReq := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}, WithIdempotencyRequireKey(), WithIdempotencyMaxRequestBody(16), WithIdempotencyMaxResponseBody(32))

	// GET bypasses even with RequireKey.
	recGet := httptest.NewRecorder()
	rReq.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/orders", nil))
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", recGet.Code)
	}

	// POST without key -> 400 when RequireKey is set.
	recNoKey := httptest.NewRecorder()
	rReq.ServeHTTP(recNoKey, httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(`{}`)))
	if recNoKey.Code != http.StatusBadRequest {
		t.Fatalf("missing required key status = %d, want 400", recNoKey.Code)
	}

	// Invalid keys (whitespace, control chars, > 255 bytes, multiple headers) -> 400.
	for name, headers := range map[string][]string{
		"empty":     {"   "},
		"control":   {"abc\ndef"},
		"too-long":  {strings.Repeat("a", 256)},
		"duplicate": {"k1", "k2"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(`{}`))
		for _, h := range headers {
			req.Header.Add(IdempotencyKeyHeader, h)
		}
		rec := httptest.NewRecorder()
		rReq.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s key status = %d, want 400", name, rec.Code)
		}
	}

	// Oversized request body -> 413.
	reqBig := httptest.NewRequest(http.MethodPost, "/orders", bytes.NewReader(bytes.Repeat([]byte("x"), 32)))
	reqBig.Header.Set(IdempotencyKeyHeader, "big-req")
	recBig := httptest.NewRecorder()
	rReq.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized request status = %d, want 413", recBig.Code)
	}

	// Oversized response body streams in full without truncation AND stores a
	// non-replayable sentinel so retries return 409 without executing twice.
	bigPayload := strings.Repeat("Z", 100)
	var bigCalls atomic.Int32
	rBigResp := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
		bigCalls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(bigPayload))
	}, WithIdempotencyMaxResponseBody(32))

	recBig1 := httptest.NewRecorder()
	rBigResp.ServeHTTP(recBig1, authPost("/orders", `{}`, "big-resp", "alice"))
	if recBig1.Code != http.StatusOK || recBig1.Body.String() != bigPayload {
		t.Fatalf("first oversized response truncated: code=%d len=%d", recBig1.Code, recBig1.Body.Len())
	}
	recBig2 := httptest.NewRecorder()
	rBigResp.ServeHTTP(recBig2, authPost("/orders", `{}`, "big-resp", "alice"))
	if recBig2.Code != http.StatusConflict {
		t.Fatalf("retry of oversized response = %d, want 409 (not replayable)", recBig2.Code)
	}
	recBigDiff := httptest.NewRecorder()
	rBigResp.ServeHTTP(recBigDiff, authPost("/orders", `{"other":1}`, "big-resp", "alice"))
	if recBigDiff.Code != http.StatusUnprocessableEntity {
		t.Fatalf("mismatched retry of oversized response = %d, want 422", recBigDiff.Code)
	}
	if got := bigCalls.Load(); got != 1 {
		t.Fatalf("oversized response handler ran %d times, want 1", got)
	}

	// 3. Cache backend down -> fail closed with 503, handler never runs.
	mr.Close()
	var ranWhenDown atomic.Bool
	rDown := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
		ranWhenDown.Store(true)
		w.WriteHeader(http.StatusCreated)
	})
	reqDown := authPost("/orders", `{}`, "down-1", "alice")
	recDown := httptest.NewRecorder()
	rDown.ServeHTTP(recDown, reqDown)
	if recDown.Code != http.StatusServiceUnavailable || ranWhenDown.Load() {
		t.Fatalf("down cache = (%d, ran=%v), want (503, false)", recDown.Code, ranWhenDown.Load())
	}
}

// A concurrent duplicate with a DIFFERENT body waits for the first request to
// finish and then receives 422 Unprocessable Entity without executing again.
func TestIdempotencyConcurrentDifferentBodyReturns422(t *testing.T) {
	eachIdempotencyStore(t, func(t *testing.T, store cache.Cache) {
		entered := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32

		r := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			close(entered)
			<-release
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"amount":100}`))
		}, WithIdempotencyConcurrentWait(3*time.Second))

		rec1 := httptest.NewRecorder()
		done1 := make(chan struct{})
		go func() {
			defer close(done1)
			req1 := authPost("/orders", `{"amount":100}`, "conc-422", "alice")
			r.ServeHTTP(rec1, req1)
		}()

		<-entered

		rec2 := httptest.NewRecorder()
		done2 := make(chan struct{})
		go func() {
			defer close(done2)
			req2 := authPost("/orders", `{"amount":200}`, "conc-422", "alice")
			r.ServeHTTP(rec2, req2)
		}()

		time.Sleep(40 * time.Millisecond)
		close(release)
		<-done1
		<-done2

		if rec1.Code != http.StatusCreated {
			t.Fatalf("first status = %d, want 201", rec1.Code)
		}
		if rec2.Code != http.StatusUnprocessableEntity {
			t.Fatalf("concurrent different body status = %d, want 422 (%s)", rec2.Code, rec2.Body.String())
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
	})
}

// After the configured TTL expires, reusing the same Idempotency-Key runs fresh.
func TestIdempotencyExpiresAfterTTL(t *testing.T) {
	mr := miniredis.RunT(t)
	addr := mr.Addr()
	pool := &redis.Pool{
		Dial: func() (redis.Conn, error) { return redis.Dial("tcp", addr) },
	}
	t.Cleanup(func() { _ = pool.Close() })
	store := &cache.RedisCache{Conn: pool, Prefix: "ttl:"}

	var calls atomic.Int32
	r := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"n":%d}`, n)
	}, WithIdempotencyTTL(2*time.Second))

	do := func() *httptest.ResponseRecorder {
		req := authPost("/orders", `{}`, "exp-1", "alice")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	if rec := do(); rec.Body.String() != `{"n":1}` {
		t.Fatalf("first = %q", rec.Body.String())
	}
	if rec := do(); rec.Body.String() != `{"n":1}` || rec.Header().Get(IdempotencyReplayedHeader) != "true" {
		t.Fatalf("before expiry = %q (replayed=%q)", rec.Body.String(), rec.Header().Get(IdempotencyReplayedHeader))
	}

	mr.FastForward(3 * time.Second)

	if rec := do(); rec.Body.String() != `{"n":2}` || rec.Header().Get(IdempotencyReplayedHeader) != "" {
		t.Fatalf("after expiry = %q (replayed=%q), want fresh {\"n\":2}", rec.Body.String(), rec.Header().Get(IdempotencyReplayedHeader))
	}
}

// outageBackend is a store whose reachability and clock the test controls.
// Unless it runs in real time, its clock moves only when advance is called,
// on miniredis and on SQL alike, so "inside the lock TTL" does not depend on
// how fast the test runs.
type outageBackend struct {
	store    *flakyStore
	locker   cache.Locker
	down     func() // the store stops answering
	up       func() // the store answers again
	loseLock func() // every lock disappears, as on a flush or an eviction
	advance  func(time.Duration)
	// cutLockWrite makes the next write that takes a lock apply and lose its
	// answer, as when the caller's context ends while it runs (#616).
	cutLockWrite func()
}

// flakyStore fails writes or one read on demand, and can run code right after
// a read, while the locker keeps working.
type flakyStore struct {
	cache.Cache
	failSet     atomic.Bool
	failNextGet atomic.Bool
	afterGet    atomic.Pointer[func()]
}

func (s *flakyStore) Set(ctx context.Context, key string, val any, ttl ...int) error {
	if s.failSet.Load() {
		return errors.New("simulated store write failure")
	}
	return s.Cache.Set(ctx, key, val, ttl...)
}

func (s *flakyStore) Get(ctx context.Context, key string) (any, error) {
	if s.failNextGet.CompareAndSwap(true, false) {
		return nil, errors.New("simulated transient read failure")
	}
	v, err := s.Cache.Get(ctx, key)
	if f := s.afterGet.Swap(nil); f != nil {
		(*f)()
	}
	return v, err
}

func eachIdempotencyOutageBackend(t *testing.T, realTime bool, fn func(t *testing.T, b *outageBackend)) {
	t.Helper()

	t.Run("redis", func(t *testing.T) {
		// The issue's reproduction: miniredis answers every command with an
		// error while the store is down.
		mr := miniredis.RunT(t)
		advance := mr.FastForward
		if realTime {
			runMiniredisInRealTime(t, mr)
			advance = time.Sleep
		}
		var cut atomic.Bool
		pool := &redis.Pool{Dial: func() (redis.Conn, error) {
			conn, err := redis.Dial("tcp", mr.Addr())
			if err != nil {
				return nil, err
			}
			return &cutLockConn{Conn: conn, cut: &cut}, nil
		}}
		t.Cleanup(func() { _ = pool.Close() })
		rc := &cache.RedisCache{Conn: pool, Prefix: "outage:"}
		fn(t, &outageBackend{
			store:  &flakyStore{Cache: rc},
			locker: rc,
			down:   func() { mr.SetError("LOADING simulated outage") },
			up:     func() { mr.SetError("") },
			loseLock: func() {
				for _, k := range mr.Keys() {
					if strings.HasPrefix(k, "outage:lock:") {
						mr.Del(k)
					}
				}
			},
			advance:      advance,
			cutLockWrite: func() { cut.Store(true) },
		})
	})

	sqlBackend := func(t *testing.T, driver, dsn string, dialect cache.Dialect, prefix string) {
		if driver != "sqlite" {
			dsn = testdb.Isolate(t, driver, dsn)
		}
		base, err := sql.Open(driver, dsn)
		if err != nil {
			t.Fatal(err)
		}
		var cut atomic.Bool
		db := sql.OpenDB(cutLockConnector{drv: base.Driver(), dsn: dsn, cut: &cut})
		_ = base.Close()
		// One connection, so holding it makes the store unreachable to the
		// middleware: its calls wait until their deadline, as on a hung link.
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = db.Close() })
		sc := cache.NewSQLCache(db, dialect, prefix)
		advance := time.Sleep
		if !realTime {
			// Each read moves the clock by 1µs, as a real one never stands
			// still: MySQL reports no row for an UPDATE that writes the value
			// a row already has, so two renewals at one instant would read as
			// a lost lock.
			base := time.Now()
			var offset, ticks atomic.Int64
			sc.SetClock(func() time.Time {
				return base.Add(time.Duration(offset.Load()) + time.Duration(ticks.Add(1))*time.Microsecond)
			})
			advance = func(d time.Duration) { offset.Add(int64(d)) }
		}
		if err := sc.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var held *sql.Conn
		fn(t, &outageBackend{
			store:  &flakyStore{Cache: sc},
			locker: sc,
			down: func() {
				mu.Lock()
				defer mu.Unlock()
				if held != nil {
					return
				}
				c, err := db.Conn(context.Background())
				if err != nil {
					t.Errorf("hold connection: %v", err)
					return
				}
				held = c
			},
			up: func() {
				mu.Lock()
				defer mu.Unlock()
				if held != nil {
					_ = held.Close()
					held = nil
				}
			},
			loseLock: func() {
				q := "DELETE FROM tjo_cache_locks WHERE lock_key LIKE ?"
				if driver == "pgx" {
					q = "DELETE FROM tjo_cache_locks WHERE lock_key LIKE $1"
				}
				if _, err := db.Exec(q, prefix+"%"); err != nil {
					t.Errorf("lose lock: %v", err)
				}
			},
			advance:      advance,
			cutLockWrite: func() { cut.Store(true) },
		})
	}

	t.Run("sqlite", func(t *testing.T) {
		dsn := "file:" + filepath.Join(t.TempDir(), "idemp.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
		sqlBackend(t, "sqlite", dsn, cache.DialectSQLite, "outage:")
	})
	for _, env := range []struct{ name, driver, env string }{
		{"postgres", "pgx", "TJO_TEST_POSTGRES_DSN"},
		{"mysql", "mysql", "TJO_TEST_MYSQL_DSN"},
		{"mariadb", "mysql", "TJO_TEST_MARIADB_DSN"},
	} {
		dsn := os.Getenv(env.env)
		if dsn == "" {
			continue
		}
		dialect := cache.DialectMySQL
		if env.driver == "pgx" {
			dialect = cache.DialectPostgres
		}
		t.Run(env.name, func(t *testing.T) {
			sqlBackend(t, env.driver, dsn, dialect, fmt.Sprintf("outage:%d:", time.Now().UnixNano()))
		})
	}
}

// outageRouter mounts the middleware on b with a 1s lock TTL and no waiting,
// so a request that finds the key locked gets 409 at once.
func outageRouter(b *outageBackend, handler http.HandlerFunc) http.Handler {
	r := chi.NewRouter()
	r.Use(ErrorHandler(false))
	r.Use(Idempotency(b.store,
		WithIdempotencyLocker(b.locker),
		WithIdempotencyCaller(func(*http.Request) string { return "alice" }),
		WithIdempotencyLockTTL(time.Second),
		WithIdempotencyConcurrentWait(0)))
	r.Post("/orders", handler)
	return r
}

func outagePost(r http.Handler, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(`{"amount":100}`))
	req.Header.Set(IdempotencyKeyHeader, key)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// waitClosed fails the test if ch is not closed within 5s.
func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// If the distributed lock is forcibly lost mid-handler, the handler's context
// is cancelled with cache.ErrLockNotHeld. A handler that finishes anyway may
// have done its work, so when the key is free the middleware takes the lock
// again, stores the response and a retry replays it rather than running the
// handler again (#247). Before, the response was dropped and the retry
// repeated the side effect.
func TestIdempotencyLostLockCancelsHandlerAndStoresItsResponse(t *testing.T) {
	eachIdempotencyOutageBackend(t, false, func(t *testing.T, b *outageBackend) {
		entered := make(chan struct{})
		var ctxCause atomic.Value
		var calls atomic.Int32
		r := outageRouter(b, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) > 1 {
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"run":"again"}`))
				return
			}
			close(entered)
			<-r.Context().Done()
			ctxCause.Store(context.Cause(r.Context()))
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"run":"first"}`))
		})

		done := make(chan struct{})
		go func() { defer close(done); outagePost(r, "lost-1") }()
		<-entered
		b.loseLock()
		waitClosed(t, done, "the handler to be cancelled when its lock was lost")

		if cause, ok := ctxCause.Load().(error); !ok || !errors.Is(cause, cache.ErrLockNotHeld) {
			t.Fatalf("context cause = %v, want ErrLockNotHeld", ctxCause.Load())
		}
		rec := outagePost(r, "lost-1")
		if rec.Body.String() != `{"run":"first"}` || rec.Header().Get(IdempotencyReplayedHeader) != "true" || calls.Load() != 1 {
			t.Fatalf("retry after lost lock = (%d, %q, replayed=%q, calls=%d), want the first response replayed and 1 call",
				rec.Code, rec.Body.String(), rec.Header().Get(IdempotencyReplayedHeader), calls.Load())
		}
	})
}

// A handler that lost its lock does not overwrite the response of a request
// that took the lock after it and finished first: that one is what its own
// client and any retry are shown.
func TestIdempotencyLostLockDoesNotOverwriteANewerResponse(t *testing.T) {
	eachIdempotencyOutageBackend(t, false, func(t *testing.T, b *outageBackend) {
		entered, cancelled, proceed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		r := outageRouter(b, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) > 1 {
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"run":"second"}`))
				return
			}
			close(entered)
			<-r.Context().Done()
			close(cancelled)
			<-proceed
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"run":"first"}`))
		})

		done := make(chan struct{})
		go func() { defer close(done); outagePost(r, "lost-2") }()
		<-entered
		b.loseLock()

		// A second request arrives in the window before A's renewer retakes
		// the key (#284), takes the lock, and completes first.
		if rec := outagePost(r, "lost-2"); rec.Body.String() != `{"run":"second"}` {
			t.Fatalf("second request = (%d, %q), want a fresh run", rec.Code, rec.Body.String())
		}
		waitClosed(t, cancelled, "the handler to be cancelled")
		close(proceed)
		<-done

		rec := outagePost(r, "lost-2")
		if rec.Body.String() != `{"run":"second"}` || rec.Header().Get(IdempotencyReplayedHeader) != "true" {
			t.Fatalf("retry = (%d, %q, replayed=%q), want the second response replayed",
				rec.Code, rec.Body.String(), rec.Header().Get(IdempotencyReplayedHeader))
		}
	})
}

// When the first request finishes after losing its lock while a second one
// holds it, the first stores nothing: the holder decides what is stored, so
// retries never see the first response and then the second (review of #279).
// Before, the first stored its response, retries replayed it while the second
// ran, and the second's replaced it when it finished.
func TestIdempotencyLostLockStoresNothingWhileAnotherRequestHoldsIt(t *testing.T) {
	eachIdempotencyOutageBackend(t, false, func(t *testing.T, b *outageBackend) {
		aEntered, aCancelled, aProceed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		bEntered, bProceed := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		r := outageRouter(b, func(w http.ResponseWriter, r *http.Request) {
			switch calls.Add(1) {
			case 1:
				close(aEntered)
				<-r.Context().Done()
				close(aCancelled)
				<-aProceed
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"payment":"A"}`))
			case 2:
				close(bEntered)
				<-bProceed
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"payment":"B"}`))
			default:
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"payment":"C"}`))
			}
		})

		aDone, bDone := make(chan struct{}), make(chan struct{})
		go func() { defer close(aDone); outagePost(r, "held-by-b") }()
		<-aEntered
		b.loseLock()
		// B arrives in the window before A's renewer retakes the key (#284)
		// and takes ownership of the lock.
		var bRec *httptest.ResponseRecorder
		go func() { defer close(bDone); bRec = outagePost(r, "held-by-b") }()
		waitClosed(t, bEntered, "B to start")
		waitClosed(t, aCancelled, "A to be cancelled")
		close(aProceed)
		waitClosed(t, aDone, "A to finish")

		mid := outagePost(r, "held-by-b")
		close(bProceed)
		waitClosed(t, bDone, "B to finish")
		after := outagePost(r, "held-by-b")

		if mid.Code != http.StatusConflict {
			t.Fatalf("retry while B ran = (%d, %q), want 409: only the holder stores", mid.Code, mid.Body.String())
		}
		if bRec.Body.String() != `{"payment":"B"}` || after.Body.String() != `{"payment":"B"}` ||
			after.Header().Get(IdempotencyReplayedHeader) != "true" || calls.Load() != 2 {
			t.Fatalf("B's client = %q, retry after B = (%d, %q, replayed=%q), calls=%d; want B's response replayed",
				bRec.Body.String(), after.Code, after.Body.String(), after.Header().Get(IdempotencyReplayedHeader), calls.Load())
		}
	})
}

// The first request checks for a stored response and writes its own while it
// holds the lock again, so no request can run and store in between. Before,
// the check and the write were separate calls without the lock: a second
// request ran and stored between them, its client was shown its response,
// and the first overwrote it (review of #279).
func TestIdempotencyLostLockCheckAndStoreAreNotInterleaved(t *testing.T) {
	eachIdempotencyOutageBackend(t, false, func(t *testing.T, b *outageBackend) {
		aEntered, aCancelled, aProceed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		r := outageRouter(b, func(w http.ResponseWriter, req *http.Request) {
			if calls.Add(1) == 1 {
				close(aEntered)
				<-req.Context().Done()
				close(aCancelled)
				<-aProceed
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"payment":"A"}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"payment":"B"}`))
		})

		aDone := make(chan struct{})
		go func() { defer close(aDone); outagePost(r, "interleave") }()
		<-aEntered
		b.loseLock()
		waitClosed(t, aCancelled, "A to be cancelled")
		var bRec *httptest.ResponseRecorder
		// Runs B to completion inside A's check for a stored response.
		hook := func() { bRec = outagePost(r, "interleave") }
		b.store.afterGet.Store(&hook)
		close(aProceed)
		waitClosed(t, aDone, "A to finish")

		if bRec == nil {
			t.Fatal("A never checked for a stored response")
		}
		retry := outagePost(r, "interleave")
		if bRec.Code != http.StatusConflict || calls.Load() != 1 {
			t.Fatalf("B inside A's store = (%d, %q), calls=%d; want 409 and B not run", bRec.Code, bRec.Body.String(), calls.Load())
		}
		if retry.Body.String() != `{"payment":"A"}` || retry.Header().Get(IdempotencyReplayedHeader) != "true" {
			t.Fatalf("retry = (%d, %q, replayed=%q), want A's response replayed",
				retry.Code, retry.Body.String(), retry.Header().Get(IdempotencyReplayedHeader))
		}
	})
}

// The renewer takes a lost lock back and the store applies the write, but
// the answer is lost: its context ended while the write ran. The lock was
// then a row or key with a token nobody held, so the request could neither
// renew it nor take the key: it skipped the check for a stored response and
// stored nothing, and once that lock expired a retry ran the handler again.
// TestIdempotencyLostLockCheckAndStoreAreNotInterleaved failed so on a
// loaded PostgreSQL, about once in fifteen runs (#616).
//
// The renewer gives up, which cancels the handler, and then takes the lock
// back, so the test waits for that Lock before it lets the handler finish:
// otherwise the handler can finish first, and the Lock whose answer is lost
// is finishAfterGiveUp's (TestIdempotencyLostLockReclaimWhoseAnswerIsLost-
// StillStores). CI found that order on a loaded runner.
func TestIdempotencyLostLockRetakeWhoseAnswerIsLostStillStores(t *testing.T) {
	eachIdempotencyOutageBackend(t, false, func(t *testing.T, b *outageBackend) {
		locks := &stepLocker{Locker: b.locker, done: make(chan lockCall, 16)}
		b.locker = locks
		aEntered, aCancelled, aProceed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		r := outageRouter(b, func(w http.ResponseWriter, req *http.Request) {
			if calls.Add(1) == 1 {
				close(aEntered)
				<-req.Context().Done()
				close(aCancelled)
				<-aProceed
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"payment":"A"}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"payment":"B"}`))
		})

		aDone := make(chan struct{})
		go func() { defer close(aDone); outagePost(r, "lost-answer") }()
		<-aEntered
		b.cutLockWrite()
		b.loseLock()
		waitClosed(t, aCancelled, "A to be cancelled")
		if err := locks.waitFor(t, 2); err == nil {
			t.Fatal("the renewer's retake had its answer: the cut did not land on it")
		}
		var checked atomic.Bool
		hook := func() { checked.Store(true) }
		b.store.afterGet.Store(&hook)
		close(aProceed)
		waitClosed(t, aDone, "A to finish")

		if !checked.Load() {
			t.Fatal("A never checked for a stored response: it could not hold the key again")
		}
		retry := outagePost(r, "lost-answer")
		if retry.Body.String() != `{"payment":"A"}` || retry.Header().Get(IdempotencyReplayedHeader) != "true" || calls.Load() != 1 {
			t.Fatalf("retry = (%d, %q, replayed=%q), calls=%d; want A's response replayed and the handler run once",
				retry.Code, retry.Body.String(), retry.Header().Get(IdempotencyReplayedHeader), calls.Load())
		}
	})
}

// The other order: the renewer does not take the lock back (here another
// request seems to hold it), so after the handler finishAfterGiveUp takes
// the key, and that Lock is the one whose answer is lost. The Lock leaves no
// lock behind, so reclaimLock tries once more, holds the key and stores A's
// response. Giving up there left the key unlocked and unstored, so a retry
// ran the handler a second time (#616).
func TestIdempotencyLostLockReclaimWhoseAnswerIsLostStillStores(t *testing.T) {
	eachIdempotencyOutageBackend(t, false, func(t *testing.T, b *outageBackend) {
		// Call 1 takes the key for A, call 2 is the renewer's retake.
		locks := &stepLocker{Locker: b.locker, done: make(chan lockCall, 16), refuse: func(n int32) bool { return n == 2 }}
		b.locker = locks
		aEntered, aCancelled, aProceed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		r := outageRouter(b, func(w http.ResponseWriter, req *http.Request) {
			if calls.Add(1) == 1 {
				close(aEntered)
				<-req.Context().Done()
				close(aCancelled)
				<-aProceed
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"payment":"A"}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"payment":"B"}`))
		})

		aDone := make(chan struct{})
		go func() { defer close(aDone); outagePost(r, "lost-reclaim") }()
		<-aEntered
		b.cutLockWrite()
		b.loseLock()
		waitClosed(t, aCancelled, "A to be cancelled")
		if err := locks.waitFor(t, 2); !errors.Is(err, cache.ErrLockNotAcquired) {
			t.Fatalf("the renewer's retake: %v, want it refused", err)
		}
		close(aProceed)
		waitClosed(t, aDone, "A to finish")

		retry := outagePost(r, "lost-reclaim")
		if retry.Body.String() != `{"payment":"A"}` || retry.Header().Get(IdempotencyReplayedHeader) != "true" || calls.Load() != 1 {
			t.Fatalf("retry = (%d, %q, replayed=%q), calls=%d; want A's response replayed and the handler run once",
				retry.Code, retry.Body.String(), retry.Header().Get(IdempotencyReplayedHeader), calls.Load())
		}
	})
}

// lockCall is one stepLocker.Lock call: its number, from 1, and its error.
type lockCall struct {
	n   int32
	err error
}

// stepLocker is a Locker a test can steer and watch. refuse says, by call
// number, which calls are refused with cache.ErrLockNotAcquired without
// reaching the store, and done receives every call once it has returned.
type stepLocker struct {
	cache.Locker
	calls  atomic.Int32
	refuse func(n int32) bool
	done   chan lockCall
}

func (l *stepLocker) Lock(ctx context.Context, key string, ttl time.Duration) (*cache.Lock, error) {
	n := l.calls.Add(1)
	var lk *cache.Lock
	err := cache.ErrLockNotAcquired
	if l.refuse == nil || !l.refuse(n) {
		lk, err = l.Locker.Lock(ctx, key, ttl)
	}
	select {
	case l.done <- lockCall{n, err}:
	default:
	}
	return lk, err
}

// waitFor returns the error of call n, once it has returned.
func (l *stepLocker) waitFor(t *testing.T, n int32) error {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case c := <-l.done:
			if c.n == n {
				return c.err
			}
		case <-timeout:
			t.Fatalf("Lock call %d never returned", n)
			return nil
		}
	}
}

// When the store is unreachable for long enough that the lock renewer gives
// up, the handler's context is cancelled, but a handler may already have
// committed its side effect (a payment charged) and finish anyway. Releasing
// the lock then let a retry take it, find nothing stored and run the handler a
// second time: first=201 retry=201 replayed="" calls=2 (#247). Whatever the
// handler does after the renewer gave up, the lock is kept for a full TTL
// after it returns, and an explicit 2xx the store accepts is stored, so a
// retry inside that time is replayed or refused and never runs the handler
// again. A cancelled handler that wrote nothing, or a 4xx, has not shown that
// it did its work, so it is not stored as the key's result (review of #279).
func TestIdempotencyKeepsLockAfterRenewerGivesUp(t *testing.T) {
	const lockTTL = time.Second

	for _, tc := range []struct {
		name string
		// finish ends the first, cancelled run after its side effect.
		finish func(w http.ResponseWriter, b *outageBackend)
		// replayed: the retry inside the TTL replays the first response.
		// Otherwise it gets 409 and, once the lock has expired, runs fresh.
		replayed bool
	}{
		{
			name: "store recovers and stores the response",
			finish: func(w http.ResponseWriter, b *outageBackend) {
				b.up()
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"charged":1}`))
			},
			replayed: true,
		},
		{
			name: "check for a stored response fails once",
			finish: func(w http.ResponseWriter, b *outageBackend) {
				b.up()
				b.store.failNextGet.Store(true)
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"charged":1}`))
			},
			replayed: true,
		},
		{
			name: "store still refuses the response",
			finish: func(w http.ResponseWriter, b *outageBackend) {
				b.store.failSet.Store(true)
				b.up()
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"charged":1}`))
			},
		},
		{
			name: "handler reports the cancellation as an error",
			finish: func(w http.ResponseWriter, b *outageBackend) {
				b.up()
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"context canceled"}`))
			},
		},
		{
			name: "handler returns without writing",
			finish: func(w http.ResponseWriter, b *outageBackend) {
				b.up()
			},
		},
		{
			name: "handler returns a client error",
			finish: func(w http.ResponseWriter, b *outageBackend) {
				b.up()
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"error":"context canceled"}`))
			},
		},
		{
			name: "handler panics",
			finish: func(w http.ResponseWriter, b *outageBackend) {
				b.up()
				panic("charged, then dereferenced nil")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachIdempotencyOutageBackend(t, false, func(t *testing.T, b *outageBackend) {
				var calls atomic.Int32
				r := outageRouter(b, func(w http.ResponseWriter, r *http.Request) {
					n := calls.Add(1)
					if n > 1 {
						w.WriteHeader(http.StatusCreated)
						fmt.Fprintf(w, `{"charged":%d}`, n)
						return
					}
					b.down()
					// The side effect is committed here, then the renewer gives up.
					select {
					case <-r.Context().Done():
					case <-time.After(5 * time.Second):
						t.Error("renewer did not give up while the store was down")
					}
					tc.finish(w, b)
				})

				first := outagePost(r, "pay-247")
				retry := outagePost(r, "pay-247")
				if tc.replayed {
					if retry.Code != http.StatusCreated || retry.Header().Get(IdempotencyReplayedHeader) != "true" ||
						retry.Body.String() != first.Body.String() {
						t.Fatalf("first=%d retry=%d replayed=%q calls=%d, want the first response replayed",
							first.Code, retry.Code, retry.Header().Get(IdempotencyReplayedHeader), calls.Load())
					}
				} else if retry.Code != http.StatusConflict {
					t.Fatalf("first=%d retry=%d %q replayed=%q calls=%d, want 409 while the lock is kept",
						first.Code, retry.Code, retry.Body.String(), retry.Header().Get(IdempotencyReplayedHeader), calls.Load())
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("handler ran %d times inside the lock TTL, want 1", got)
				}

				// After the lock TTL: a stored response is still replayed; with
				// nothing stored the key runs again, as documented.
				b.store.failSet.Store(false)
				b.advance(2 * lockTTL)
				after := outagePost(r, "pay-247")
				if tc.replayed {
					if after.Header().Get(IdempotencyReplayedHeader) != "true" || calls.Load() != 1 {
						t.Fatalf("after TTL = (%d, replayed=%q, calls=%d), want a replay",
							after.Code, after.Header().Get(IdempotencyReplayedHeader), calls.Load())
					}
					return
				}
				if after.Code != http.StatusCreated || after.Header().Get(IdempotencyReplayedHeader) != "" || calls.Load() != 2 {
					t.Fatalf("after TTL = (%d, replayed=%q, calls=%d), want a fresh 201",
						after.Code, after.Header().Get(IdempotencyReplayedHeader), calls.Load())
				}
			})
		})
	}
}

// After the renewer gives up it keeps renewing, so a handler that ignores the
// cancellation (a provider call without a context) still holds the key once
// the store is back. The renewer used to stop for good, the lock expired a
// sixth of the TTL later, and a retry ran the handler alongside the first
// (review of #279).
func TestIdempotencyLockOutlivesTheGiveUpWhileTheHandlerRuns(t *testing.T) {
	eachIdempotencyOutageBackend(t, true, func(t *testing.T, b *outageBackend) {
		cancelled := make(chan struct{})
		var calls atomic.Int32
		r := outageRouter(b, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				b.down()
				<-r.Context().Done()
				b.up()
				close(cancelled)
				time.Sleep(600 * time.Millisecond)
			}
			w.WriteHeader(http.StatusCreated)
		})

		done := make(chan struct{})
		go func() { defer close(done); outagePost(r, "ignores-ctx") }()
		waitClosed(t, cancelled, "the renewer to give up")
		time.Sleep(400 * time.Millisecond) // past the lock's first expiry
		retry := outagePost(r, "ignores-ctx")
		<-done
		if retry.Code != http.StatusConflict || calls.Load() != 1 {
			t.Fatalf("retry while the first still ran = (%d, calls=%d), want (409, 1)", retry.Code, calls.Load())
		}
	})
}

// The renewer, which now runs on after giving up, still ends with the request.
func TestIdempotencyRenewerStopsWithTheHandler(t *testing.T) {
	mr := miniredis.RunT(t)
	addr := mr.Addr()
	pool := &redis.Pool{Dial: func() (redis.Conn, error) { return redis.Dial("tcp", addr) }}
	t.Cleanup(func() { _ = pool.Close() })
	store := &cache.RedisCache{Conn: pool, Prefix: "leak:"}

	r := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
		mr.FlushAll()
		<-r.Context().Done()
		w.WriteHeader(http.StatusCreated)
	}, WithIdempotencyLockTTL(time.Second), WithIdempotencyConcurrentWait(0))
	r.ServeHTTP(httptest.NewRecorder(), authPost("/orders", `{}`, "warm", "alice"))
	time.Sleep(100 * time.Millisecond)
	before := runtime.NumGoroutine()

	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.ServeHTTP(httptest.NewRecorder(), authPost("/orders", `{}`, fmt.Sprintf("leak-%d", i), "alice"))
		}()
	}
	wg.Wait()
	time.Sleep(200 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("goroutines grew from %d to %d", before, after)
	}
}

// A cancelled handler's response is stored only if the handler wrote an
// explicit 2xx itself. A client that disconnected used to leave an empty 200
// (status 0 read as 200) or a 4xx stored for 24h, replayed to every retry
// although nothing was done (review of #279). A handler that wrote nothing
// may still have committed, ignoring the cancellation, so its lock is kept
// until it expires and a quick retry gets 409; releasing it let the retry run
// the side effect again (round 2 of that review). A handler that wrote an
// error has said it did not finish, and the key is free again as after a 5xx.
func TestIdempotencyCancelledHandlerStoresOnlyAWritten2xx(t *testing.T) {
	for _, tc := range []struct {
		name   string
		finish func(w http.ResponseWriter)
		// kept: the lock outlives the request and a quick retry gets 409.
		kept bool
	}{
		{"wrote nothing", func(http.ResponseWriter) {}, true},
		{"wrote a client error", func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadRequest) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachIdempotencyOutageBackend(t, false, func(t *testing.T, b *outageBackend) {
				var calls atomic.Int32
				ctx1, cancel1 := context.WithCancel(context.Background())
				defer cancel1()
				r := outageRouter(b, func(w http.ResponseWriter, r *http.Request) {
					if calls.Add(1) == 1 {
						cancel1() // the client disconnects
						<-r.Context().Done()
						tc.finish(w)
						return
					}
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"done":true}`))
				})

				req := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(`{"amount":100}`)).WithContext(ctx1)
				req.Header.Set(IdempotencyKeyHeader, "gone")
				r.ServeHTTP(httptest.NewRecorder(), req)

				retry := outagePost(r, "gone")
				if retry.Header().Get(IdempotencyReplayedHeader) != "" {
					t.Fatalf("retry = (%d, %q) replayed a response the handler never gave", retry.Code, retry.Body.String())
				}
				if tc.kept {
					if retry.Code != http.StatusConflict || calls.Load() != 1 {
						t.Fatalf("quick retry = (%d, %q, calls=%d), want 409 and 1 call", retry.Code, retry.Body.String(), calls.Load())
					}
					b.advance(2 * time.Second)
					retry = outagePost(r, "gone")
				}
				if retry.Code != http.StatusCreated || retry.Header().Get(IdempotencyReplayedHeader) != "" || calls.Load() != 2 {
					t.Fatalf("retry = (%d, %q, replayed=%q, calls=%d), want a fresh 201",
						retry.Code, retry.Body.String(), retry.Header().Get(IdempotencyReplayedHeader), calls.Load())
				}
			})
		})
	}
}

// The store is usually still down right after the renewer gives up, so the
// first renewal after that fails too. The renewer must keep trying and renew
// once the store is back before the lock expires, so a retry while the
// handler runs on gets 409 (round 2 of the review of #279). Stopping at that
// first failure passed every other test.
func TestIdempotencyRenewalResumesAfterAFailedAttemptPastTheGiveUp(t *testing.T) {
	eachIdempotencyOutageBackend(t, true, func(t *testing.T, b *outageBackend) {
		upAt := make(chan struct{})
		var calls atomic.Int32
		r := chi.NewRouter()
		r.Use(Idempotency(b.store,
			WithIdempotencyLocker(b.locker),
			WithIdempotencyCaller(func(*http.Request) string { return "alice" }),
			WithIdempotencyLockTTL(3*time.Second),
			WithIdempotencyConcurrentWait(0)))
		r.Post("/orders", func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) > 1 {
				w.WriteHeader(http.StatusCreated)
				return
			}
			b.down()
			<-r.Context().Done()               // the renewer gives up at about 2.5s
			time.Sleep(150 * time.Millisecond) // the first attempt after it fails
			b.up()                             // back before the lock expires at 3s
			close(upAt)
			time.Sleep(1500 * time.Millisecond) // runs on, ignoring the cancellation
			w.WriteHeader(http.StatusCreated)
		})

		done := make(chan struct{})
		go func() { defer close(done); outagePost(r, "resumes") }()
		waitClosed(t, upAt, "the store to come back")
		time.Sleep(time.Second) // past the lock's original expiry
		retry := outagePost(r, "resumes")
		<-done
		if retry.Code != http.StatusConflict || calls.Load() != 1 {
			t.Fatalf("retry while the first ran on = (%d, calls=%d), want (409, 1)", retry.Code, calls.Load())
		}
	})
}

// Halving the time left must not give an attempt too short to answer in.
func TestIdempotencyRenewAttemptTimeout(t *testing.T) {
	for _, tc := range []struct{ remaining, want time.Duration }{
		{20 * time.Second, idempotencySaveTimeout},
		{time.Second, 500 * time.Millisecond},
		{80 * time.Millisecond, 50 * time.Millisecond},
		{30 * time.Millisecond, 30 * time.Millisecond},
	} {
		if got := renewAttemptTimeout(tc.remaining); got != tc.want {
			t.Errorf("renewAttemptTimeout(%v) = %v, want %v", tc.remaining, got, tc.want)
		}
	}
}

// A lock TTL too small to renew (2ns gave a renewal interval of 0, and the
// renewer never started) is raised to the 1s minimum (#247).
func TestIdempotencyLockTTLHasAMinimum(t *testing.T) {
	for _, tc := range []struct{ in, want time.Duration }{
		{-time.Second, defaultIdempotencyLockTTL},
		{0, defaultIdempotencyLockTTL},
		{2, time.Second},
		{time.Millisecond, time.Second},
		{999 * time.Millisecond, time.Second},
		{time.Second, time.Second},
		{time.Second + 1, time.Second + 1},
	} {
		cfg := &idempotencyConfig{lockTTL: defaultIdempotencyLockTTL}
		WithIdempotencyLockTTL(tc.in)(cfg)
		if cfg.lockTTL != tc.want {
			t.Errorf("WithIdempotencyLockTTL(%v) = %v, want %v", tc.in, cfg.lockTTL, tc.want)
		}
	}

	eachIdempotencyStore(t, func(t *testing.T, store cache.Cache) {
		entered := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		r := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				close(entered)
				<-release
			}
			w.WriteHeader(http.StatusCreated)
		}, WithIdempotencyLockTTL(2), WithIdempotencyConcurrentWait(0))

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.ServeHTTP(httptest.NewRecorder(), authPost("/orders", `{}`, "tiny-ttl", "alice"))
		}()
		<-entered
		time.Sleep(50 * time.Millisecond)

		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, authPost("/orders", `{}`, "tiny-ttl", "alice"))
		close(release)
		<-done
		if rec.Code != http.StatusConflict || calls.Load() != 1 {
			t.Fatalf("duplicate while the first runs = (%d, calls=%d), want (409, 1)", rec.Code, calls.Load())
		}
	})
}

// hangFirstExtend is a redis connection on which the first lock renewal never
// answers, as on a link that drops a reply.
type hangFirstExtend struct {
	redis.Conn
	hung *atomic.Bool
}

func (c *hangFirstExtend) DoContext(ctx context.Context, cmd string, args ...any) (any, error) {
	if cmd == "EVAL" && len(args) > 0 {
		if script, ok := args[0].(string); ok && strings.Contains(script, "PEXPIRE") && c.hung.CompareAndSwap(false, true) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
	}
	return c.Conn.(redis.ConnWithContext).DoContext(ctx, cmd, args...)
}

func (c *hangFirstExtend) ReceiveContext(ctx context.Context) (any, error) {
	return c.Conn.(redis.ConnWithContext).ReceiveContext(ctx)
}

// One renewal attempt that hangs must leave time for another. Each attempt
// was given all the time left before the renewer gives up, so a single hung
// call used it up and the handler was cancelled with a healthy store (#247).
func TestIdempotencyRenewalSurvivesOneHungAttempt(t *testing.T) {
	mr := miniredis.RunT(t)
	var hung atomic.Bool
	pool := &redis.Pool{Dial: func() (redis.Conn, error) {
		c, err := redis.Dial("tcp", mr.Addr())
		if err != nil {
			return nil, err
		}
		return &hangFirstExtend{Conn: c, hung: &hung}, nil
	}}
	t.Cleanup(func() { _ = pool.Close() })
	store := &cache.RedisCache{Conn: pool, Prefix: "hung:"}

	// TTL 2s: the first renewal is due at 667ms with 1s left before the
	// renewer gives up at 1667ms. A hung attempt given all of it times out
	// exactly then; given half, it times out at 1167ms and the retry succeeds.
	r := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(1800 * time.Millisecond):
		case <-r.Context().Done():
			t.Errorf("handler cancelled after one hung renewal: %v", context.Cause(r.Context()))
		}
		w.WriteHeader(http.StatusCreated)
	}, WithIdempotencyLockTTL(2*time.Second))

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, authPost("/orders", `{}`, "hung-1", "alice"))
	if !hung.Load() {
		t.Fatal("no renewal attempt hung; the test did not exercise the retry")
	}
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}
}

// Regression tests for PR #203 security and reliability review:
//   - Empty caller (no authz.Actor and no WithIdempotencyCaller) must fail closed
//     with 400 rather than sharing an "anon" scope across cookie-session users.
//   - Transient 4xx (401, 403, 408, 409, 429) must NOT be cached.
//   - Set-Cookie must NOT be replayed on cached responses.
//   - Oversized responses must NOT allow the handler to execute twice on retry.
func TestIdempotencySecurityAndReliabilityRegressions(t *testing.T) {
	mr := miniredis.RunT(t)
	addr := mr.Addr()
	pool := &redis.Pool{
		Dial: func() (redis.Conn, error) { return redis.Dial("tcp", addr) },
	}
	t.Cleanup(func() { _ = pool.Close() })
	store := &cache.RedisCache{Conn: pool, Prefix: "reg:"}

	// 1. Cookie-authenticated users without auth context or WithIdempotencyCaller
	// must NOT share an "anon" scope (must fail closed with 400).
	var anonCalls atomic.Int32
	rNoCaller := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
		anonCalls.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"secret":"alice-data"}`))
	})
	reqCookie := httptest.NewRequest(http.MethodPost, "/orders", nil)
	reqCookie.Header.Set("Cookie", "session=alice-cookie")
	reqCookie.Header.Set(IdempotencyKeyHeader, "export-1")
	recCookie := httptest.NewRecorder()
	rNoCaller.ServeHTTP(recCookie, reqCookie)
	if recCookie.Code != http.StatusBadRequest || anonCalls.Load() != 0 {
		t.Fatalf("empty caller = (%d, calls=%d), want (400, 0) instead of shared anon scope", recCookie.Code, anonCalls.Load())
	}

	// 2. Transient 4xx (429, 401, 403, 408, 409) must NOT be cached.
	for _, status := range []int{401, 403, 408, 409, 429} {
		var tries atomic.Int32
		r4xx := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
			if tries.Add(1) == 1 {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":"transient"}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}, WithIdempotencyCaller(func(*http.Request) string { return "user-1" }))

		key := fmt.Sprintf("transient-%d", status)
		req1 := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(`{}`))
		req1.Header.Set(IdempotencyKeyHeader, key)
		rec1 := httptest.NewRecorder()
		r4xx.ServeHTTP(rec1, req1)

		req2 := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(`{}`))
		req2.Header.Set(IdempotencyKeyHeader, key)
		rec2 := httptest.NewRecorder()
		r4xx.ServeHTTP(rec2, req2)

		if rec2.Code != http.StatusCreated || tries.Load() != 2 {
			t.Errorf("status %d was cached: retry got (%d, tries=%d), want (201, 2)", status, rec2.Code, tries.Load())
		}
	}

	// 3. Set-Cookie must NOT be replayed on cached responses.
	rCookie := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "fresh-token"})
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}, WithIdempotencyCaller(func(*http.Request) string { return "user-cookie" }))

	reqC1 := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(`{}`))
	reqC1.Header.Set(IdempotencyKeyHeader, "cookie-key")
	recC1 := httptest.NewRecorder()
	rCookie.ServeHTTP(recC1, reqC1)
	if len(recC1.Header().Values("Set-Cookie")) != 1 {
		t.Fatalf("first response missing Set-Cookie")
	}

	reqC2 := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(`{}`))
	reqC2.Header.Set(IdempotencyKeyHeader, "cookie-key")
	recC2 := httptest.NewRecorder()
	rCookie.ServeHTTP(recC2, reqC2)
	if len(recC2.Header().Values("Set-Cookie")) != 0 {
		t.Fatalf("replayed response leaked Set-Cookie: %v", recC2.Header().Values("Set-Cookie"))
	}

	// 4. Deterministic 4xx (400, 404, 422) ARE cached and replayed.
	for _, status := range []int{400, 404, 422} {
		var tries atomic.Int32
		rDet := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
			tries.Add(1)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"deterministic"}`))
		}, WithIdempotencyCaller(func(*http.Request) string { return "user-det" }))

		key := fmt.Sprintf("det-%d", status)
		rDet.ServeHTTP(httptest.NewRecorder(), authPost("/orders", `{}`, key, ""))
		rec2 := httptest.NewRecorder()
		rDet.ServeHTTP(rec2, authPost("/orders", `{}`, key, ""))
		if rec2.Code != status || rec2.Header().Get(IdempotencyReplayedHeader) != "true" || tries.Load() != 1 {
			t.Errorf("deterministic %d not replayed: code=%d replayed=%q tries=%d",
				status, rec2.Code, rec2.Header().Get(IdempotencyReplayedHeader), tries.Load())
		}
	}

	// 5. If store.Set fails right after a cacheable handler finishes, the lock
	// is retained until LockTTL expires so an immediate retry returns 409 rather
	// than executing the side effect a second time.
	failStore := &failingSetCache{RedisCache: store}
	var payCalls atomic.Int32
	rFailSave := newIdempotencyRouter(failStore, func(w http.ResponseWriter, r *http.Request) {
		payCalls.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"charged":true}`))
	}, WithIdempotencyConcurrentWait(0), WithIdempotencyLockTTL(time.Second))

	recP1 := httptest.NewRecorder()
	rFailSave.ServeHTTP(recP1, authPost("/orders", `{"charge":100}`, "pay-1", "alice"))
	if recP1.Code != http.StatusCreated {
		t.Fatalf("first payment status = %d, want 201", recP1.Code)
	}
	recP2 := httptest.NewRecorder()
	rFailSave.ServeHTTP(recP2, authPost("/orders", `{"charge":100}`, "pay-1", "alice"))
	if recP2.Code != http.StatusConflict || payCalls.Load() != 1 {
		t.Fatalf("retry after failed save = (%d, calls=%d), want (409, 1)", recP2.Code, payCalls.Load())
	}
}

type failingSetCache struct {
	*cache.RedisCache
}

func (f *failingSetCache) Set(context.Context, string, any, ...int) error {
	return errors.New("simulated cache write failure")
}

// Session-based tjo apps (using app.HTTP.Session / scs.SessionManager with
// session.KeyUserID = "userID") replay per signed-in user, isolate User A from
// User B even with the same Idempotency-Key, and fail closed with 400 when
// logged out.
func TestIdempotencySessionCallerScopesCookieUsersAndRejectsLoggedOut(t *testing.T) {
	mr := miniredis.RunT(t)
	addr := mr.Addr()
	pool := &redis.Pool{
		Dial: func() (redis.Conn, error) { return redis.Dial("tcp", addr) },
	}
	t.Cleanup(func() { _ = pool.Close() })
	store := &cache.RedisCache{Conn: pool, Prefix: "sess:"}

	sm := scs.New()
	var calls atomic.Int32

	r := chi.NewRouter()
	r.Use(sm.LoadAndSave)
	r.Post("/login/{id}", func(w http.ResponseWriter, r *http.Request) {
		var uid int
		_, _ = fmt.Sscanf(chi.URLParam(r, "id"), "%d", &uid)
		sm.Put(r.Context(), session.KeyUserID, uid)
		w.WriteHeader(http.StatusOK)
	})
	r.Group(func(r chi.Router) {
		r.Use(Idempotency(store, WithIdempotencySession(sm)))
		r.Post("/api/orders", func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			uid := sm.GetInt(r.Context(), session.KeyUserID)
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"user":%d,"call":%d}`, uid, n)
		})
	})

	login := func(id int) *http.Cookie {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/login/%d", id), nil))
		cookies := rec.Result().Cookies()
		if len(cookies) == 0 {
			t.Fatalf("login %d produced no session cookie", id)
		}
		return cookies[0]
	}

	cookieA := login(101)
	cookieB := login(202)

	post := func(c *http.Cookie, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader(`{"sku":"A"}`))
		req.Header.Set(IdempotencyKeyHeader, key)
		if c != nil {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// Logged-out visitor gets 400 and never executes handler.
	if rec := post(nil, "same-key"); rec.Code != http.StatusBadRequest {
		t.Fatalf("logged-out POST status = %d, want 400", rec.Code)
	}

	// User A first POST runs once; repeat replays User A's response.
	recA1 := post(cookieA, "same-key")
	if recA1.Code != http.StatusCreated || recA1.Body.String() != `{"user":101,"call":1}` {
		t.Fatalf("A1 = (%d, %q)", recA1.Code, recA1.Body.String())
	}
	recA2 := post(cookieA, "same-key")
	if recA2.Code != http.StatusCreated || recA2.Header().Get(IdempotencyReplayedHeader) != "true" || recA2.Body.String() != `{"user":101,"call":1}` {
		t.Fatalf("A2 = (%d, replayed=%q, %q)", recA2.Code, recA2.Header().Get(IdempotencyReplayedHeader), recA2.Body.String())
	}

	// User B sending the exact same key does NOT receive User A's response.
	recB1 := post(cookieB, "same-key")
	if recB1.Code != http.StatusCreated || recB1.Header().Get(IdempotencyReplayedHeader) != "" || recB1.Body.String() != `{"user":202,"call":2}` {
		t.Fatalf("B1 = (%d, replayed=%q, %q), want fresh response for user 202",
			recB1.Code, recB1.Header().Get(IdempotencyReplayedHeader), recB1.Body.String())
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("total handler calls = %d, want 2", got)
	}
}

type nonLockingCache struct{}

func (nonLockingCache) Has(context.Context, string) (bool, error)      { return false, nil }
func (nonLockingCache) Get(context.Context, string) (any, error)       { return nil, cache.ErrNotFound }
func (nonLockingCache) Set(context.Context, string, any, ...int) error { return nil }
func (nonLockingCache) Forget(context.Context, string) error           { return nil }
func (nonLockingCache) EmptyByMatch(context.Context, string) error     { return nil }
func (nonLockingCache) Flush(context.Context) error                    { return nil }

// slowRecheck delays the second read of the store: the double-check the
// middleware makes after taking the lock, as a slow store does under load.
type slowRecheck struct {
	*cache.SQLCache
	gets  atomic.Int32
	delay time.Duration
}

func (s *slowRecheck) Get(ctx context.Context, key string) (any, error) {
	if s.gets.Add(1) == 2 {
		time.Sleep(s.delay)
	}
	return s.SQLCache.Get(ctx, key)
}

// The lock's lifetime counts from when it was taken, not from when the
// handler starts. A slow read in between used to leave the renewer believing
// the lock had a full TTL left, so its first renewal came after the lock had
// expired and the handler was cancelled (a flaky test under CI load).
func TestIdempotencyRenewsFromWhenTheLockWasTaken(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "idemp.db")+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	sc := cache.NewSQLCache(db, cache.DialectSQLite, "idemp:")
	if err := sc.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The lock lives 3.6s and renewals come every 1.2s. The read after the
	// lock is taken costs 2.5s, so a renewal timed from after that read
	// (2.5 + 1.2 = 3.7s) comes after the lock expired. Timed from when the
	// lock was taken, the first renewal is due at once and has until 3.0s
	// (the renewer gives up a sixth of the TTL early): 500ms of slack. With
	// a 300ms TTL that slack was 30ms, which a loaded CI runner exceeded
	// (#232). A stall only makes the old timing's renewal later, so the
	// detection side needs no slack. The handler runs to 4.0s, past 3.7s,
	// so the old timing would cancel it.
	store := &slowRecheck{SQLCache: sc, delay: 2500 * time.Millisecond}

	r := newIdempotencyRouter(store, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(1500 * time.Millisecond):
		case <-r.Context().Done():
			t.Errorf("handler cancelled: %v", context.Cause(r.Context()))
		}
		w.WriteHeader(http.StatusCreated)
	}, WithIdempotencyLockTTL(3600*time.Millisecond), WithIdempotencyConcurrentWait(0))

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, authPost("/orders", `{}`, "slow-recheck", "alice"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}
}
