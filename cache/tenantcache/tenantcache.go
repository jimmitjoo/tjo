// Package tenantcache keeps each tenant's cache keys apart (#171). New wraps
// a cache.Cache so every key is stored under the tenant in the call's
// context, from tenant.With: one tenant never reads, overwrites or flushes
// another's keys.
package tenantcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/jimmitjoo/tjo/cache"
	"github.com/jimmitjoo/tjo/tenant"
)

// ErrNoTenant is returned, before the inner cache is reached, by a call
// whose context names no tenant. tenant.All does not name one either: work
// across tenants uses the inner cache itself.
var ErrNoTenant = errors.New("tenantcache: no tenant in scope")

// Cache is a cache.Cache whose keys are the tenant's.
type Cache struct {
	inner cache.Cache
}

var _ cache.Cache = (*Cache)(nil)

// New wraps c. It panics on a nil cache, at setup rather than on the first
// call.
func New(c cache.Cache) *Cache {
	if c == nil {
		panic("tenantcache: New needs a cache")
	}
	return &Cache{inner: c}
}

// prefix is the start of every key of ctx's tenant: a hash of the ID, so the
// stored key does not spell the tenant and an ID such as "*" or "org_?" is
// no pattern in EmptyByMatch and Flush.
func prefix(ctx context.Context) (string, error) {
	id, all, _ := tenant.Scope(ctx)
	if id == "" || all {
		return "", ErrNoTenant
	}
	sum := sha256.Sum256([]byte(id))
	return "t:" + hex.EncodeToString(sum[:16]) + ":", nil
}

func (c *Cache) Has(ctx context.Context, key string) (bool, error) {
	p, err := prefix(ctx)
	if err != nil {
		return false, err
	}
	return c.inner.Has(ctx, p+key)
}

func (c *Cache) Get(ctx context.Context, key string) (any, error) {
	p, err := prefix(ctx)
	if err != nil {
		return nil, err
	}
	return c.inner.Get(ctx, p+key)
}

func (c *Cache) Set(ctx context.Context, key string, value any, ttl ...int) error {
	p, err := prefix(ctx)
	if err != nil {
		return err
	}
	return c.inner.Set(ctx, p+key, value, ttl...)
}

func (c *Cache) Forget(ctx context.Context, key string) error {
	p, err := prefix(ctx)
	if err != nil {
		return err
	}
	return c.inner.Forget(ctx, p+key)
}

// EmptyByMatch removes the tenant's keys that match pattern, as the inner
// cache matches patterns. The tenant's prefix comes first, so no pattern
// reaches another tenant's keys.
func (c *Cache) EmptyByMatch(ctx context.Context, pattern string) error {
	p, err := prefix(ctx)
	if err != nil {
		return err
	}
	return c.inner.EmptyByMatch(ctx, p+pattern)
}

// Flush removes the tenant's keys, and no other: EmptyByMatch with "*". It
// removes what the inner cache's "*" matches; on cache.SQLCache, whose
// patterns are path.Match globs, a key with a "/" in it is not matched.
func (c *Cache) Flush(ctx context.Context) error {
	return c.EmptyByMatch(ctx, "*")
}
