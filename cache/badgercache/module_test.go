package badgercache

import (
	"context"
	"testing"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/config"
	"github.com/robfig/cron/v3"
)

func newApp(t *testing.T, cache string) *tjo.Tjo {
	t.Helper()

	app := &tjo.Tjo{
		RootPath:   t.TempDir(),
		Config:     &config.Config{},
		Data:       tjo.NewDataService(),
		Background: &tjo.BackgroundService{Scheduler: cron.New()},
	}
	app.Config.App.Cache = cache
	return app
}

func TestModuleProvidesAWorkingCacheAndItsGarbageCollection(t *testing.T) {
	app := newApp(t, "badger")
	m := NewModule()

	if err := m.Initialize(app); err != nil {
		t.Fatal(err)
	}

	if app.Data.Cache == nil {
		t.Fatal("CACHE=badger and the module set no cache")
	}
	if err := app.Data.Cache.Set("answer", 42); err != nil {
		t.Fatal(err)
	}
	if got, err := app.Data.Cache.Get("answer"); err != nil || got != 42 {
		t.Errorf("Get = %v, %v; want 42", got, err)
	}

	// The core scheduled this before the cache became a module. Losing it in
	// the move would fill the disk slowly and silently, as it once did (#11).
	if n := len(app.Background.Scheduler.Entries()); n != 1 {
		t.Errorf("%d scheduled jobs, want the daily garbage collection", n)
	}

	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !m.db.IsClosed() {
		t.Error("the database is still open after Shutdown")
	}
}

func TestModuleDoesNothingForAnotherCache(t *testing.T) {
	app := newApp(t, "redis")
	m := NewModule()

	if err := m.Initialize(app); err != nil {
		t.Fatal(err)
	}
	if app.Data.Cache != nil {
		t.Error("CACHE=redis and the badger module set a cache")
	}
	if err := m.Shutdown(context.Background()); err != nil {
		t.Errorf("Shutdown with nothing open: %v", err)
	}
}

func TestModuleRejectsAnythingButTheApplication(t *testing.T) {
	if err := NewModule().Initialize("not an application"); err == nil {
		t.Error("Initialize accepted a string")
	}
}
