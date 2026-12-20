package sqlerr

import (
	"context"
	"math/rand/v2"
	"time"
)

// retryAttempts bounds Retry: the waits between them add up to under a
// second.
const retryAttempts = 5

// retryWait is how long Retry waits before attempt n+1: 50 ms doubling, with
// up to half again of jitter so instances that collided do not collide again.
var retryWait = func(n int) time.Duration {
	d := 50 * time.Millisecond << (n - 1)
	return d + rand.N(d/2+1)
}

// Retry runs fn until it succeeds, fails with an error that is not
// Transient, or has been tried retryAttempts times, and returns its last
// error. It returns ctx's error when ctx ends while it waits.
//
// It is for statements that can lose to another session doing the same
// thing at the same moment, such as instances creating one schema together
// on MySQL (1213, #508). A statement whose effect may have happened is not
// one: Transient errors only say it did not apply.
func Retry(ctx context.Context, fn func() error) error {
	var err error
	for n := 1; ; n++ {
		if err = fn(); err == nil || !Transient(err) || n == retryAttempts {
			return err
		}
		t := time.NewTimer(retryWait(n))
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}
