package cache

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"time"

	"github.com/gomodule/redigo/redis"
)

var (
	// ErrNotFound is returned by Get when a key is absent or expired.
	ErrNotFound = errors.New("cache: key not found")

	// ErrLockNotAcquired is returned by Lock when another holder owns the key.
	ErrLockNotAcquired = errors.New("cache: lock already held")

	// ErrLockNotHeld is returned by Release or Extend when the lock expired or
	// is now owned by another token.
	ErrLockNotHeld = errors.New("cache: lock no longer held")
)

type Cache interface {
	Has(ctx context.Context, key string) (bool, error)
	Get(ctx context.Context, key string) (any, error)
	Set(ctx context.Context, key string, value any, ttl ...int) error
	Forget(ctx context.Context, key string) error
	EmptyByMatch(ctx context.Context, pattern string) error
	Flush(ctx context.Context) error
}

type RedisCache struct {
	Conn   *redis.Pool
	Prefix string
}

var (
	_ Cache  = (*RedisCache)(nil)
	_ Locker = (*RedisCache)(nil)
)

type Entry map[string]any

// Encode and Decode are how every backend stores an Entry, exported for the
// ones that live in their own package, such as badgercache.
func Encode(item Entry) ([]byte, error) {
	b := bytes.Buffer{}
	e := gob.NewEncoder(&b)
	if err := e.Encode(item); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func Decode(str string) (Entry, error) {
	b := bytes.Buffer{}
	b.WriteString(str)
	d := gob.NewDecoder(&b)
	var item Entry
	if err := d.Decode(&item); err != nil {
		return nil, err
	}
	return item, nil
}

func (c *RedisCache) Has(ctx context.Context, str string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	key := c.Prefix + str
	conn, err := c.Conn.GetContext(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()

	return redis.Bool(redis.DoContext(conn, ctx, "EXISTS", key))
}

func (c *RedisCache) Get(ctx context.Context, str string) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := c.Prefix + str
	conn, err := c.Conn.GetContext(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	cacheEntry, err := redis.Bytes(redis.DoContext(conn, ctx, "GET", key))
	if errors.Is(err, redis.ErrNil) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	decoded, err := Decode(string(cacheEntry))
	if err != nil {
		return nil, err
	}

	return decoded[key], nil
}

func (c *RedisCache) Set(ctx context.Context, str string, value any, ttl ...int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key := c.Prefix + str
	conn, err := c.Conn.GetContext(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	entry := Entry{key: value}
	encoded, err := Encode(entry)
	if err != nil {
		return err
	}

	if len(ttl) > 0 && ttl[0] > 0 {
		_, err = redis.DoContext(conn, ctx, "SETEX", key, ttl[0], string(encoded))
	} else {
		_, err = redis.DoContext(conn, ctx, "SET", key, string(encoded))
	}
	return err
}

func (c *RedisCache) Forget(ctx context.Context, str string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key := c.Prefix + str
	conn, err := c.Conn.GetContext(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	_, err = redis.DoContext(conn, ctx, "DEL", key)
	return err
}

func (c *RedisCache) EmptyByMatch(ctx context.Context, str string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := c.Conn.GetContext(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	keys, err := redis.Strings(redis.DoContext(conn, ctx, "KEYS", c.Prefix+str))
	if err != nil {
		return err
	}

	for _, key := range keys {
		if _, err := redis.DoContext(conn, ctx, "DEL", key); err != nil {
			return err
		}
	}

	return nil
}

func (c *RedisCache) Flush(ctx context.Context) error {
	return c.EmptyByMatch(ctx, "*")
}

const (
	redisUnlockScript = `if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) else return 0 end`
	redisExtendScript = `if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("PEXPIRE", KEYS[1], ARGV[2]) else return 0 end`
)

// deleteOwnLock deletes fullKey if it holds token, on a connection of its
// own and with a time of its own, since the caller's may be what ended.
func (c *RedisCache) deleteOwnLock(ctx context.Context, fullKey, token string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockCleanupTimeout)
	defer cancel()
	conn, err := c.Conn.GetContext(ctx)
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = redis.DoContext(conn, ctx, "EVAL", redisUnlockScript, 1, fullKey, token)
}

// Lock atomically acquires a token-fenced lock in Redis for ttl.
func (c *RedisCache) Lock(ctx context.Context, key string, ttl time.Duration) (*Lock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ttl <= 0 {
		return nil, errors.New("cache: lock ttl must be positive")
	}
	ttlMs := ttl.Milliseconds()
	if ttlMs <= 0 {
		ttlMs = 1
	}

	token, err := newLockToken()
	if err != nil {
		return nil, err
	}

	conn, err := c.Conn.GetContext(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	// The SET runs on lockWriteContext, so a caller whose context ends while
	// it is on its way still learns whether Redis took it, and a lock taken
	// for a caller that has gone is given back (#616).
	wctx, stop := lockWriteContext(ctx)
	defer stop()
	fullKey := c.Prefix + "lock:" + key
	_, err = redis.String(redis.DoContext(conn, wctx, "SET", fullKey, token, "PX", ttlMs, "NX"))
	if errors.Is(err, redis.ErrNil) {
		return nil, ErrLockNotAcquired
	}
	if err == nil && ctx.Err() != nil {
		c.deleteOwnLock(ctx, fullKey, token)
		return nil, ctx.Err()
	}
	if err != nil {
		// Redis may have taken the SET before the answer was lost (the
		// caller's context ended, the connection broke). Then the key holds
		// our token and nobody else's, a lock nobody can extend or release
		// until its TTL (#616), so it is deleted if it is ours. An error
		// reply means Redis did not take the command.
		var reply redis.Error
		if !errors.As(err, &reply) {
			c.deleteOwnLock(ctx, fullKey, token)
		}
		return nil, err
	}

	return &Lock{
		key:   key,
		token: token,
		release: func(rctx context.Context, _, tok string) error {
			if err := rctx.Err(); err != nil {
				return err
			}
			rc, err := c.Conn.GetContext(rctx)
			if err != nil {
				return err
			}
			defer rc.Close()

			n, err := redis.Int(redis.DoContext(rc, rctx, "EVAL", redisUnlockScript, 1, fullKey, tok))
			if err != nil {
				return err
			}
			if n == 0 {
				return ErrLockNotHeld
			}
			return nil
		},
		extend: func(ectx context.Context, _, tok string, newTTL time.Duration) error {
			if err := ectx.Err(); err != nil {
				return err
			}
			if newTTL <= 0 {
				return errors.New("cache: lock ttl must be positive")
			}
			ms := newTTL.Milliseconds()
			if ms <= 0 {
				ms = 1
			}
			ec, err := c.Conn.GetContext(ectx)
			if err != nil {
				return err
			}
			defer ec.Close()

			n, err := redis.Int(redis.DoContext(ec, ectx, "EVAL", redisExtendScript, 1, fullKey, tok, ms))
			if err != nil {
				return err
			}
			if n == 0 {
				return ErrLockNotHeld
			}
			return nil
		},
	}, nil
}

// GetTyped is a generic helper for type-safe cache retrieval.
// Example: user, err := GetTyped[User](ctx, c, "user:123")
func GetTyped[T any](ctx context.Context, c Cache, key string) (T, error) {
	var zero T
	value, err := c.Get(ctx, key)
	if err != nil {
		return zero, err
	}

	typed, ok := value.(T)
	if !ok {
		return zero, fmt.Errorf("cached value for key %s is not the expected type", key)
	}

	return typed, nil
}

// MustGet is a generic helper that panics on error (use only when cache hit is guaranteed).
// Example: config := MustGet[Config](ctx, c, "app:config")
func MustGet[T any](ctx context.Context, c Cache, key string) T {
	value, err := GetTyped[T](ctx, c, key)
	if err != nil {
		panic(fmt.Sprintf("cache.MustGet: %v", err))
	}
	return value
}

// TypedCache provides a type-safe wrapper around the Cache interface.
// Example:
//
//	userCache := NewTypedCache[User](redisCache)
//	_ = userCache.Set(ctx, "user:123", user, 3600)
//	user, err := userCache.Get(ctx, "user:123")
type TypedCache[T any] struct {
	cache Cache
}

// NewTypedCache creates a new type-safe cache wrapper.
func NewTypedCache[T any](c Cache) *TypedCache[T] {
	return &TypedCache[T]{cache: c}
}

// Has checks if a key exists in the cache.
func (tc *TypedCache[T]) Has(ctx context.Context, key string) (bool, error) {
	return tc.cache.Has(ctx, key)
}

// Get retrieves a typed value from the cache.
func (tc *TypedCache[T]) Get(ctx context.Context, key string) (T, error) {
	return GetTyped[T](ctx, tc.cache, key)
}

// Set stores a typed value in the cache with optional TTL in seconds.
func (tc *TypedCache[T]) Set(ctx context.Context, key string, value T, ttl ...int) error {
	return tc.cache.Set(ctx, key, value, ttl...)
}

// Forget removes a key from the cache.
func (tc *TypedCache[T]) Forget(ctx context.Context, key string) error {
	return tc.cache.Forget(ctx, key)
}

// EmptyByMatch removes all keys matching the pattern.
func (tc *TypedCache[T]) EmptyByMatch(ctx context.Context, pattern string) error {
	return tc.cache.EmptyByMatch(ctx, pattern)
}

// Flush removes all entries from the cache.
func (tc *TypedCache[T]) Flush(ctx context.Context) error {
	return tc.cache.Flush(ctx)
}

// Remember returns the cached value for key or computes it once with loader.
func (tc *TypedCache[T]) Remember(ctx context.Context, key string, ttl time.Duration, loader func(context.Context) (T, error)) (T, error) {
	return Remember(ctx, tc.cache, key, ttl, loader)
}
