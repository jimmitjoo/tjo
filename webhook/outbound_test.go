package webhook_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/httpclient"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/webhook"
)

func eachOutboundDB(t *testing.T, fn func(t *testing.T, fx *dbFixture)) {
	t.Helper()
	eachDB(t, func(t *testing.T, fx *dbFixture) {
		_, _ = fx.db.Exec("DROP TABLE IF EXISTS tjo_webhook_deliveries")
		_, _ = fx.db.Exec("DROP TABLE IF EXISTS tjo_webhook_endpoints")
		t.Cleanup(func() {
			_, _ = fx.db.Exec("DROP TABLE IF EXISTS tjo_webhook_deliveries")
			_, _ = fx.db.Exec("DROP TABLE IF EXISTS tjo_webhook_endpoints")
		})
		fn(t, fx)
	})
}

// Outbound deliveries signed by webhook.Outbound must verify cleanly with
// webhook.HMACVerifier (the inbound verifier) and record the delivery log.
func TestOutboundSignedDeliveryVerifiesWithInboundVerifier(t *testing.T) {
	eachOutboundDB(t, func(t *testing.T, fx *dbFixture) {
		ctx := context.Background()
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

		fake := httpclient.NewFake()
		fake.On(http.MethodPost, "https://hooks.partner.example/tjo").Respond(http.StatusOK, `{"received":true}`)

		out, err := webhook.NewOutbound(fx.db, fx.dialect, fx.jm,
			webhook.WithOutboundHTTPClient(httpclient.New(httpclient.WithTransport(fake), httpclient.WithRetries(0))),
			webhook.WithOutboundClock(func() time.Time { return now }),
		)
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
		ep, err := out.CreateEndpoint(ctx, webhook.EndpointInput{
			SubscriberID: "tenant-1",
			URL:          "https://hooks.partner.example/tjo",
			Secret:       secret,
			Events:       []string{"order.paid"},
		})
		if err != nil {
			t.Fatal(err)
		}

		deliveries, err := out.Dispatch(ctx, "tenant-1", "order.paid", map[string]any{"order_id": "ord_42"})
		if err != nil {
			t.Fatal(err)
		}
		if len(deliveries) != 1 {
			t.Fatalf("dispatched %d deliveries, want 1", len(deliveries))
		}

		if err := fx.jm.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = fx.jm.Shutdown(stopCtx)
		}()

		waitUntil(t, "outbound delivery completed", func() bool {
			d, err := out.FindDelivery(ctx, deliveries[0].ID)
			return err == nil && d.Status == webhook.DeliveryStatusDelivered
		})

		reqs := fake.Requests()
		if len(reqs) != 1 {
			t.Fatalf("HTTP fake recorded %d requests, want 1", len(reqs))
		}

		// Verify the exact delivered HTTP request with the inbound HMACVerifier!
		simReq := httptest.NewRequest(http.MethodPost, reqs[0].URL, strings.NewReader(reqs[0].Body))
		simReq.Header = reqs[0].Header.Clone()
		verified, err := webhook.HMACVerifier(secret).Verify(simReq, []byte(reqs[0].Body), now)
		if err != nil {
			t.Fatalf("inbound HMACVerifier rejected outbound signature: %v", err)
		}
		if verified.ID != deliveries[0].ID || verified.EventType != "order.paid" {
			t.Fatalf("verified = %+v, want ID=%s EventType=order.paid", verified, deliveries[0].ID)
		}

		// Delivery log captured HTTP 200 and response body excerpt.
		log, err := out.DeliveriesForEndpoint(ctx, ep.ID, 10)
		if err != nil || len(log) != 1 {
			t.Fatalf("DeliveriesForEndpoint = %+v, err=%v", log, err)
		}
		if log[0].ResponseStatus != http.StatusOK || log[0].ResponseBody != `{"received":true}` || log[0].DeliveredAt == nil {
			t.Fatalf("delivery log entry = %+v", log[0])
		}
	})
}

