package cache

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"
)

// Locker is implemented by cache backends that support atomic, token-fenced
// distributed locks (RedisCache and SQLCache).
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
