package api

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/cache"
)

type outageDriverConnector struct {
	drv  driver.Driver
	dsn  string
	down *atomic.Bool
}

func (c outageDriverConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &outageDriverConn{Conn: conn, down: c.down}, nil
}

func (c outageDriverConnector) Driver() driver.Driver { return c.drv }

type outageDriverConn struct {
	driver.Conn
	down *atomic.Bool
}

var errSimulatedOutage = errors.New("store unavailable")

func (c *outageDriverConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.down.Load() {
		return nil, errSimulatedOutage
	}
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

func (c *outageDriverConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.down.Load() {
		return nil, errSimulatedOutage
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

// faultSQLStore wraps a real SQLCache (using SQLite + SetClock(time.Now) so
// testing/synctest advances expiry deterministically with zero wall-clock
// sleeps) with transport-level outage injection (so Get, Set, Lock, Extend,
// and Release all see the outage), lock eviction, and ambiguous Lock timeouts
// where the lock actually succeeded on the server (#284).
type faultSQLStore struct {
	*cache.SQLCache
	db   *sql.DB
	side *sql.DB
	down atomic.Bool

	mu               sync.Mutex
	failNextLockOnce bool // take the lock in SQLite, then return context.DeadlineExceeded
	lockCalls        int
	onLockAcquired   func(lockCalls int)
	beforeLockReturn func(ctx context.Context, lockCalls int) error
}

func newSynctestIdempStore(t *testing.T) *faultSQLStore {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "idemp284.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	side, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	side.SetMaxOpenConns(1)

	s := &faultSQLStore{side: side}
	db := sql.OpenDB(outageDriverConnector{drv: side.Driver(), dsn: dsn, down: &s.down})
	db.SetMaxOpenConns(1)
	s.db = db

	c := cache.NewSQLCache(db, cache.DialectSQLite, "idemp284:")
	c.SetClock(time.Now)
	if err := c.Migrate(context.Background()); err != nil {
		_ = db.Close()
		_ = side.Close()
		t.Fatal(err)
	}
	s.SQLCache = c
	return s
}

func (s *faultSQLStore) close() {
	_ = s.db.Close()
	_ = s.side.Close()
}

func (s *faultSQLStore) setDown(v bool) { s.down.Store(v) }

func (s *faultSQLStore) evictLocks(t *testing.T) {
	t.Helper()
	if _, err := s.side.Exec(`DELETE FROM tjo_cache_locks`); err != nil {
		t.Fatalf("evictLocks: %v", err)
	}
}

func (s *faultSQLStore) lockCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := s.side.QueryRow(`SELECT COUNT(*) FROM tjo_cache_locks`).Scan(&n); err != nil {
		t.Fatalf("lockCount: %v", err)
	}
	return n
}

func (s *faultSQLStore) Lock(ctx context.Context, key string, ttl time.Duration) (*cache.Lock, error) {
	s.mu.Lock()
	ambiguous := s.failNextLockOnce
	if ambiguous {
		s.failNextLockOnce = false
	}
	s.mu.Unlock()

	lk, err := s.SQLCache.Lock(ctx, key, ttl)
	if err != nil {
		return nil, err
	}
	if ambiguous {
		// Simulate SET NX succeeding on the server while the reply times out,
		// leaving an orphaned lock held until ttl expires.
		return nil, context.DeadlineExceeded
	}

	s.mu.Lock()
	s.lockCalls++
	n := s.lockCalls
	cb := s.onLockAcquired
	hook := s.beforeLockReturn
	s.mu.Unlock()
	if hook != nil {
		if hookErr := hook(ctx, n); hookErr != nil {
			// Simulate the server having committed the lock before the client
			// observed ctx cancellation/error while reading the reply.
			return nil, hookErr
		}
	}
	if cb != nil {
		cb(n)
	}
	return lk, nil
}

func newTestIdempRouter(s *faultSQLStore, handler http.HandlerFunc) *chi.Mux {
	r := chi.NewRouter()
	r.Use(Idempotency(s,
		WithIdempotencyLocker(s),
		WithIdempotencyCaller(func(*http.Request) string { return "alice" }),
		WithIdempotencyLockTTL(3*time.Second),
		WithIdempotencyConcurrentWait(0),
	))
	r.Post("/orders", handler)
	return r
}

func postIdemp(r http.Handler, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(`{"amount":100}`))
	req.Header.Set(IdempotencyKeyHeader, key)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// Regression (#284): evicting the lock while a cancellation-ignoring handler
// runs must cause the renewer to take the key back once free so a retry before
// the handler returns gets 409, and when the handler finishes, the response is
// stored and the re-acquired lock is released cleanly.
func TestIdempotencyEvictWhileHandlerRunsReacquiresAndBlocksRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSynctestIdempStore(t)
		defer s.close()

		reacquired := make(chan struct{})
		s.onLockAcquired = func(n int) {
			if n == 2 {
				close(reacquired)
			}
		}

		entered := make(chan struct{})
		cancelled := make(chan struct{})
		releaseHandler := make(chan struct{})
		var calls atomic.Int32

		r := newTestIdempRouter(s, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				close(entered)
				<-r.Context().Done()
				close(cancelled)
				// Ignore cancellation and keep working until test releases us.
				<-releaseHandler
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"order":"ok"}`))
		})

		done := make(chan *httptest.ResponseRecorder, 1)
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseHandler) }) }
		defer func() { release(); <-done }()
		go func() { done <- postIdemp(r, "evict-key") }()

		<-entered
		s.evictLocks(t)

		// Advance fake clock to the first renewal attempt (ttl/3 = 1s).
		time.Sleep(1 * time.Second)
		synctest.Wait()

		select {
		case <-cancelled:
		default:
			t.Fatal("handler context was not cancelled when lock was evicted")
		}
		select {
		case <-reacquired:
		default:
			t.Fatal("extender did not re-acquire the free lock after eviction")
		}

		// Retry before handler returns must get 409 Conflict (not a second run).
		retry := postIdemp(r, "evict-key")
		if retry.Code != http.StatusConflict || calls.Load() != 1 {
			t.Fatalf("retry while handler ran = (%d, calls=%d), want (409, 1)", retry.Code, calls.Load())
		}

		// Let the handler finish; response must be stored and the NEW lock released.
		release()
		first := <-done
		done <- first
		if first.Code != http.StatusCreated {
			t.Fatalf("first response = %d, want 201", first.Code)
		}
		if got := s.lockCount(t); got != 0 {
			t.Fatalf("remaining locks after completion = %d, want 0 (re-acquired lock leaked)", got)
		}

		replay := postIdemp(r, "evict-key")
		if replay.Code != http.StatusCreated || replay.Header().Get(IdempotencyReplayedHeader) != "true" || calls.Load() != 1 {
			t.Fatalf("replay = (%d, replayed=%q, calls=%d), want (201, true, 1)",
				replay.Code, replay.Header().Get(IdempotencyReplayedHeader), calls.Load())
		}
	})
}

// Regression (#284): when a store outage outlasts the full lock TTL, the
// original token expires. Once the store answers again while the handler is
// still running, the extender takes the key back and keeps renewing it so
// retries get 409.
func TestIdempotencyOutagePastFullTTLReacquiresOnRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSynctestIdempStore(t)
		defer s.close()

		reacquired := make(chan struct{})
		s.onLockAcquired = func(n int) {
			if n == 2 {
				close(reacquired)
			}
		}

		entered := make(chan struct{})
		releaseHandler := make(chan struct{})
		var calls atomic.Int32

		r := newTestIdempRouter(s, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				close(entered)
				<-releaseHandler
			}
			w.WriteHeader(http.StatusCreated)
		})

		done := make(chan *httptest.ResponseRecorder, 1)
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseHandler) }) }
		defer func() { s.setDown(false); release(); <-done }()
		go func() { done <- postIdemp(r, "outage-ttl") }()

		<-entered
		s.setDown(true)

		// Outlast the entire 3s lock TTL (past give-up at 2.5s and expiry at 3s).
		time.Sleep(4 * time.Second)
		synctest.Wait()

		// Store recovers; next extender tick sees ErrLockNotHeld and Locks again.
		s.setDown(false)
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()

		select {
		case <-reacquired:
		default:
			t.Fatal("extender did not re-acquire lock after store recovered past TTL")
		}

		// Advance past another full TTL (4s) to prove the re-acquired token is
		// actively renewed, not expiring after a single TTL.
		time.Sleep(4 * time.Second)
		synctest.Wait()

		retry := postIdemp(r, "outage-ttl")
		if retry.Code != http.StatusConflict || calls.Load() != 1 {
			t.Fatalf("retry after recovery + second TTL = (%d, calls=%d), want (409, 1)", retry.Code, calls.Load())
		}

		release()
		first := <-done
		done <- first
		if got := s.lockCount(t); got != 0 {
			t.Fatalf("remaining locks after completion = %d, want 0", got)
		}
	})
}

// Regression (#284, design review should-fix): if a re-acquire Lock succeeds on
// the server but its reply times out (context.DeadlineExceeded), an orphaned
// lock is left for one TTL. The extender must treat ErrLockNotAcquired as
// "maybe ours" until that TTL passes and then take the key back once the orphan
// expires.
func TestIdempotencyReacquireAfterAmbiguousLockTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSynctestIdempStore(t)
		defer s.close()

		reacquired := make(chan struct{})
		s.onLockAcquired = func(n int) {
			if n == 2 {
				close(reacquired)
			}
		}

		entered := make(chan struct{})
		releaseHandler := make(chan struct{})
		var calls atomic.Int32

		r := newTestIdempRouter(s, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				close(entered)
				<-releaseHandler
			}
			w.WriteHeader(http.StatusCreated)
		})

		done := make(chan *httptest.ResponseRecorder, 1)
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseHandler) }) }
		defer func() { release(); <-done }()
		go func() { done <- postIdemp(r, "ambiguous-lock") }()

		<-entered
		s.evictLocks(t)
		s.mu.Lock()
		s.failNextLockOnce = true
		s.mu.Unlock()

		// Trigger first renewal -> ErrLockNotHeld -> ambiguous Lock (takes lock,
		// returns DeadlineExceeded) -> subsequent retries hit ErrLockNotAcquired
		// until the 3s orphan expires -> extender takes lock cleanly.
		time.Sleep(5 * time.Second)
		synctest.Wait()

		select {
		case <-reacquired:
		default:
			t.Fatal("extender gave up on ErrLockNotAcquired from its own ambiguous Lock instead of waiting out the orphan TTL")
		}

		retry := postIdemp(r, "ambiguous-lock")
		if retry.Code != http.StatusConflict || calls.Load() != 1 {
			t.Fatalf("retry after orphan expiry + retake = (%d, calls=%d), want (409, 1)", retry.Code, calls.Load())
		}

		release()
		first := <-done
		done <- first
		if got := s.lockCount(t); got != 0 {
			t.Fatalf("remaining locks after completion = %d, want 0", got)
		}
	})
}

// Regression (#284): if another request already owns the key when the extender
// tries to take it back, the extender stops immediately without stealing the
// other holder's lock and finishAfterGiveUp does not release it or store over it.
func TestIdempotencyReacquireStopsWhenAnotherRequestHoldsKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSynctestIdempStore(t)
		defer s.close()

		entered := make(chan struct{})
		releaseHandler := make(chan struct{})
		r := newTestIdempRouter(s, func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			<-releaseHandler
			w.WriteHeader(http.StatusCreated)
		})

		done := make(chan *httptest.ResponseRecorder, 1)
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseHandler) }) }
		defer func() { release(); <-done }()
		go func() { done <- postIdemp(r, "taken-key") }()

		<-entered
		s.evictLocks(t)

		// Another request takes the exact lockKey before the extender runs.
		_, lockKey := idempotencyCacheKeys("alice", "taken-key")
		otherLock, err := s.SQLCache.Lock(context.Background(), lockKey, 30*time.Second)
		if err != nil {
			t.Fatalf("otherLock: %v", err)
		}

		// Let extender attempt Extend -> ErrLockNotHeld -> Lock -> ErrLockNotAcquired -> exit.
		time.Sleep(2 * time.Second)
		synctest.Wait()

		release()
		first := <-done
		done <- first

		// Other holder's lock must still be intact and extendable.
		if err := otherLock.Extend(context.Background(), 30*time.Second); err != nil {
			t.Fatalf("other holder's lock was disturbed: %v", err)
		}
		if err := otherLock.Release(context.Background()); err != nil {
			t.Fatalf("other holder's Release: %v", err)
		}
	})
}

// Regression (#284): if a handler panics after the extender re-acquired a new
// lock token, the panic defer must retain the NEW lock for a full TTL so an
// immediate retry gets 409.
func TestIdempotencyPanicAfterReacquireRetainsNewLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSynctestIdempStore(t)
		defer s.close()

		reacquired := make(chan struct{})
		s.onLockAcquired = func(n int) {
			if n == 2 {
				close(reacquired)
			}
		}

		entered := make(chan struct{})
		triggerPanic := make(chan struct{})
		var calls atomic.Int32

		r := newTestIdempRouter(s, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				close(entered)
				<-triggerPanic
				panic("boom after side effect")
			}
			w.WriteHeader(http.StatusCreated)
		})

		panicked := make(chan struct{})
		var panicOnce sync.Once
		firePanic := func() { panicOnce.Do(func() { close(triggerPanic) }) }
		defer func() { firePanic(); <-panicked }()
		go func() {
			defer func() {
				_ = recover()
				close(panicked)
			}()
			postIdemp(r, "panic-reacquire")
		}()

		<-entered
		s.evictLocks(t)
		time.Sleep(1 * time.Second)
		synctest.Wait()
		<-reacquired

		// Advance 2s (past most of T2's 3s TTL), then panic: defer must extend
		// T2 for a full 3s from now, so a retry 2s later still gets 409.
		time.Sleep(2 * time.Second)
		synctest.Wait()
		firePanic()
		<-panicked

		time.Sleep(2 * time.Second)
		retry := postIdemp(r, "panic-reacquire")
		if retry.Code != http.StatusConflict || calls.Load() != 1 {
			t.Fatalf("retry after panic with re-acquired lock = (%d, calls=%d), want (409, 1)", retry.Code, calls.Load())
		}
	})
}

// Regression (#284, PR #537): if the handler exits and calls stopExtender()
// while the renewer's re-acquire locker.Lock is in flight after the store has
// already committed the new lock token, cancelling Lock's context mid-flight
// orphans the new token in the store: stopExtender() returns the stale lock,
// finishAfterGiveUp fails reclaimLock against its own orphan, nothing is
// stored, and retries get 409 IDEMPOTENCY_KEY_IN_PROGRESS.
func TestIdempotencyStopExtenderDoesNotOrphanInFlightReacquireLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSynctestIdempStore(t)
		defer s.close()

		reacquireStarted := make(chan struct{})
		releaseReacquire := make(chan struct{})
		s.beforeLockReturn = func(ctx context.Context, n int) error {
			if n != 2 {
				return nil
			}
			close(reacquireStarted)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-releaseReacquire:
				return ctx.Err()
			}
		}

		entered := make(chan struct{})
		releaseHandler := make(chan struct{})
		var calls atomic.Int32
		r := newTestIdempRouter(s, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) > 1 {
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"run":"second"}`))
				return
			}
			close(entered)
			<-r.Context().Done()
			<-releaseHandler
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"run":"first"}`))
		})

		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- postIdemp(r, "stop-mid-reacquire") }()

		<-entered
		s.evictLocks(t)

		// Advance to the first renewal tick -> ErrLockNotHeld -> onLost ->
		// renewer enters Lock and writes token T2 to SQLite.
		time.Sleep(1 * time.Second)
		synctest.Wait()
		<-reacquireStarted

		// Handler returns and calls stopExtender() while Lock is still awaiting
		// the server's reply. Wait for stopExtender() to block on <-done.
		close(releaseHandler)
		synctest.Wait()

		// Now the store's reply arrives. If stopExtender() cancelled Lock's
		// context, beforeLockReturn already returned context.Canceled and
		// orphaned T2; otherwise it returns nil and stopExtender() hands T2 to
		// finishAfterGiveUp.
		close(releaseReacquire)
		first := <-done
		if first.Code != http.StatusCreated {
			t.Fatalf("first response = %d, want 201", first.Code)
		}
		if got := s.lockCount(t); got != 0 {
			t.Fatalf("remaining locks = %d, want 0 (orphaned re-acquired lock)", got)
		}

		retry := postIdemp(r, "stop-mid-reacquire")
		if retry.Code != http.StatusCreated || retry.Body.String() != `{"run":"first"}` ||
			retry.Header().Get(IdempotencyReplayedHeader) != "true" || calls.Load() != 1 {
			t.Fatalf("retry = (%d, %q, replayed=%q, calls=%d), want (201, first, true, 1)",
				retry.Code, retry.Body.String(), retry.Header().Get(IdempotencyReplayedHeader), calls.Load())
		}
	})
}
