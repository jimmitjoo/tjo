package notify_test

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/notify"
	_ "modernc.org/sqlite"
)

// Regression (#494): Notifier.Queue must enqueue on JobManager's configured
// DefaultQueue instead of hardcoding "default", so workers polling a custom
// queue name deliver queued notifications.
func TestQueueUsesJobManagersDefaultQueue(t *testing.T) {
	t.Run("custom DefaultQueue on MemoryQueue", func(t *testing.T) {
		delivered := make(chan string, 1)
		hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			delivered <- r.Method
			w.WriteHeader(http.StatusOK)
		}))
		defer hook.Close()

		cfg := jobs.DefaultManagerConfig()
		cfg.DefaultQueue = "notifications"
		cfg.DefaultWorkers = 1
		jm := jobs.NewJobManager(cfg)

		app := &tjo.Tjo{
			Background: &tjo.BackgroundService{Jobs: jm},
		}
		n := notify.New(app, notify.WithAllowPrivateURLs())
		notify.Register[webhookOnly](n)

		if err := jm.Start(); err != nil {
			t.Fatal(err)
		}
		defer jm.Shutdown(context.Background())

		if err := n.Queue(context.Background(), ada, webhookOnly{URL: hook.URL}); err != nil {
			t.Fatalf("Queue: %v", err)
		}

		select {
		case got := <-delivered:
			if got != http.MethodPost {
				t.Fatalf("webhook method = %q, want POST", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("queued notification never delivered on custom DefaultQueue; queue stats: %+v", jm.GetQueueStats())
		}

		if stats := jm.GetQueueStats(); stats != nil {
			if _, stray := stats["default"]; stray {
				t.Fatalf("Queue created stray \"default\" queue when DefaultQueue was \"notifications\": %+v", stats)
			}
		}
	})

	t.Run("custom DefaultQueue on SQLQueue", func(t *testing.T) {
		db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "notify-queue.db")+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })

		ctx := context.Background()
		customQ := jobs.NewSQLQueue(db, "notifications", jobs.DialectSQLite)
		if err := customQ.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		delivered := make(chan string, 1)
		hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			delivered <- r.Method
			w.WriteHeader(http.StatusOK)
		}))
		defer hook.Close()

		cfg := jobs.DefaultManagerConfig()
		cfg.DefaultQueue = "notifications"
		cfg.DefaultWorkers = 1
		cfg.NewQueue = func(name string) jobs.Queue {
			if name == "notifications" {
				return customQ
			}
			return jobs.NewSQLQueue(db, name, jobs.DialectSQLite)
		}
		jm := jobs.NewJobManager(cfg)

		app := &tjo.Tjo{
			Background: &tjo.BackgroundService{Jobs: jm},
		}
		n := notify.New(app, notify.WithAllowPrivateURLs())
		notify.Register[webhookOnly](n)

		if err := jm.Start(); err != nil {
			t.Fatal(err)
		}
		defer jm.Shutdown(context.Background())

		if err := n.Queue(ctx, ada, webhookOnly{URL: hook.URL}); err != nil {
			t.Fatalf("Queue: %v", err)
		}

		select {
		case got := <-delivered:
			if got != http.MethodPost {
				t.Fatalf("webhook method = %q, want POST", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("queued notification never delivered on SQLQueue DefaultQueue; queue stats: %+v", jm.GetQueueStats())
		}
	})
}

type webhookOnly struct {
	URL string `json:"url"`
}

func (webhookOnly) Channels(notify.Recipient) []string { return []string{notify.Webhook} }
func (w webhookOnly) ToWebhook(context.Context, notify.Recipient) (string, any) {
	return w.URL, map[string]any{"event": "ping"}
}
