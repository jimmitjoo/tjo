// Package badgercache is a cache backend on an embedded Badger database, and
// the module that plugs it into an application:
//
//	app, err := tjo.New(rootPath, tjo.WithModules(badgercache.NewModule()))
//
// It lives outside the cache package so that an application which does not
// use Badger does not link it (issue #97).
package badgercache

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/cache"
)

// Cache is a cache.Cache on Badger.
type Cache struct {
	Conn   *badger.DB
	Prefix string
}

func (b *Cache) Has(ctx context.Context, str string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	_, err := b.Get(ctx, str)
	if errors.Is(err, cache.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (b *Cache) Get(ctx context.Context, str string) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := b.Prefix + str
	var fromCache []byte
	err := b.Conn.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(key))
		if err != nil {
			return err
		}
		return item.Value(func(val []byte) error {
			fromCache = append([]byte{}, val...)
			return nil
		})
	})
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, cache.ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	decoded, err := cache.Decode(string(fromCache))
	if err != nil {
		return nil, err
	}

	return decoded[str], nil
}

func (b *Cache) Set(ctx context.Context, str string, value any, ttl ...int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key := b.Prefix + str
	encoded, err := cache.Encode(cache.Entry{str: value})
	if err != nil {
		return err
	}

	e := badger.NewEntry([]byte(key), encoded)
	if len(ttl) > 0 && ttl[0] > 0 {
		e = e.WithTTL(time.Second * time.Duration(ttl[0]))
	}
	// Update's error is the write's outcome. It used to be discarded, so a
	// write that failed (a closed database, a full disk) returned nil.
	return b.Conn.Update(func(txn *badger.Txn) error {
		return txn.SetEntry(e)
	})
}

func (b *Cache) Forget(ctx context.Context, str string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key := b.Prefix + str
	return b.Conn.Update(func(txn *badger.Txn) error {
		return txn.Delete([]byte(key))
	})
}

func (b *Cache) EmptyByMatch(ctx context.Context, str string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	opts := badger.DefaultIteratorOptions
	opts.PrefetchValues = false

	keysToDelete := make([][]byte, 0)

	err := b.Conn.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			item := it.Item()
			// KeyCopy, not Key: badger reuses the buffer behind Key() on the
			// next iteration, so the accumulated slice would hold aliases to
			// overwritten memory by the time it is used.
			k := item.KeyCopy(nil)
			match, err := path.Match(b.Prefix+str, string(k))
			if err != nil {
				return err
			}
			if match {
				keysToDelete = append(keysToDelete, k)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	return b.Conn.Update(func(txn *badger.Txn) error {
		for _, k := range keysToDelete {
			if err := txn.Delete(k); err != nil {
				return err
			}
		}
		return nil
	})
}

func (b *Cache) Flush(ctx context.Context) error {
	return b.EmptyByMatch(ctx, "*")
}

// Module opens the Badger database under RootPath/tmp/badger, makes it
// app.Data.Cache, and reclaims value-log space daily. tjo.New used to do this
// itself when CACHE=badger, which is why every application linked Badger.
type Module struct {
	cache *Cache
}

// NewModule returns the Badger cache module.
func NewModule() *Module { return &Module{} }

// Name implements tjo.Module.
func (m *Module) Name() string { return "badger-cache" }

// Initialize implements tjo.Module.
func (m *Module) Initialize(app *tjo.Tjo) error {
	db, err := badger.Open(badger.DefaultOptions(filepath.Join(app.RootPath, "tmp", "badger")))
	if err != nil {
		return fmt.Errorf("failed to open badger database: %w", err)
	}
	m.cache = &Cache{Conn: db}
	app.Data.Cache = m.cache

	// Without this Badger never reclaims value-log space.
	if _, err := app.Background.Scheduler.AddFunc("@daily", func() { _ = db.RunValueLogGC(0.7) }); err != nil {
		return err
	}
	return nil
}

// Shutdown implements tjo.Module.
func (m *Module) Shutdown(context.Context) error {
	if m.cache == nil {
		return nil
	}
	return m.cache.Conn.Close()
}

var _ cache.Cache = (*Cache)(nil)
