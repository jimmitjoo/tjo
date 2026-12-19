package events_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/events"
	"github.com/jimmitjoo/tjo/jobs"
	_ "modernc.org/sqlite"
)

// Regression (#366): queued listeners must enqueue on the JobManager's
// DefaultQueue (both via Dispatch and DispatchTx) rather than hardcoding
// "default".
func TestQueuedListenerUsesManagersDefaultQueue(t *testing.T) {
	t.Run("Dispatch on MemoryQueue", func(t *testing.T) {
		cfg := jobs.DefaultManagerConfig()
		cfg.DefaultQueue = "main"
		cfg.DefaultWorkers = 1
		jm := jobs.NewJobManager(cfg)
		d := events.New(jm)

		ran := make(chan string, 1)
		events.ListenQueued(d, "receipt", func(_ context.Context, e OrderPaid) error {
			ran <- e.OrderID
			return nil
		})
		if err := jm.Start(); err != nil {
			t.Fatal(err)
		}
		defer jm.Shutdown(context.Background())

		if err := events.Dispatch(context.Background(), d, OrderPaid{OrderID: "o-mem"}); err != nil {
			t.Fatal(err)
		}

		select {
		case got := <-ran:
			if got != "o-mem" {
				t.Fatalf("got order %q, want o-mem", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("queued listener never ran; queue stats: %+v", jm.GetQueueStats())
		}
	})

	t.Run("DispatchTx on SQLQueue", func(t *testing.T) {
		db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "events.db")+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })

		ctx := context.Background()
		mainQueue := jobs.NewSQLQueue(db, "main", jobs.DialectSQLite)
		if err := mainQueue.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		cfg := jobs.DefaultManagerConfig()
		cfg.DefaultQueue = "main"
		cfg.DefaultWorkers = 1
		cfg.NewQueue = func(name string) jobs.Queue {
			if name == "main" {
				return mainQueue
			}
			return jobs.NewSQLQueue(db, name, jobs.DialectSQLite)
		}
		jm := jobs.NewJobManager(cfg)
		d := events.New(jm)

		ran := make(chan string, 1)
		events.ListenQueued(d, "receipt-tx", func(_ context.Context, e OrderPaid) error {
			ran <- e.OrderID
			return nil
		})
		if err := jm.Start(); err != nil {
			t.Fatal(err)
		}
		defer jm.Shutdown(context.Background())

		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := events.DispatchTx(ctx, tx, d, OrderPaid{OrderID: "o-tx"}); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		select {
		case got := <-ran:
			if got != "o-tx" {
				t.Fatalf("got order %q, want o-tx", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("queued listener never ran after DispatchTx; queue stats: %+v", jm.GetQueueStats())
		}
	})
}
