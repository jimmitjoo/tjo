package badgercache

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/dgraph-io/badger/v4"
	"github.com/jimmitjoo/tjo"
)

// Module makes badger the application's cache when CACHE=badger:
//
//	app.New(root, badgercache.NewModule())
//
// The core used to open the database itself, which is why an application with
// no cache at all linked badger (#97).
type Module struct {
	db *badger.DB
}

// NewModule returns the module to pass to tjo.New.
func NewModule() *Module { return &Module{} }

// Name identifies the module in the registry.
func (*Module) Name() string { return "badgercache" }

// Initialize opens the database under <root>/tmp/badger and schedules its
// daily value-log garbage collection, when CACHE=badger. With any other
// setting it does nothing, so the same binary runs with a different cache.
//
// It asserts the concrete type because this package is part of the framework's
// own Go module, and so is always the version of the application it is handed.
func (m *Module) Initialize(app any) error {
	g, ok := app.(*tjo.Tjo)
	if !ok {
		return fmt.Errorf("badgercache: Initialize was given %T, not *tjo.Tjo", app)
	}
	if g.Config.App.Cache != "badger" {
		return nil
	}

	db, err := badger.Open(badger.DefaultOptions(filepath.Join(g.RootPath, "tmp", "badger")))
	if err != nil {
		return fmt.Errorf("badgercache: open: %w", err)
	}
	m.db = db
	g.Data.Cache = &Cache{Conn: db}

	// Without this badger never reclaims value-log space.
	if _, err := g.Background.Scheduler.AddFunc("@daily", func() { _ = db.RunValueLogGC(0.7) }); err != nil {
		return fmt.Errorf("badgercache: schedule garbage collection: %w", err)
	}
	return nil
}

// Shutdown closes the database.
func (m *Module) Shutdown(context.Context) error {
	if m.db == nil {
		return nil
	}
	return m.db.Close()
}
