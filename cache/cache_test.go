package cache

import (
	"context"
	"errors"
	"testing"
)

func TestRedisCache_Has(t *testing.T) {
	ctx := context.Background()
	if err := testRedisCache.Forget(ctx, "foo"); err != nil {
		t.Error(err)
	}

	inCache, err := testRedisCache.Has(ctx, "foo")
	if err != nil {
		t.Error(err)
	}
	if inCache {
		t.Error("foo should not be in cache")
	}

	if err := testRedisCache.Set(ctx, "foo", "bar"); err != nil {
		t.Error(err)
	}

	inCache, err = testRedisCache.Has(ctx, "foo")
	if err != nil {
		t.Error(err)
	}
	if !inCache {
		t.Error("foo should be in cache")
	}
}

func TestRedisCache_Get(t *testing.T) {
	ctx := context.Background()
	if err := testRedisCache.Forget(ctx, "foo"); err != nil {
		t.Error(err)
	}

	if _, err := testRedisCache.Get(ctx, "foo"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing key err = %v, want ErrNotFound", err)
	}

	if err := testRedisCache.Set(ctx, "foo", "bar"); err != nil {
		t.Error(err)
	}

	val, err := testRedisCache.Get(ctx, "foo")
	if err != nil {
		t.Error(err)
	}
	if val != "bar" {
		t.Error("foo should be bar")
	}
}

func TestRedisCache_Set(t *testing.T) {
	ctx := context.Background()
	if err := testRedisCache.Forget(ctx, "foo"); err != nil {
		t.Error(err)
	}

	if err := testRedisCache.Set(ctx, "foo", "bar"); err != nil {
		t.Error(err)
	}
	val, err := testRedisCache.Get(ctx, "foo")
	if err != nil {
		t.Error(err)
	}
	if val != "bar" {
		t.Error("foo should be bar")
	}

	if err := testRedisCache.Set(ctx, "time", "set", 60); err != nil {
		t.Error(err)
	}
	val, err = testRedisCache.Get(ctx, "time")
	if err != nil {
		t.Error(err)
	}
	if val != "set" {
		t.Error("time should be set")
	}
}

func TestRedisCache_Forget(t *testing.T) {
	ctx := context.Background()
	if err := testRedisCache.Forget(ctx, "foo"); err != nil {
		t.Error(err)
	}
	if err := testRedisCache.Set(ctx, "foo", "bar"); err != nil {
		t.Error(err)
	}
	if err := testRedisCache.Forget(ctx, "foo"); err != nil {
		t.Error(err)
	}
	if _, err := testRedisCache.Get(ctx, "foo"); err == nil {
		t.Error("foo should not be in cache")
	}
}

func TestRedisCache_EmptyByMatch(t *testing.T) {
	ctx := context.Background()
	if err := testRedisCache.Forget(ctx, "foo"); err != nil {
		t.Error(err)
	}
	if err := testRedisCache.Set(ctx, "foo", "bar"); err != nil {
		t.Error(err)
	}
	if err := testRedisCache.Set(ctx, "bar", "baz"); err != nil {
		t.Error(err)
	}
	if err := testRedisCache.Set(ctx, "foo:bar", "baz"); err != nil {
		t.Error(err)
	}

	if err := testRedisCache.EmptyByMatch(ctx, "foo*"); err != nil {
		t.Error(err)
	}
	if _, err := testRedisCache.Get(ctx, "foo"); err == nil {
		t.Error("foo should not be in cache")
	}
	if _, err := testRedisCache.Get(ctx, "foo:bar"); err == nil {
		t.Error("foo:bar should not be in cache")
	}
	if _, err := testRedisCache.Get(ctx, "bar"); err != nil {
		t.Error("bar should be in cache")
	}
}

func TestRedisCache_Flush(t *testing.T) {
	ctx := context.Background()
	if err := testRedisCache.Forget(ctx, "foo"); err != nil {
		t.Error(err)
	}
	if err := testRedisCache.Set(ctx, "foo", "bar"); err != nil {
		t.Error(err)
	}
	if err := testRedisCache.Set(ctx, "bar", "baz"); err != nil {
		t.Error(err)
	}
	if err := testRedisCache.Set(ctx, "foo:bar", "baz"); err != nil {
		t.Error(err)
	}

	if err := testRedisCache.Flush(ctx); err != nil {
		t.Error(err)
	}
	if _, err := testRedisCache.Get(ctx, "foo"); err == nil {
		t.Error("foo should not be in cache")
	}
	if _, err := testRedisCache.Get(ctx, "foo:bar"); err == nil {
		t.Error("foo:bar should not be in cache")
	}
	if _, err := testRedisCache.Get(ctx, "bar"); err == nil {
		t.Error("bar should not be in cache")
	}
}

func TestEncodeDecode(t *testing.T) {
	entry := Entry{"foo": "bar"}
	b, err := Encode(entry)
	if err != nil {
		t.Error(err)
	}
	if _, err = Decode(string(b)); err != nil {
		t.Error(err)
	}
}
