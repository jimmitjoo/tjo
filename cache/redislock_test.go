package cache

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gomodule/redigo/redis"
)

// cutConn is a Redis connection on which the next SET can be applied and
// then answered with the error cut returns, as when the caller's context ends
// after Redis took the command. It counts the EVALs it sends.
type cutConn struct {
	redis.Conn
	addr  string
	cut   *atomic.Pointer[func() error]
	evals *atomic.Int32
	// giveUp, when set, runs before the next SET. If the SET's context has
	// ended by then, the connection answers with its error at once and the
	// SET reaches Redis later, on its own, and landed closes.
	giveUp *atomic.Pointer[func()]
	landed chan struct{}
}

func (c *cutConn) DoContext(ctx context.Context, cmd string, args ...any) (any, error) {
	if strings.EqualFold(cmd, "EVAL") {
		c.evals.Add(1)
	}
	if strings.EqualFold(cmd, "SET") {
		if giveUp := c.giveUp.Swap(nil); giveUp != nil {
			(*giveUp)()
			if ctx.Err() != nil {
				go func() {
					defer close(c.landed)
					time.Sleep(50 * time.Millisecond)
					if late, err := redis.Dial("tcp", c.addr); err == nil {
						_, _ = late.Do(cmd, args...)
						_ = late.Close()
					}
				}()
				return nil, ctx.Err()
			}
		}
	}
	reply, err := c.Conn.(redis.ConnWithContext).DoContext(ctx, cmd, args...)
	if strings.EqualFold(cmd, "SET") && err == nil {
		if cut := c.cut.Swap(nil); cut != nil {
			return nil, (*cut)()
		}
	}
	return reply, err
}

func (c *cutConn) ReceiveContext(ctx context.Context) (any, error) {
	return c.Conn.(redis.ConnWithContext).ReceiveContext(ctx)
}

// cutRedisHooks are what a test can do to cutRedisCache's connections.
type cutRedisHooks struct {
	giveUp atomic.Pointer[func()]
	landed chan struct{}
}

func cutRedisCache(t *testing.T) (*RedisCache, *miniredis.Miniredis, *atomic.Pointer[func() error], *atomic.Int32) {
	c, mr, cut, evals, _ := cutRedisCacheWithHooks(t)
	return c, mr, cut, evals
}

func cutRedisCacheWithHooks(t *testing.T) (*RedisCache, *miniredis.Miniredis, *atomic.Pointer[func() error], *atomic.Int32, *cutRedisHooks) {
	t.Helper()
	mr := miniredis.RunT(t)
	cut := &atomic.Pointer[func() error]{}
	evals := &atomic.Int32{}
	hooks := &cutRedisHooks{landed: make(chan struct{})}
	pool := &redis.Pool{Dial: func() (redis.Conn, error) {
		conn, err := redis.Dial("tcp", mr.Addr())
		if err != nil {
			return nil, err
		}
		return &cutConn{Conn: conn, addr: mr.Addr(), cut: cut, evals: evals, giveUp: &hooks.giveUp, landed: hooks.landed}, nil
	}}
	t.Cleanup(func() { _ = pool.Close() })
	return &RedisCache{Conn: pool, Prefix: "cut:"}, mr, cut, evals, hooks
}

// endCallerContext returns a context for Lock and a cut that ends it, by
// cancelling it or by waiting out its deadline, and answers with its error.
func endCallerContext(t *testing.T, how error) (context.Context, func() error) {
	t.Helper()
	if errors.Is(how, context.DeadlineExceeded) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		t.Cleanup(cancel)
		return ctx, func() error { <-ctx.Done(); return ctx.Err() }
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return ctx, func() error { cancel(); return ctx.Err() }
}

