package badgercache

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v4"
	"github.com/jimmitjoo/tjo/cache"
)

func TestBadgerCache_Has(t *testing.T) {
	ctx := context.Background()
	if err := testBadgerCache.Forget(ctx, "foo"); err != nil {
		t.Error(err)
	}

	inCache, err := testBadgerCache.Has(ctx, "foo")
	if err != nil {
		t.Error(err)
	}
	if inCache {
		t.Error("foo should not be in cache")
	}

	if err := testBadgerCache.Set(ctx, "foo", "bar"); err != nil {
		t.Error(err)
	}

	inCache, err = testBadgerCache.Has(ctx, "foo")
	if err != nil {
		t.Error(err)
	}
	if !inCache {
		t.Error("foo should be in cache")
	}
}

func TestBadgerCache_Get(t *testing.T) {
	ctx := context.Background()
	if err := testBadgerCache.Forget(ctx, "foo"); err != nil {
		t.Error(err)
	}

	if _, err := testBadgerCache.Get(ctx, "foo"); !errors.Is(err, cache.ErrNotFound) {
		t.Errorf("missing key err = %v, want ErrNotFound", err)
	}

	if err := testBadgerCache.Set(ctx, "foo", "bar"); err != nil {
		t.Error(err)
	}

	val, err := testBadgerCache.Get(ctx, "foo")
	if err != nil {
		t.Error(err)
	}
	if val != "bar" {
		t.Error("foo should be bar")
	}
}

func TestBadgerCache_Set(t *testing.T) {
	ctx := context.Background()
	if err := testBadgerCache.Forget(ctx, "foo"); err != nil {
		t.Error(err)
	}
	if err := testBadgerCache.Set(ctx, "foo", "bar"); err != nil {
		t.Error(err)
	}

	val, err := testBadgerCache.Get(ctx, "foo")
	if err != nil {
		t.Error(err)
	}
	if val != "bar" {
		t.Error("foo should be bar")
	}

	if err := testBadgerCache.Set(ctx, "time", "exp", 1); err != nil {
		t.Error(err)
	}
	val, err = testBadgerCache.Get(ctx, "time")
	if err != nil {
		t.Error(err)
	}
	if val != "exp" {
		t.Error("time should be exp")
	}
}

func TestBadgerCache_Forget(t *testing.T) {
	ctx := context.Background()
	if err := testBadgerCache.Set(ctx, "foo", "bar"); err != nil {
		t.Error(err)
	}
	if err := testBadgerCache.Forget(ctx, "foo"); err != nil {
		t.Error(err)
	}
	if _, err := testBadgerCache.Get(ctx, "foo"); err == nil {
		t.Error("foo should not be in cache")
	}
}

func TestBadgerCache_Flush(t *testing.T) {
	ctx := context.Background()
	if err := testBadgerCache.Set(ctx, "foo", "bar"); err != nil {
		t.Error(err)
	}
	if err := testBadgerCache.Flush(ctx); err != nil {
		t.Error(err)
	}
	if _, err := testBadgerCache.Get(ctx, "foo"); err == nil {
		t.Error("foo should not be in cache")
	}
}

func TestBadgerCache_EmptyByMatch(t *testing.T) {
	ctx := context.Background()
	if err := testBadgerCache.Forget(ctx, "foo"); err != nil {
		t.Error(err)
	}
	if err := testBadgerCache.Set(ctx, "foo", "bar"); err != nil {
		t.Error(err)
	}
	if err := testBadgerCache.Set(ctx, "bar", "baz"); err != nil {
		t.Error(err)
	}
	if err := testBadgerCache.Set(ctx, "foo:bar", "baz"); err != nil {
		t.Error(err)
	}

	if err := testBadgerCache.EmptyByMatch(ctx, "foo*"); err != nil {
		t.Error(err)
	}
	if _, err := testBadgerCache.Get(ctx, "foo"); err == nil {
		t.Error("foo should not be in cache")
	}
	if _, err := testBadgerCache.Get(ctx, "foo:bar"); err == nil {
		t.Error("foo:bar should not be in cache")
	}
	if _, err := testBadgerCache.Get(ctx, "bar"); err != nil {
		t.Error("bar should be in cache")
	}
}

func TestBadgerCache_EmptyByMatchDoesNotAliasIteratorBuffers(t *testing.T) {
	ctx := context.Background()
	const n = 100

	for i := 0; i < n; i++ {
		pad := strings.Repeat("x", i%17)

		if err := testBadgerCache.Set(ctx, fmt.Sprintf("doomed:%d%s", i, pad), "gone"); err != nil {
			t.Fatal(err)
		}
		if err := testBadgerCache.Set(ctx, fmt.Sprintf("keeper:%d%s", i, pad), "kept"); err != nil {
			t.Fatal(err)
		}
	}

	if err := testBadgerCache.EmptyByMatch(ctx, "doomed:*"); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < n; i++ {
		pad := strings.Repeat("x", i%17)

		if _, err := testBadgerCache.Get(ctx, fmt.Sprintf("doomed:%d%s", i, pad)); err == nil {
			t.Errorf("doomed:%d%s survived EmptyByMatch", i, pad)
		}
		if _, err := testBadgerCache.Get(ctx, fmt.Sprintf("keeper:%d%s", i, pad)); err != nil {
			t.Errorf("keeper:%d%s was deleted by EmptyByMatch(\"doomed:*\")", i, pad)
		}
	}
}

func TestBadgerCache_SetReportsAFailedWrite(t *testing.T) {
	ctx := context.Background()
	db, err := badger.Open(badger.DefaultOptions(t.TempDir()).WithLogger(nil))
	if err != nil {
		t.Fatal(err)
	}
	c := &Cache{Conn: db}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if err := c.Set(ctx, "key", "value"); err == nil {
		t.Error("Set without a TTL on a closed database returned nil")
	}
	if err := c.Set(ctx, "key", "value", 60); err == nil {
		t.Error("Set with a TTL on a closed database returned nil")
	}
}
