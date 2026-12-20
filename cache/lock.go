package cache

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// Locker is implemented by cache backends that support atomic, token-fenced
// distributed locks (RedisCache and SQLCache).
//
// Lock returns ctx's error when ctx ends first, but it may wait up to a second
// more for the lock's write to answer: a store can apply a write after the
// caller gave up on it, and Lock waits so that it can give back a lock it took
// for a caller that has gone, rather than leave it held by a token nobody has
// (#616).
type Locker interface {
	Lock(ctx context.Context, key string, ttl time.Duration) (*Lock, error)
}

// Lock represents an acquired distributed lock fenced by an owner token.
// Only the holder of this token can Release or Extend the lock: if the TTL
// expires and another process acquires the same key, calling Release or Extend
// on the stale Lock returns ErrLockNotHeld and leaves the new holder's lock
// intact.
type Lock struct {
	key     string
	token   string
	release func(ctx context.Context, key, token string) error
	extend  func(ctx context.Context, key, token string, ttl time.Duration) error
}

// Key returns the logical lock key.
func (l *Lock) Key() string { return l.key }

// Token returns the unique owner token fencing this lock.
func (l *Lock) Token() string { return l.token }

// Release releases the lock if it is still held under this token, or returns
// ErrLockNotHeld.
func (l *Lock) Release(ctx context.Context) error {
	if l == nil || l.release == nil {
		return ErrLockNotHeld
	}
	return l.release(ctx, l.key, l.token)
}

// Extend renews the lock's TTL if it is still held under this token, or returns
// ErrLockNotHeld.
func (l *Lock) Extend(ctx context.Context, ttl time.Duration) error {
	if l == nil || l.extend == nil {
		return ErrLockNotHeld
	}
	return l.extend(ctx, l.key, l.token, ttl)
}

func newLockToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// lockCleanupTimeout bounds the delete of a lock that Lock may have taken
// before it gave up, and how long Lock waits for a write's answer after the
// caller's context has ended.
const lockCleanupTimeout = time.Second

// lockWriteContext is the context Lock's writes run on: it ends
// lockCleanupTimeout after ctx does, not with it. A driver told to give up
// on a write answers at once, but the store may still apply it after that,
// so a lock written then had a token nobody held, and a delete sent straight
// after found nothing to delete (#616). Waiting for the answer tells Lock
// whether it holds the lock, and then it can give the lock back. A store
// that does not answer within the extra time is given up on as before.
//
// The returned function ends the context at once and stops the timer, so a
// Lock that returns early holds no timer for the rest of the second.
func lockWriteContext(ctx context.Context) (context.Context, context.CancelFunc) {
	wctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	var mu sync.Mutex
	var timer *time.Timer
	done := false
	stop := context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		if !done {
			timer = time.AfterFunc(lockCleanupTimeout, cancel)
		}
	})
	return wctx, func() {
		stop()
		mu.Lock()
		done = true
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
		cancel()
	}
}
