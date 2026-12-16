// Package badgercache is a cache backend on an embedded Badger database, and
// the module that plugs it into an application:
//
//	app.New(rootPath, badgercache.NewModule())
//
// It lives outside the cache package so that an application which does not
// use Badger does not link it (issue #97).
package badgercache

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/cache"
	"path"
	"time"

	"github.com/dgraph-io/badger/v4"
)

// Cache is a cache.Cache on Badger.
type Cache struct {
	Conn   *badger.DB
	Prefix string
}

func (b *Cache) Has(str string) (bool, error) {
	key := b.Prefix + str
	_, err := b.Get(key)
	if err != nil {
		return false, nil
	}
	return err == nil, err
}

func (b *Cache) Get(str string) (interface{}, error) {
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
	if err != nil {
		return nil, err
	}

	decoded, err := cache.Decode(string(fromCache))
	if err != nil {
		return nil, err
	}

	return decoded[str], nil
}

func (b *Cache) Set(str string, value interface{}, ttl ...int) error {
	key := b.Prefix + str
	encoded, err := cache.Encode(cache.Entry{str: value})
	if err != nil {
		return err
	}

	// Handle expiry
	if len(ttl) > 0 {
		b.Conn.Update(func(txn *badger.Txn) error {
			e := badger.NewEntry([]byte(key), encoded).WithTTL(time.Second * time.Duration(ttl[0]))
			err = txn.SetEntry(e)
			return err
		})
	} else {
		b.Conn.Update(func(txn *badger.Txn) error {
			e := badger.NewEntry([]byte(key), encoded)
			err = txn.SetEntry(e)
			return err
		})
	}

	return nil
}

func (b *Cache) Forget(str string) error {
	key := b.Prefix + str
	return b.Conn.Update(func(txn *badger.Txn) error {
		return txn.Delete([]byte(key))
	})
}

func (b *Cache) EmptyByMatch(str string) error {
	opts := badger.DefaultIteratorOptions
	opts.PrefetchValues = false

	keysToDelete := make([][]byte, 0)

	err := b.Conn.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			item := it.Item()
			// KeyCopy, not Key: badger reuses the buffer behind Key() on the
			// next iteration, so the accumulated slice would hold aliases to
			// overwritten memory by the time it is used.
			k := item.KeyCopy(nil)
			match, err := path.Match(str, string(k))
			if err != nil {
				return err
			}
			if match {
				keysToDelete = append(keysToDelete, k)
			}
		}
		return nil
	})

	err = b.Conn.Update(func(txn *badger.Txn) error {
		for _, k := range keysToDelete {
			err := txn.Delete(k)
			if err != nil {
				return err
			}
		}
		return nil
	})

	return err
}

func (b *Cache) Flush() error {
	return b.EmptyByMatch("*")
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
