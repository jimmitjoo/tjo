package cache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRememberSingleFlightRunsLoaderOnce(t *testing.T) {
	run := func(t *testing.T, c Cache) {
		ctx := context.Background()
		key := fmt.Sprintf("sf-%d", time.Now().UnixNano())
		_ = c.Forget(ctx, key)

		var calls atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})

		const callers = 20
		var wg sync.WaitGroup
		results := make([]string, callers)
		errs := make([]error, callers)

		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx], errs[idx] = Remember(ctx, c, key, 30*time.Second, func(context.Context) (string, error) {
					if calls.Add(1) == 1 {
						close(started)
					}
					<-release
					return "computed-value", nil
				})
			}(i)
		}

		<-started
		time.Sleep(25 * time.Millisecond)
		close(release)
		wg.Wait()

		if got := calls.Load(); got != 1 {
			t.Fatalf("loader ran %d times under %d concurrent callers, want 1", got, callers)
		}
		for i := 0; i < callers; i++ {
			if errs[i] != nil {
				t.Fatalf("caller %d err = %v", i, errs[i])
			}
			if results[i] != "computed-value" {
				t.Fatalf("caller %d got %q, want computed-value", i, results[i])
			}
		}

		// Warm hit does not invoke loader again.
		got, err := Remember(ctx, c, key, 30*time.Second, func(context.Context) (string, error) {
			calls.Add(1)
			return "should-not-run", nil
		})
		if err != nil || got != "computed-value" || calls.Load() != 1 {
			t.Fatalf("warm hit: val=%q err=%v calls=%d", got, err, calls.Load())
		}
	}

	t.Run("redis", func(t *testing.T) { run(t, &testRedisCache) })
	eachSQLCache(t, func(t *testing.T, c *SQLCache) { run(t, c) })
}

func TestRememberDoesNotCacheErrorsAndIsolatesCancellation(t *testing.T) {
	c := sqliteCache(t)
	ctx := context.Background()

	// Loader error must not be cached.
	boom := errors.New("upstream down")
	if _, err := Remember(ctx, c, "err-key", time.Minute, func(context.Context) (string, error) {
		return "", boom
	}); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	val, err := Remember(ctx, c, "err-key", time.Minute, func(context.Context) (string, error) {
		return "recovered", nil
	})
	if err != nil || val != "recovered" {
		t.Fatalf("retry after error: val=%q err=%v, want recovered", val, err)
	}

	// One caller cancelling must not abort a second caller sharing the flight.
	started := make(chan struct{})
	release := make(chan struct{})
	ctxA, cancelA := context.WithCancel(ctx)
	var (
		errA, errB error
		valB       string
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errA = Remember(ctxA, c, "cancel-key", time.Minute, func(context.Context) (string, error) {
			close(started)
			<-release
			return "ok", nil
		})
	}()
	<-started
	go func() {
		defer wg.Done()
		valB, errB = Remember(ctx, c, "cancel-key", time.Minute, func(context.Context) (string, error) {
			return "unexpected-second-load", nil
		})
	}()
	time.Sleep(20 * time.Millisecond)
	cancelA()
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	if !errors.Is(errA, context.Canceled) {
		t.Errorf("caller A err = %v, want context.Canceled", errA)
	}
	if errB != nil || valB != "ok" {
		t.Errorf("caller B got (%q, %v), want (\"ok\", nil)", valB, errB)
	}
}