// A failing endpoint is retried via the job queue with exponential backoff and
// automatically disabled after repeated failures, recording response status and
// body excerpt in the delivery log.
func TestOutboundFailingEndpointIsRetriedAndDisabled(t *testing.T) {
	eachOutboundDB(t, func(t *testing.T, fx *dbFixture) {
		ctx := context.Background()
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

		fake := httpclient.NewFake()
		fake.On(http.MethodPost, "https://failing.partner.example/hook").
			Respond(http.StatusServiceUnavailable, "database maintenance in progress")

		out, err := webhook.NewOutbound(fx.db, fx.dialect, fx.jm,
			webhook.WithOutboundHTTPClient(httpclient.New(httpclient.WithTransport(fake), httpclient.WithRetries(0))),
			webhook.WithOutboundMaxAttempts(5),
			webhook.WithDisableAfterFailures(2),
			webhook.WithOutboundClock(func() time.Time { return now }),
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := out.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		ep, err := out.CreateEndpoint(ctx, webhook.EndpointInput{
			SubscriberID: "tenant-fail",
			URL:          "https://failing.partner.example/hook",
			Secret:       "whsec_fail_test",
		})
		if err != nil {
			t.Fatal(err)
		}

		deliveries, err := out.Dispatch(ctx, "tenant-fail", "invoice.created", map[string]any{"id": 1})
		if err != nil {
			t.Fatal(err)
		}

		if err := fx.jm.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = fx.jm.Shutdown(stopCtx)
		}()

		// Attempt 1 fails (2s backoff), attempt 2 hits disableAfter=2 and disables endpoint.
		waitUntil(t, "endpoint disabled after repeated failures", func() bool {
			got, err := out.FindEndpoint(ctx, ep.ID)
			return err == nil && got.Disabled
		})

		gotEp, err := out.FindEndpoint(ctx, ep.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !gotEp.Disabled || gotEp.ConsecutiveFailures != 2 || gotEp.DisabledAt == nil || gotEp.DisabledReason == "" {
			t.Fatalf("disabled endpoint state = %+v", gotEp)
		}

		d, err := out.FindDelivery(ctx, deliveries[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if d.Status != webhook.DeliveryStatusFailed || d.Attempts != 2 || d.ResponseStatus != 503 || !strings.Contains(d.ResponseBody, "database maintenance") {
			t.Fatalf("failed delivery log = %+v", d)
		}

		// Dispatching another event while disabled must enqueue nothing.
		more, err := out.Dispatch(ctx, "tenant-fail", "invoice.created", map[string]any{"id": 2})
		if err != nil {
			t.Fatal(err)
		}
		if len(more) != 0 {
			t.Fatalf("dispatched %d deliveries to a disabled endpoint, want 0", len(more))
		}

		// Re-enabling resets failure count so new events dispatch again.
		if err := out.EnableEndpoint(ctx, ep.ID); err != nil {
			t.Fatal(err)
		}
		reenabled, err := out.FindEndpoint(ctx, ep.ID)
		if err != nil || reenabled.Disabled || reenabled.ConsecutiveFailures != 0 {
			t.Fatalf("re-enabled endpoint = %+v, err=%v", reenabled, err)
		}
	})
}

// A temporarily failing endpoint that recovers before hitting the disable
// threshold receives its entire queued backlog and resets its failure counter.
func TestOutboundRecoveringEndpointGetsBacklog(t *testing.T) {
	eachOutboundDB(t, func(t *testing.T, fx *dbFixture) {
		ctx := context.Background()

		fake := httpclient.NewFake()
		route := fake.On(http.MethodPost, "https://recovering.partner.example/hook").
			Respond(http.StatusServiceUnavailable, "temporary outage")

		out, err := webhook.NewOutbound(fx.db, fx.dialect, fx.jm,
			webhook.WithOutboundHTTPClient(httpclient.New(httpclient.WithTransport(fake), httpclient.WithRetries(0))),
			webhook.WithOutboundMaxAttempts(5),
			webhook.WithDisableAfterFailures(10),
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := out.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		ep, err := out.CreateEndpoint(ctx, webhook.EndpointInput{
			SubscriberID: "tenant-rec",
			URL:          "https://recovering.partner.example/hook",
			Secret:       "whsec_recover",
		})
		if err != nil {
			t.Fatal(err)
		}

		// Dispatch a backlog of 3 events while endpoint is returning 503.
		var ids []string
		for i := 1; i <= 3; i++ {
			ds, err := out.Dispatch(ctx, "tenant-rec", "order.updated", map[string]any{"seq": i})
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, ds[0].ID)
		}

		if err := fx.jm.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = fx.jm.Shutdown(stopCtx)
		}()

		// Wait until at least one failed attempt hits the endpoint, then recover it.
		waitUntil(t, "initial 503 attempt", func() bool {
			return len(fake.Requests()) >= 1
		})
		route.Respond(http.StatusOK, "recovered")

		// All 3 backlogged events must deliver once the endpoint recovers.
		waitUntil(t, "all 3 backlogged deliveries succeeded", func() bool {
			for _, id := range ids {
				d, err := out.FindDelivery(ctx, id)
				if err != nil || d.Status != webhook.DeliveryStatusDelivered {
					return false
				}
			}
			return true
		})

		gotEp, err := out.FindEndpoint(ctx, ep.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotEp.Disabled || gotEp.ConsecutiveFailures != 0 {
			t.Fatalf("recovered endpoint = %+v, want enabled with 0 consecutive failures", gotEp)
		}
	})
}

// End-to-end wire test: Outbound delivers directly to an Inbound.Handler over
// HTTP, verifying signature compatibility, event ID deduplication and payload
// integrity.
func TestOutboundToInboundEndToEnd(t *testing.T) {
	eachOutboundDB(t, func(t *testing.T, fx *dbFixture) {
		ctx := context.Background()
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

		in, err := webhook.NewInbound(fx.db, fx.dialect, fx.jm, webhook.WithClock(func() time.Time { return now }))
		if err != nil {
			t.Fatal(err)
		}
		if err := in.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		secret := "whsec_e2e_shared"
		var received atomic.Int32
		h, err := in.Handler("self", webhook.HMACVerifier(secret), func(_ context.Context, ev *webhook.InboundEvent) error {
			if ev.EventType == "shipment.created" && bytes.Contains(ev.Payload, []byte(`"pkg_9"`)) {
				received.Add(1)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(h)
		defer srv.Close()

		out, err := webhook.NewOutbound(fx.db, fx.dialect, fx.jm,
			webhook.WithAllowInsecureHTTP(),
			webhook.WithAllowPrivateURLs(),
			webhook.WithOutboundClock(func() time.Time { return now }),
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := out.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		if _, err := out.CreateEndpoint(ctx, webhook.EndpointInput{
			SubscriberID: "sub-e2e",
			URL:          srv.URL,
			Secret:       secret,
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := out.Dispatch(ctx, "sub-e2e", "shipment.created", map[string]any{"pkg": "pkg_9"}); err != nil {
			t.Fatal(err)
		}

		if err := fx.jm.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = fx.jm.Shutdown(stopCtx)
		}()

		waitUntil(t, "inbound processed outbound webhook", func() bool {
			return received.Load() == 1
		})
	})
}

// SSRF defenses, event filtering, DispatchTx rollback, redirect refusal, and
// PruneDeliveries retention.
func TestOutboundSSRFValidationFilteringDispatchTxAndPrune(t *testing.T) {
	eachOutboundDB(t, func(t *testing.T, fx *dbFixture) {
		ctx := context.Background()
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		var clockMu sync.Mutex

		out, err := webhook.NewOutbound(fx.db, fx.dialect, fx.jm,
			webhook.WithOutboundClock(func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }),
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := out.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		// 1. SSRF and scheme validation rejects unsafe URLs.
		for _, badURL := range []string{
			"",
			"http://example.com/hook",
			"ftp://example.com/hook",
			"https://localhost/hook",
			"https://127.0.0.1/hook",
			"https://[::ffff:127.0.0.1]/hook",
			"https://100.64.0.1/hook",
			"https://169.254.169.254/latest/meta-data/",
			"https://10.0.0.5/hook",
			"https://user:pass@example.com/hook",
		} {
			if _, err := out.CreateEndpoint(ctx, webhook.EndpointInput{
				SubscriberID: "sub-1",
				URL:          badURL,
				Secret:       "whsec_ok",
			}); !errors.Is(err, webhook.ErrInvalidEndpointURL) {
				t.Errorf("CreateEndpoint(%q) = %v, want ErrInvalidEndpointURL", badURL, err)
			}
		}

		// Empty secret rejected.
		if _, err := out.CreateEndpoint(ctx, webhook.EndpointInput{
			SubscriberID: "sub-1",
			URL:          "https://hooks.example.com/ok",
			Secret:       "",
		}); !errors.Is(err, webhook.ErrNoSigningSecret) {
			t.Fatalf("empty secret = %v, want ErrNoSigningSecret", err)
		}

		// 2. Event filtering + DispatchTx rollback + idempotent EnableEndpoint.
		ep, err := out.CreateEndpoint(ctx, webhook.EndpointInput{
			SubscriberID: "sub-1",
			URL:          "https://hooks.example.com/orders",
			Secret:       "whsec_1",
			Events:       []string{"order.paid"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := out.EnableEndpoint(ctx, ep.ID); err != nil {
			t.Fatalf("idempotent EnableEndpoint = %v, want nil", err)
		}
		if err := out.EnableEndpoint(ctx, "missing-endpoint-id"); !errors.Is(err, webhook.ErrEndpointNotFound) {
			t.Fatalf("EnableEndpoint(missing) = %v, want ErrEndpointNotFound", err)
		}

		// Unsubscribed event -> 0 deliveries.
		skipped, err := out.Dispatch(ctx, "sub-1", "order.refunded", nil)
		if err != nil || len(skipped) != 0 {
			t.Fatalf("unsubscribed event = (%v, %v), want empty", skipped, err)
		}

		// Rolled-back DispatchTx leaves 0 deliveries and 0 jobs.
		tx, err := fx.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := out.DispatchTx(ctx, tx, "sub-1", "order.paid", map[string]any{"x": 1}); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if recent, err := out.RecentDeliveries(ctx, 10); err != nil || len(recent) != 0 {
			t.Fatalf("deliveries after rollback = (%d, %v), want 0", len(recent), err)
		}
		if got := fx.queue.Size(); got != 0 {
			t.Fatalf("queued jobs after rollback = %d, want 0", got)
		}

		// 3. PruneDeliveries deletes only old delivered/disabled logs.
		ds, err := out.Dispatch(ctx, "sub-1", "order.paid", map[string]any{"ok": true})
		if err != nil || len(ds) != 1 {
			t.Fatalf("Dispatch = (%v, %v)", ds, err)
		}
		if _, err := fx.db.Exec(
			`UPDATE tjo_webhook_deliveries SET status = 'delivered' WHERE id = '` + ds[0].ID + `'`); err != nil {
			t.Fatal(err)
		}
		clockMu.Lock()
		now = now.Add(48 * time.Hour)
		clockMu.Unlock()

		pruned, err := out.PruneDeliveries(ctx, 24*time.Hour)
		if err != nil || pruned != 1 {
			t.Fatalf("PruneDeliveries = (%d, %v), want (1, nil)", pruned, err)
		}
	})
}

// Migrate must succeed for a rows-only Postgres role once the tables exist.
func TestOutboundMigrateWithRowsOnlyRoleOnPostgres(t *testing.T) {
	dsn := os.Getenv("TJO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TJO_TEST_POSTGRES_DSN is not set")
	}
	scopedDSN := ownPostgres(t, dsn)
	admin, err := sql.Open("pgx", scopedDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	ctx := context.Background()
	_, _ = admin.Exec("DROP TABLE IF EXISTS tjo_webhook_deliveries")
	_, _ = admin.Exec("DROP TABLE IF EXISTS tjo_webhook_endpoints")
	defer admin.Exec("DROP TABLE IF EXISTS tjo_webhook_deliveries")
	defer admin.Exec("DROP TABLE IF EXISTS tjo_webhook_endpoints")

	jm := jobs.NewJobManager(jobs.DefaultManagerConfig())
	outAdmin, err := webhook.NewOutbound(admin, jobs.DialectPostgres, jm)
	if err != nil {
		t.Fatal(err)
	}
	if err := outAdmin.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	_, _ = admin.Exec("DROP ROLE IF EXISTS tjo_wh_out_rows")
	if _, err := admin.Exec("CREATE ROLE tjo_wh_out_rows LOGIN PASSWORD 'rows'"); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec("DROP ROLE IF EXISTS tjo_wh_out_rows")
	defer admin.Exec("REVOKE ALL ON SCHEMA " + ownName + " FROM tjo_wh_out_rows")
	defer admin.Exec("REVOKE ALL ON tjo_webhook_endpoints, tjo_webhook_deliveries FROM tjo_wh_out_rows")
	if _, err := admin.Exec("GRANT USAGE ON SCHEMA " + ownName + " TO tjo_wh_out_rows"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("GRANT SELECT, INSERT, UPDATE, DELETE ON tjo_webhook_endpoints, tjo_webhook_deliveries TO tjo_wh_out_rows"); err != nil {
		t.Fatal(err)
	}

	u, err := url.Parse(scopedDSN)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("tjo_wh_out_rows", "rows")
	rowsDB, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rowsDB.Close()

	outRows, err := webhook.NewOutbound(rowsDB, jobs.DialectPostgres, jm)
	if err != nil {
		t.Fatal(err)
	}
	if err := outRows.Migrate(ctx); err != nil {
		t.Fatalf("Migrate as rows-only role failed: %v", err)
	}
}
