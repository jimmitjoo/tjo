// Package tenantfs keeps each tenant's files apart (#171). New wraps a
// filesystems.FS so every path is under tenants/<id>/ for the tenant in the
// call's context, from tenant.With. Paths are the tenant's own: List returns
// them without the prefix, and Get and Delete take them that way.
package tenantfs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/filesystems"
	"github.com/jimmitjoo/tjo/tenant"
)

// ErrNoTenant is returned, before the inner filesystem is reached, by a call
// whose context names no tenant. tenant.All does not name one either: work
// across tenants uses the inner filesystem itself.
var ErrNoTenant = errors.New("tenantfs: no tenant in scope")

// ErrPath is returned for a path that could leave the tenant's folder: an
// absolute one, one with a backslash, or one with a ".." segment.
var ErrPath = errors.New("tenantfs: the path leaves the tenant's folder")

// Root is the folder every tenant's folder is in.
const Root = "tenants"

// New wraps fs. The result has PutExclusive and TemporaryURL when, and only
// when, fs has them, so a type check on it tells what fs can do. It panics
// on a nil filesystem, at setup rather than on the first call.
func New(fs filesystems.FS) filesystems.FS {
	if fs == nil {
		panic("tenantfs: New needs a filesystem")
	}
	b := &base{inner: fs}
	_, ex := fs.(exclusive)
	_, u := fs.(filesystems.TemporaryURLs)
	switch {
	case ex && u:
		return &withBoth{b}
	case ex:
		return &withExclusive{b}
	case u:
		return &withURLs{b}
	}
	return b
}

type exclusive interface {
	PutExclusive(ctx context.Context, fileName, folder string) error
}

// root is ctx's tenant's folder, with a trailing slash.
func root(ctx context.Context) (string, error) {
	id, all, _ := tenant.Scope(ctx)
	// "." is a valid ID, and as a path segment the parent of every tenant.
	if id == "" || all || id == "." {
		return "", ErrNoTenant
	}
	return Root + "/" + id + "/", nil
}

// under is p in the tenant's folder r.
func under(r, p string) (string, error) {
	if strings.HasPrefix(p, "/") || strings.Contains(p, `\`) {
		return "", fmt.Errorf("%w: %q", ErrPath, p)
	}
	for _, s := range strings.Split(p, "/") {
		if s == ".." {
			return "", fmt.Errorf("%w: %q", ErrPath, p)
		}
	}
	return r + p, nil
}

func resolve(ctx context.Context, p string) (string, error) {
	r, err := root(ctx)
	if err != nil {
		return "", err
	}
	return under(r, p)
}

func resolveAll(ctx context.Context, ps []string) ([]string, error) {
	r, err := root(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(ps))
	for i, p := range ps {
		if out[i], err = under(r, p); err != nil {
			return nil, err
		}
	}
	return out, nil
}

type base struct {
	inner filesystems.FS
}

// Put stores fileName, a local file, in folder in the tenant's folder.
func (b *base) Put(ctx context.Context, fileName, folder string) error {
	f, err := resolve(ctx, folder)
	if err != nil {
		return err
	}
	return b.inner.Put(ctx, fileName, f)
}

// Get copies the tenant's items to the local folder destination. Any item
// that leaves the tenant's folder fails the whole call before any is copied.
func (b *base) Get(ctx context.Context, destination string, items ...string) error {
	keys, err := resolveAll(ctx, items)
	if err != nil {
		return err
	}
	return b.inner.Get(ctx, destination, keys...)
}

// List lists the tenant's files under prefix, by their path in the tenant's
// folder.
func (b *base) List(ctx context.Context, prefix string) ([]filesystems.Listing, error) {
	r, err := root(ctx)
	if err != nil {
		return nil, err
	}
	p, err := under(r, prefix)
	if err != nil {
		return nil, err
	}
	ls, err := b.inner.List(ctx, p)
	if err != nil {
		return nil, err
	}
	out := make([]filesystems.Listing, 0, len(ls))
	for _, l := range ls {
		k, ok := strings.CutPrefix(l.Key, r)
		if !ok {
			continue // never another tenant's, whatever the backend returns
		}
		l.Key = k
		out = append(out, l)
	}
	return out, nil
}

// Delete removes the tenant's items. Any item that leaves the tenant's
// folder fails the whole call before any is removed.
func (b *base) Delete(ctx context.Context, items []string) error {
	keys, err := resolveAll(ctx, items)
	if err != nil {
		return err
	}
	return b.inner.Delete(ctx, keys)
}

func (b *base) putExclusive(ctx context.Context, fileName, folder string) error {
	f, err := resolve(ctx, folder)
	if err != nil {
		return err
	}
	return b.inner.(exclusive).PutExclusive(ctx, fileName, f)
}

func (b *base) temporaryURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	k, err := resolve(ctx, key)
	if err != nil {
		return "", err
	}
	return b.inner.(filesystems.TemporaryURLs).TemporaryURL(ctx, k, ttl)
}

type withExclusive struct{ *base }

// PutExclusive is the inner filesystem's PutExclusive, in the tenant's
// folder.
func (w *withExclusive) PutExclusive(ctx context.Context, fileName, folder string) error {
	return w.putExclusive(ctx, fileName, folder)
}

type withURLs struct{ *base }

// TemporaryURL is the inner filesystem's link to the tenant's key.
func (w *withURLs) TemporaryURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	return w.temporaryURL(ctx, key, ttl)
}

type withBoth struct{ *base }

func (w *withBoth) PutExclusive(ctx context.Context, fileName, folder string) error {
	return w.putExclusive(ctx, fileName, folder)
}

func (w *withBoth) TemporaryURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	return w.temporaryURL(ctx, key, ttl)
}
