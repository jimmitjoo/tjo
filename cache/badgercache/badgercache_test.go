package badgercache

import (
	"fmt"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v4"
)

func TestCache_Has(t *testing.T) {
	err := testCache.Forget("foo")
	if err != nil {
		t.Error(err)
	}

	inCache, err := testCache.Has("foo")
	if err != nil {
		t.Error(err)
	}

	if inCache {
		t.Error("foo should not be in cache")
	}

	err = testCache.Set("foo", "bar")
	if err != nil {
		t.Error(err)
	}

	inCache, err = testCache.Has("foo")
	if err != nil {
		t.Error(err)
	}

	if !inCache {
		t.Error("foo should be in cache")
	}
}

func TestCache_Get(t *testing.T) {
	err := testCache.Forget("foo")
	if err != nil {
		t.Error(err)
	}

	_, err = testCache.Get("foo")
	if err == nil {
		t.Error("foo should not be in cache")
	}

	err = testCache.Set("foo", "bar")
	if err != nil {
		t.Error(err)
	}

	val, err := testCache.Get("foo")
	if err != nil {
		t.Error(err)
	}

	if val != "bar" {
		t.Error("foo should be bar")
	}
}

func TestCache_Set(t *testing.T) {
	err := testCache.Forget("foo")
	if err != nil {
		t.Error(err)
	}

	err = testCache.Set("foo", "bar")
	if err != nil {
		t.Error(err)
	}

	val, err := testCache.Get("foo")
	if err != nil {
		t.Error(err)
	}

	if val != "bar" {
		t.Error("foo should be bar")
	}

	// Test setting with expiration
	err = testCache.Set("time", "exp", 1)
	if err != nil {
		t.Error(err)
	}

	val, err = testCache.Get("time")
	if err != nil {
		t.Error(err)
	}

	if val != "exp" {
		t.Error("time should be exp")
	}
}

func TestCache_Forget(t *testing.T) {
	err := testCache.Set("foo", "bar")
	if err != nil {
		t.Error(err)
	}

	err = testCache.Forget("foo")
	if err != nil {
		t.Error(err)
	}

	_, err = testCache.Get("foo")
	if err == nil {
		t.Error("foo should not be in cache")
	}
}

func TestCache_Flush(t *testing.T) {
	err := testCache.Set("foo", "bar")
	if err != nil {
		t.Error(err)
	}

	err = testCache.Flush()
	if err != nil {
		t.Error(err)
	}

	_, err = testCache.Get("foo")
	if err == nil {
		t.Error("foo should not be in cache")
	}
}

func TestCache_EmptyByMatch(t *testing.T) {
	err := testCache.Forget("foo")
	if err != nil {
		t.Error(err)
	}

	err = testCache.Set("foo", "bar")
	if err != nil {
		t.Error(err)
	}

	err = testCache.Set("bar", "baz")
	if err != nil {
		t.Error(err)
	}

	err = testCache.Set("foo:bar", "baz")
	if err != nil {
		t.Error(err)
	}

	err = testCache.EmptyByMatch("foo*")
	if err != nil {
		t.Error(err)
	}

	_, err = testCache.Get("foo")
	if err == nil {
		t.Error("foo should not be in cache")
	}

	_, err = testCache.Get("foo:bar")
	if err == nil {
		t.Error("foo:bar should not be in cache")
	}

	_, err = testCache.Get("bar")
	if err != nil {
		t.Error("bar should be in cache")
	}
}

// TestCache_EmptyByMatchDoesNotAliasIteratorBuffers is the real guard for
// issue #21. badger reuses the buffer behind Item.Key() on the next iteration,
// so collecting Key() rather than KeyCopy(nil) leaves the accumulated slice
// pointing at memory that later keys overwrite -- deleting whatever the buffer
// happened to hold by the time the write transaction ran.
//
// The original test used three short keys and did not reproduce it: too few
// iterations to force reuse, and all the keys short enough to sit in the same
// buffer without visible corruption. It kept passing when badger v4 replaced
// v3, with or without the fix, which made it a guard in name only.
//
// This one interleaves 200 keys across two prefixes with varying lengths, so an
// aliased key read after the loop resolves to a different key than the one that
// matched. Verified to fail with Key() and pass with KeyCopy(nil).
func TestCache_EmptyByMatchDoesNotAliasIteratorBuffers(t *testing.T) {
	const n = 100

	for i := 0; i < n; i++ {
		// Varying-length suffixes: a shorter key written over a longer one
		// leaves the tail of the previous key visible in the reused buffer.
		pad := strings.Repeat("x", i%17)

		if err := testCache.Set(fmt.Sprintf("doomed:%d%s", i, pad), "gone"); err != nil {
			t.Fatal(err)
		}
		if err := testCache.Set(fmt.Sprintf("keeper:%d%s", i, pad), "kept"); err != nil {
			t.Fatal(err)
		}
	}

	if err := testCache.EmptyByMatch("doomed:*"); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < n; i++ {
		pad := strings.Repeat("x", i%17)

		if _, err := testCache.Get(fmt.Sprintf("doomed:%d%s", i, pad)); err == nil {
			t.Errorf("doomed:%d%s survived EmptyByMatch", i, pad)
		}
		if _, err := testCache.Get(fmt.Sprintf("keeper:%d%s", i, pad)); err != nil {
			t.Errorf("keeper:%d%s was deleted by EmptyByMatch(\"doomed:*\")", i, pad)
		}
	}
}

// TestCache_SetReportsAFailedWrite: Set discarded the error from the
// transaction and returned nil, so a write that never happened was reported as
// done. A closed database is the simplest way to make a write fail.
func TestCache_SetReportsAFailedWrite(t *testing.T) {
	db, err := badger.Open(badger.DefaultOptions(t.TempDir()).WithLogger(nil))
	if err != nil {
		t.Fatal(err)
	}
	c := Cache{Conn: db}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if err := c.Set("foo", "bar"); err == nil {
		t.Error("Set on a closed database returned nil")
	}
	if err := c.Set("foo", "bar", 60); err == nil {
		t.Error("Set with a TTL on a closed database returned nil")
	}
}
