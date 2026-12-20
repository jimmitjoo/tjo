package webhook_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/webhook"
)

var queueDialects = map[testdb.Kind]jobs.Dialect{
	testdb.KindPostgres: jobs.DialectPostgres,
	testdb.KindMySQL:    jobs.DialectMySQL,
	testdb.KindSQLite:   jobs.DialectSQLite,
}

// queuedOn reports how many jobs each queue holds in tjo_jobs.
func queuedOn(t *testing.T, e testdb.Engine, fn func(t *testing.T, fx *dbFixture)) map[string]int {
	t.Helper()
	db := e.Open(t)
	dialect := queueDialects[e.Kind]
	if err := jobs.NewSQLQueue(db, "hooks", dialect).Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	cfg := jobs.DefaultManagerConfig()
	cfg.DefaultQueue = "hooks"
	cfg.MaxQueueSize = 0
	cfg.NewQueue = func(name string) jobs.Queue { return jobs.NewSQLQueue(db, name, dialect) }
	fn(t, &dbFixture{db: db, dialect: dialect, jm: jobs.NewJobManager(cfg)})

	rows, err := db.Query(`SELECT queue FROM tjo_jobs`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]int{}
	for rows.Next() {
		var q string
		if err := rows.Scan(&q); err != nil {
			t.Fatal(err)
		}
		got[q]++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// Without WithQueue, an inbound webhook's processing job goes to the job
// manager's default queue, which is the one its workers run (#588).
func TestInboundWithoutWithQueueUsesTheManagersDefaultQueue(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		got := queuedOn(t, e, func(t *testing.T, fx *dbFixture) {
			ctx := context.Background()
			now := time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC)
			in, err := webhook.NewInbound(fx.db, fx.dialect, fx.jm, webhook.WithClock(func() time.Time { return now }))
			if err != nil {
				t.Fatal(err)
			}
			if err := in.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			h, err := in.Handler("stripe", webhook.StripeVerifier("whsec_q"), func(context.Context, *webhook.InboundEvent) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			body := []byte(`{"id":"evt_q_1","type":"payment_intent.succeeded"}`)
			req := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", bytes.NewReader(body))
			req.Header.Set("Stripe-Signature", webhook.SignStripe(body, "whsec_q", now))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("delivery status = %d, want 202: %s", rec.Code, rec.Body)
			}
		})
		if len(got) != 1 || got["hooks"] != 1 {
			t.Errorf("jobs by queue = %v, want map[hooks:1]", got)
		}
	})
}

// Without WithOutboundQueue, an outbound delivery job goes to the job
// manager's default queue (#588).
func TestOutboundWithoutWithOutboundQueueUsesTheManagersDefaultQueue(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		got := queuedOn(t, e, func(t *testing.T, fx *dbFixture) {
			ctx := context.Background()
			out, err := webhook.NewOutbound(fx.db, fx.dialect, fx.jm)
			if err != nil {
				t.Fatal(err)
			}
			if err := out.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			secret, err := webhook.GenerateSecret()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := out.CreateEndpoint(ctx, webhook.EndpointInput{
				SubscriberID: "tenant-q",
				URL:          "https://hooks.partner.example/q",
				Secret:       secret,
				Events:       []string{"order.paid"},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := out.Dispatch(ctx, "tenant-q", "order.paid", map[string]any{"order_id": "ord_q"}); err != nil {
				t.Fatal(err)
			}
		})
		if len(got) != 1 || got["hooks"] != 1 {
			t.Errorf("jobs by queue = %v, want map[hooks:1]", got)
		}
	})
}