// The caller's context ends after Redis took the SET NX: Lock returns the
// error and deletes the key if it holds our token, on a context of its own.
// Left alone, the key was a lock nobody held a token for, until its TTL: an
// idempotency request that lost its lock could then not take the key back
// and stored nothing (#616).
func TestRedisLockCutOffByTheContextLeavesNoKey(t *testing.T) {
	for _, cutErr := range []error{context.DeadlineExceeded, context.Canceled} {
		t.Run(cutErr.Error(), func(t *testing.T) {
			c, mr, cut, _ := cutRedisCache(t)
			ctx, end := endCallerContext(t, cutErr)
			cut.Store(&end)

			if _, err := c.Lock(ctx, "k", time.Minute); !errors.Is(err, cutErr) {
				t.Fatalf("Lock = %v, want %v", err, cutErr)
			}
			if mr.Exists("cut:lock:k") {
				v, _ := mr.Get("cut:lock:k")
				t.Errorf("lock key left behind with token %q, want none", v)
			}
			if _, err := c.Lock(context.Background(), "k", time.Minute); err != nil {
				t.Errorf("the next Lock = %v, want the lock", err)
			}
		})
	}
}

// The caller's context ends while the SET NX is on its way. A connection told
// to give up answers at once, but the SET can still reach Redis after that:
// then a clean-up sent straight after found no key, and the key came after
// it. So Lock does not hand the SET the caller's context: it waits for the
// answer and gives the lock back (#616).
func TestRedisLockSetTheCallerGaveUpOnLeavesNoKey(t *testing.T) {
	for _, how := range []error{context.DeadlineExceeded, context.Canceled} {
		t.Run(how.Error(), func(t *testing.T) {
			c, mr, _, _, hooks := cutRedisCacheWithHooks(t)
			ctx, end := endCallerContext(t, how)
			giveUp := func() { _ = end() }
			hooks.giveUp.Store(&giveUp)

			if _, err := c.Lock(ctx, "k", time.Minute); !errors.Is(err, how) {
				t.Fatalf("Lock = %v, want %v", err, how)
			}
			select {
			case <-hooks.landed:
			case <-time.After(200 * time.Millisecond):
			}
			if mr.Exists("cut:lock:k") {
				v, _ := mr.Get("cut:lock:k")
				t.Errorf("lock key left behind with token %q, want none", v)
			}
		})
	}
}

// The clean-up deletes only our own token: a key another caller holds stays.
func TestRedisLockCleanUpLeavesAnotherHoldersKey(t *testing.T) {
	c, mr, cut, _ := cutRedisCache(t)
	if err := mr.Set("cut:lock:k", "other"); err != nil {
		t.Fatal(err)
	}
	ctx, end := endCallerContext(t, context.Canceled)
	cut.Store(&end)

	// SET NX finds the key taken and its answer is lost: Lock cannot tell,
	// cleans up, and the clean-up finds another token.
	if _, err := c.Lock(ctx, "k", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("Lock = %v, want %v", err, context.Canceled)
	}
	if v, _ := mr.Get("cut:lock:k"); v != "other" {
		t.Errorf("lock key = %q, want the other holder's %q", v, "other")
	}
}

// Redis that answers with an error has not taken the command, so there is
// nothing to clean up, and an outage costs no second round trip.
func TestRedisLockErrorReplyNeedsNoCleanUp(t *testing.T) {
	c, mr, _, evals := cutRedisCache(t)
	mr.SetError("LOADING simulated outage")

	if _, err := c.Lock(context.Background(), "k", time.Minute); err == nil {
		t.Fatal("Lock succeeded during the outage")
	}
	if got := evals.Load(); got != 0 {
		t.Errorf("EVALs sent = %d, want 0", got)
	}
}

// A lock write outlives the caller's context by lockCleanupTimeout, and no
// longer: a store that does not answer by then is given up on.
func TestLockWriteContextEndsAfterTheCaller(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	wctx, stop := lockWriteContext(ctx)
	defer stop()

	cancel()
	start := time.Now()
	select {
	case <-wctx.Done():
		t.Fatalf("the write's context ended with the caller's, want %v later", lockCleanupTimeout)
	case <-time.After(lockCleanupTimeout / 2):
	}
	select {
	case <-wctx.Done():
	case <-time.After(lockCleanupTimeout):
		t.Fatal("the write's context did not end after the extra time")
	}
	if got := time.Since(start); got < lockCleanupTimeout {
		t.Errorf("the write's context ended after %v, want %v", got, lockCleanupTimeout)
	}

	wctx2, stop2 := lockWriteContext(context.Background())
	stop2()
	if wctx2.Err() == nil {
		t.Error("stop did not end the write's context")
	}
}
