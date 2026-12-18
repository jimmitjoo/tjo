package cache

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"
)

type flightKey struct {
	cache Cache
	key   string
}

type flightCall struct {
	done chan struct{}
	val  any
	err  error
}

var (
	flightsMu sync.Mutex
	flights   = map[flightKey]*flightCall{}
)

// Remember returns the cached value for key, or computes it once with loader,
// stores it for ttl, and returns it.
//
// Concurrent callers for the same cold key on the same Cache share a single
// in-flight loader execution (single-flight). The shared loader runs under
// context.WithoutCancel so one caller cancelling does not abort other callers
// waiting on the same key, while each caller still honours its own ctx.
// Loader errors are never cached.
func Remember[T any](ctx context.Context, c Cache, key string, ttl time.Duration, loader func(context.Context) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if c == nil {
		return zero, errors.New("cache: Remember requires a non-nil Cache")
	}
	if loader == nil {
		return zero, errors.New("cache: Remember requires a non-nil loader")
	}

	if val, err := GetTyped[T](ctx, c, key); err == nil {
		return val, nil
	} else if !errors.Is(err, ErrNotFound) {
		return zero, err
	}

	fk := flightKey{cache: c, key: key}

	flightsMu.Lock()
	if call, ok := flights[fk]; ok {
		flightsMu.Unlock()
		return waitFlight[T](ctx, call)
	}

	call := &flightCall{done: make(chan struct{})}
	flights[fk] = call
	flightsMu.Unlock()

	go func() {
		defer func() {
			flightsMu.Lock()
			delete(flights, fk)
			flightsMu.Unlock()
			close(call.done)
		}()

		loadCtx := context.WithoutCancel(ctx)
		// Re-check cache in case a previous flight just populated it between
		// our initial Get and acquiring the flight slot.
		if val, err := GetTyped[T](loadCtx, c, key); err == nil {
			call.val = val
			return
		}

		val, err := loader(loadCtx)
		if err != nil {
			call.err = err
			return
		}

		if ttl > 0 {
			secs := int(math.Ceil(ttl.Seconds()))
			if secs < 1 {
				secs = 1
			}
			if setErr := c.Set(loadCtx, key, val, secs); setErr != nil {
				call.err = setErr
				return
			}
		} else {
			if setErr := c.Set(loadCtx, key, val); setErr != nil {
				call.err = setErr
				return
			}
		}
		call.val = val
	}()

	return waitFlight[T](ctx, call)
}

func waitFlight[T any](ctx context.Context, call *flightCall) (T, error) {
	var zero T
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case <-call.done:
		if call.err != nil {
			return zero, call.err
		}
		typed, ok := call.val.(T)
		if !ok {
			return zero, errors.New("cache: Remember computed value did not match expected type")
		}
		return typed, nil
	}
}
