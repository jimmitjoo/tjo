package tenantcache_test

import (
	"context"
	"errors"
	"path"
	"strings"
	"sync"
	"testing"

	"github.com/jimmitjoo/tjo/cache"
	"github.com/jimmitjoo/tjo/cache/tenantcache"
	"github.com/jimmitjoo/tjo/tenant"
)

// glob is a cache.Cache whose patterns are globs over its keys, as the
// Redis and SQL caches match them.
type glob struct {
	mu sync.Mutex
	m  map[string]any
}

func newGlob() *glob { return &glob{m: map[string]any{}} }

func (g *glob) Has(_ context.Context, k string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.m[k]
	return ok, nil
}
func (g *glob) Get(_ context.Context, k string) (any, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.m[k], nil
}
func (g *glob) Set(_ context.Context, k string, v any, _ ...int) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.m[k] = v
	return nil
}
func (g *glob) Forget(_ context.Context, k string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.m, k)
	return nil
}
func (g *glob) EmptyByMatch(_ context.Context, p string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for k := range g.m {
		if ok, err := path.Match(p, k); err != nil {
			return err
		} else if ok {
			delete(g.m, k)
		}
	}
	return nil
}
func (g *glob) Flush(_ context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.m = map[string]any{}
	return nil
}
func (g *glob) keys() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for k := range g.m {
		out = append(out, k)
	}
	return out
}

var _ cache.Cache = (*glob)(nil)

func ctxFor(id string) context.Context { return tenant.With(context.Background(), id) }

func TestKeysAreTheTenants(t *testing.T) {
	inner := newGlob()
	c := tenantcache.New(inner)
	org1, org2 := ctxFor("org_1"), ctxFor("org_2")
	if err := c.Set(org1, "plan", "pro"); err != nil {
		t.Fatal(err)
	}
	if v, _ := c.Get(org1, "plan"); v != "pro" {
		t.Errorf("org_1 reads %v", v)
	}
	if ok, _ := c.Has(org2, "plan"); ok {
		t.Error("org_2 sees org_1's key")
	}
	if v, _ := c.Get(org2, "plan"); v != nil {
		t.Errorf("org_2 reads %v", v)
	}
	if err := c.Forget(org2, "plan"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := c.Has(org1, "plan"); !ok {
		t.Error("org_2's Forget removed org_1's key")
	}
	for _, k := range inner.keys() {
		if strings.Contains(k, "org_1") {
			t.Errorf("the stored key %q spells the tenant", k)
		}
	}
}

// Flush and EmptyByMatch reach only the tenant's keys, even when its ID is
// itself a pattern.
func TestFlushAndMatchStayInTheTenant(t *testing.T) {
	inner := newGlob()
	c := tenantcache.New(inner)
	for _, id := range []string{"org_1", "org_2", "org_10", "*", "org_?", "[o]rg_1"} {
		for _, k := range []string{"user:1", "user:2", "plan"} {
			if err := c.Set(ctxFor(id), k, id); err != nil {
				t.Fatal(id, err)
			}
		}
	}
	count := func(id string) int {
		n := 0
		for _, k := range []string{"user:1", "user:2", "plan"} {
			if ok, _ := c.Has(ctxFor(id), k); ok {
				n++
			}
		}
		return n
	}
	if err := c.EmptyByMatch(ctxFor("org_1"), "user:*"); err != nil {
		t.Fatal(err)
	}
	if count("org_1") != 1 || count("org_10") != 3 || count("org_2") != 3 {
		t.Errorf("after EmptyByMatch: org_1 %d, org_10 %d, org_2 %d", count("org_1"), count("org_10"), count("org_2"))
	}
	for _, id := range []string{"*", "org_?", "[o]rg_1"} {
		if err := c.Flush(ctxFor(id)); err != nil {
			t.Fatal(err)
		}
		if count(id) != 0 {
			t.Errorf("Flush(%q) kept its own keys", id)
		}
	}
	if count("org_1") != 1 || count("org_2") != 3 || count("org_10") != 3 {
		t.Errorf("a pattern tenant's Flush reached others: org_1 %d, org_2 %d, org_10 %d", count("org_1"), count("org_2"), count("org_10"))
	}
	// A pattern cannot climb out of the tenant's keys either.
	if err := c.EmptyByMatch(ctxFor("org_2"), "../*"); err != nil {
		t.Fatal(err)
	}
	if count("org_1") != 1 {
		t.Error("a pattern reached another tenant")
	}
}

func TestWithoutATenantNothingIsReached(t *testing.T) {
	inner := newGlob()
	_ = inner.Set(context.Background(), "plan", "shared")
	c := tenantcache.New(inner)
	for name, ctx := range map[string]context.Context{
		"none":    context.Background(),
		"invalid": tenant.With(context.Background(), "a/b"),
		"all":     tenant.All(context.Background(), "report"),
	} {
		for op, f := range map[string]func() error{
			"Has":          func() error { _, err := c.Has(ctx, "plan"); return err },
			"Get":          func() error { _, err := c.Get(ctx, "plan"); return err },
			"Set":          func() error { return c.Set(ctx, "plan", 1) },
			"Forget":       func() error { return c.Forget(ctx, "plan") },
			"EmptyByMatch": func() error { return c.EmptyByMatch(ctx, "*") },
			"Flush":        func() error { return c.Flush(ctx) },
		} {
			if err := f(); !errors.Is(err, tenantcache.ErrNoTenant) {
				t.Errorf("%s %s: %v", name, op, err)
			}
		}
	}
	if v, _ := inner.Get(context.Background(), "plan"); v != "shared" || len(inner.keys()) != 1 {
		t.Errorf("the inner cache changed: %v", inner.keys())
	}
}
