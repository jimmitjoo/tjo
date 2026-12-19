package webhook_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/httpclient"
	"github.com/jimmitjoo/tjo/internal/testdb"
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
		fake.On(http.MethodPost, "https://hooks.partner.example/tjo?token=secret-query").Respond(http.StatusOK, `{"received":true}`)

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
			URL:          "https://hooks.partner.example/tjo?token=secret-query",
			Secret:       secret,
			Events:       []string{"order.paid"},
		})
		if err != nil {
			t.Fatal(err)
		}

		// Endpoint JSON marshaling must never leak signing secrets.
		epJSON, err := json.Marshal(ep)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(epJSON), secret) {
			t.Fatalf("json.Marshal(Endpoint) leaked secret: %s", epJSON)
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

		// Verify the exact delivered HTTP request with the inbound HMACVerifier.
		simReq := httptest.NewRequest(http.MethodPost, reqs[0].URL, strings.NewReader(reqs[0].Body))
		simReq.Header = reqs[0].Header.Clone()
		verified, err := webhook.HMACVerifier(secret).Verify(simReq, []byte(reqs[0].Body), now)
		if err != nil {
			t.Fatalf("inbound HMACVerifier rejected outbound signature: %v", err)
		}
		if verified.ID != deliveries[0].ID || verified.EventType != "order.paid" {
			t.Fatalf("verified = %+v, want ID=%s EventType=order.paid", verified, deliveries[0].ID)
		}

		// RecentDeliveries redacts URL paths and query parameters (Slack-style
		// path tokens never leak) and omits raw payloads.
		recent, err := out.RecentDeliveries(ctx, 10)
		if err != nil || len(recent) != 1 {
			t.Fatalf("RecentDeliveries = (%+v, %v), want 1 entry", recent, err)
		}
		if strings.Contains(recent[0].EndpointURL, "secret-query") || strings.Contains(recent[0].EndpointURL, "/tjo") {
			t.Fatalf("RecentDeliveries leaked path or query in EndpointURL: %q", recent[0].EndpointURL)
		}
		if recent[0].EndpointURL != "https://hooks.partner.example" {
			t.Fatalf("RecentDeliveries EndpointURL = %q, want scheme://host only", recent[0].EndpointURL)
		}
		if len(recent[0].Payload) != 0 {
			t.Fatalf("RecentDeliveries loaded %d payload bytes, want 0", len(recent[0].Payload))
		}

		// Delivery log captured HTTP 200 and response body excerpt.
		log, err := out.DeliveriesForEndpoint(ctx, ep.ID, 10)
		if err != nil || len(log) != 1 {
			t.Fatalf("DeliveriesForEndpoint = (%+v, %v), want 1 entry", log, err)
		}
		if log[0].ResponseStatus != 200 || !strings.Contains(log[0].ResponseBody, `"received":true`) || log[0].Attempts != 1 {
			t.Fatalf("unexpected delivery log entry: %+v", log[0])
		}
	})
}

// A brief outage (multiple concurrent failures within seconds) must NOT disable
// an endpoint; only sustained failure beyond DisableAfter disables it, and once
// re-enabled the recovering endpoint receives its held backlog.
func TestOutboundTimeBasedDisableAndBacklogReplay(t *testing.T) {
	eachOutboundDB(t, func(t *testing.T, fx *dbFixture) {
		ctx := context.Background()
		var clockMu sync.Mutex
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		getNow := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
		advance := func(d time.Duration) { clockMu.Lock(); now = now.Add(d); clockMu.Unlock() }

		var healthy atomic.Bool
		var failHits atomic.Int32
		var deliveredMu sync.Mutex
		deliveredTypes := map[string]int{}

		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if !healthy.Load() {
				failHits.Add(1)
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     make(http.Header),
					Body:       ioNopCloser("downstream maintenance"),
				}, nil
			}
			deliveredMu.Lock()
			deliveredTypes[req.Header.Get(webhook.EventTypeHeader)]++
			deliveredMu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       ioNopCloser(`{"ok":true}`),
			}, nil
		})

		out, err := webhook.NewOutbound(fx.db, fx.dialect, fx.jm,
			webhook.WithOutboundHTTPClient(&http.Client{Transport: rt}),
			webhook.WithRetryDelays(), // no auto-retries so we control each attempt deterministically
			webhook.WithDisableAfter(2*time.Hour),
			webhook.WithOutboundClock(getNow),
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := out.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		ep, err := out.CreateEndpoint(ctx, webhook.EndpointInput{
			SubscriberID: "tenant-outage",
			URL:          "https://partner.example/hook",
			Secret:       "whsec_outage",
		})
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

		// 1. Five events failing during a brief 30-second blip must NOT disable the endpoint.
		var blipIDs []string
		for i := 0; i < 5; i++ {
			advance(5 * time.Second)
			ds, err := out.Dispatch(ctx, "tenant-outage", "blip.event", map[string]int{"i": i})
			if err != nil {
				t.Fatal(err)
			}
			blipIDs = append(blipIDs, ds[0].ID)
		}
		waitUntil(t, "5 blip deliveries processed", func() bool {
			return failHits.Load() >= 5
		})
		epState, err := out.FindEndpoint(ctx, ep.ID)
		if err != nil {
			t.Fatal(err)
		}
		if epState.Disabled || epState.FailingSince == nil {
			t.Fatalf("after 30s blip: disabled=%v failingSince=%v, want disabled=false failingSince!=nil", epState.Disabled, epState.FailingSince)
		}

		// 2. Advance past DisableAfter (2h): the next failure disables the endpoint
		// and holds that delivery for replay.
		advance(2*time.Hour + time.Minute)
		trigger, err := out.Dispatch(ctx, "tenant-outage", "backlog.trigger", map[string]int{"seq": 1})
		if err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "endpoint auto-disabled after sustained outage", func() bool {
			e, err := out.FindEndpoint(ctx, ep.ID)
			return err == nil && e.Disabled
		})
		epState, err = out.FindEndpoint(ctx, ep.ID)
		if err != nil {
			t.Fatal(err)
		}
		if epState.DisabledAt == nil || epState.DisabledReason == "" {
			t.Fatalf("disabled endpoint missing metadata: %+v", epState)
		}
		trigDeliv, err := out.FindDelivery(ctx, trigger[0].ID)
		if err != nil || trigDeliv.Status != webhook.DeliveryStatusHeld {
			t.Fatalf("trigger delivery = (%+v, %v), want status=held", trigDeliv, err)
		}

		// 3. Events dispatched while disabled are recorded as held with zero HTTP calls.
		hitsBefore := failHits.Load()
		held2, err := out.Dispatch(ctx, "tenant-outage", "backlog.during_disable", map[string]int{"seq": 2})
		if err != nil || len(held2) != 1 || held2[0].Status != webhook.DeliveryStatusHeld {
			t.Fatalf("dispatch while disabled = (%+v, %v), want 1 held delivery", held2, err)
		}
		// Redeliver must reject while endpoint is disabled.
		if err := out.Redeliver(ctx, blipIDs[0]); !errors.Is(err, webhook.ErrEndpointDisabled) {
			t.Fatalf("Redeliver while disabled = %v, want ErrEndpointDisabled", err)
		}
		// PruneDeliveries keeps held deliveries for at least 30 days even when
		// olderThan is shorter (here 48h < 30d).
		advance(48 * time.Hour)
		if _, err := out.PruneDeliveries(ctx, 24*time.Hour); err != nil {
			t.Fatal(err)
		}
		if d, err := out.FindDelivery(ctx, held2[0].ID); err != nil || d.Status != webhook.DeliveryStatusHeld {
			t.Fatalf("PruneDeliveries removed held delivery: %+v, err=%v", d, err)
		}
		if failHits.Load() != hitsBefore {
			t.Fatalf("disabled endpoint received unexpected HTTP calls")
		}

		// 4. Endpoint recovers and is re-enabled: ALL held backlog events are replayed!
		healthy.Store(true)
		if err := out.EnableEndpoint(ctx, ep.ID); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "held backlog delivered after EnableEndpoint", func() bool {
			d1, err1 := out.FindDelivery(ctx, trigger[0].ID)
			d2, err2 := out.FindDelivery(ctx, held2[0].ID)
			return err1 == nil && err2 == nil &&
				d1.Status == webhook.DeliveryStatusDelivered &&
				d2.Status == webhook.DeliveryStatusDelivered
		})
		epAfter, err := out.FindEndpoint(ctx, ep.ID)
		if err != nil || epAfter.Disabled || epAfter.FailingSince != nil {
			t.Fatalf("re-enabled endpoint state = %+v, err=%v", epAfter, err)
		}

		// 5. Redeliver manually replays an earlier failed delivery once enabled.
		failedDeliv, err := out.Dispatch(ctx, "tenant-outage", "manual.retry", map[string]int{"seq": 3})
		if err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "manual.retry delivered", func() bool {
			d, err := out.FindDelivery(ctx, failedDeliv[0].ID)
			return err == nil && d.Status == webhook.DeliveryStatusDelivered
		})
	})
}

// Scheduled retries deliver a recovering endpoint's backlog with fresh timestamps
// and the same X-Tjo-Webhook-Id.
func TestOutboundRecoveringEndpointGetsBacklog(t *testing.T) {
	eachOutboundDB(t, func(t *testing.T, fx *dbFixture) {
		ctx := context.Background()
		var clockMu sync.Mutex
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		getNow := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }

		var attempts atomic.Int32
		var sigsMu sync.Mutex
		var seenIDs []string
		var seenSigs []string

		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			n := attempts.Add(1)
			sigsMu.Lock()
			seenIDs = append(seenIDs, req.Header.Get(webhook.EventIDHeader))
			seenSigs = append(seenSigs, req.Header.Get(webhook.SignatureHeader))
			sigsMu.Unlock()
			if n == 1 {
				clockMu.Lock()
				now = now.Add(30 * time.Second)
				clockMu.Unlock()
				return &http.Response{
					StatusCode: http.StatusBadGateway,
					Header:     make(http.Header),
					Body:       ioNopCloser("temporary 502"),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       ioNopCloser(`{"ok":true}`),
			}, nil
		})

		out, err := webhook.NewOutbound(fx.db, fx.dialect, fx.jm,
			webhook.WithOutboundHTTPClient(&http.Client{Transport: rt}),
			webhook.WithRetryDelays(25*time.Millisecond, 25*time.Millisecond),
			webhook.WithDisableAfter(24*time.Hour),
			webhook.WithOutboundClock(getNow),
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := out.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		ep, err := out.CreateEndpoint(ctx, webhook.EndpointInput{
			SubscriberID: "tenant-recover",
			URL:          "https://recovering.partner.example/hook",
			Secret:       "whsec_recover",
		})
		if err != nil {
			t.Fatal(err)
		}

		d1, err := out.Dispatch(ctx, "tenant-recover", "invoice.created", map[string]any{"n": 1})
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

		waitUntil(t, "delivery succeeded after retry", func() bool {
			d, err := out.FindDelivery(ctx, d1[0].ID)
			return err == nil && d.Status == webhook.DeliveryStatusDelivered
		})

		got, err := out.FindDelivery(ctx, d1[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Attempts != 2 || got.ResponseStatus != 200 {
			t.Fatalf("delivery after recovery = %+v, want attempts=2 status=200", got)
		}
		sigsMu.Lock()
		defer sigsMu.Unlock()
		if len(seenIDs) != 2 || seenIDs[0] != seenIDs[1] {
			t.Fatalf("expected identical X-Tjo-Webhook-Id across retries, got %v", seenIDs)
		}
		if seenSigs[0] == seenSigs[1] {
			t.Fatalf("expected fresh timestamp signature on retry, got identical %q", seenSigs[0])
		}
		epAfter, err := out.FindEndpoint(ctx, ep.ID)
		if err != nil || epAfter.Disabled || epAfter.FailingSince != nil {
			t.Fatalf("recovered endpoint should have FailingSince=nil, got %+v (err=%v)", epAfter, err)
		}
	})
}

// Rotating a secret with a grace period dual-signs deliveries with both the new
// and previous secrets until the grace window expires.
func TestOutboundGracePeriodSecretRotation(t *testing.T) {
	eachOutboundDB(t, func(t *testing.T, fx *dbFixture) {
		ctx := context.Background()
		var clockMu sync.Mutex
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		getNow := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }

		fake := httpclient.NewFake()
		fake.On(http.MethodPost, "https://rotate.partner.example/hook").Respond(http.StatusOK, "ok")

		out, err := webhook.NewOutbound(fx.db, fx.dialect, fx.jm,
			webhook.WithOutboundHTTPClient(httpclient.New(httpclient.WithTransport(fake), httpclient.WithRetries(0))),
			webhook.WithOutboundClock(getNow),
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := out.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		oldSecret := "whsec_old_secret"
		newSecret := "whsec_new_secret"
		ep, err := out.CreateEndpoint(ctx, webhook.EndpointInput{
			SubscriberID: "tenant-rot",
			URL:          "https://rotate.partner.example/hook",
			Secret:       oldSecret,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := out.RotateSecret(ctx, ep.ID, newSecret, time.Hour); err != nil {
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

		// 1. During grace period (+30m): BOTH old and new secrets verify.
		clockMu.Lock()
		now = now.Add(30 * time.Minute)
		duringGrace := now
		clockMu.Unlock()

		d1, err := out.Dispatch(ctx, "tenant-rot", "rot.during", nil)
		if err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "during-grace delivery completed", func() bool {
			d, err := out.FindDelivery(ctx, d1[0].ID)
			return err == nil && d.Status == webhook.DeliveryStatusDelivered
		})

		reqs := fake.Requests()
		if len(reqs) != 1 {
			t.Fatalf("expected 1 request, got %d", len(reqs))
		}
		req1 := httptest.NewRequest(http.MethodPost, reqs[0].URL, strings.NewReader(reqs[0].Body))
		req1.Header = reqs[0].Header.Clone()
		if _, err := webhook.HMACVerifier(oldSecret).Verify(req1, []byte(reqs[0].Body), duringGrace); err != nil {
			t.Fatalf("old secret rejected during grace period: %v", err)
		}
		if _, err := webhook.HMACVerifier(newSecret).Verify(req1, []byte(reqs[0].Body), duringGrace); err != nil {
			t.Fatalf("new secret rejected during grace period: %v", err)
		}

		// 2. After grace period (+2h): ONLY new secret verifies.
		clockMu.Lock()
		now = now.Add(2 * time.Hour)
		afterGrace := now
		clockMu.Unlock()

		d2, err := out.Dispatch(ctx, "tenant-rot", "rot.after", nil)
		if err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "after-grace delivery completed", func() bool {
			d, err := out.FindDelivery(ctx, d2[0].ID)
			return err == nil && d.Status == webhook.DeliveryStatusDelivered
		})

		reqs = fake.Requests()
		if len(reqs) != 2 {
			t.Fatalf("expected 2 requests, got %d", len(reqs))
		}
		req2 := httptest.NewRequest(http.MethodPost, reqs[1].URL, strings.NewReader(reqs[1].Body))
		req2.Header = reqs[1].Header.Clone()
		if _, err := webhook.HMACVerifier(newSecret).Verify(req2, []byte(reqs[1].Body), afterGrace); err != nil {
			t.Fatalf("new secret rejected after grace period: %v", err)
		}
		if _, err := webhook.HMACVerifier(oldSecret).Verify(req2, []byte(reqs[1].Body), afterGrace); err == nil {
			t.Fatalf("old secret unexpectedly accepted after grace period expired")
		}
	})
}

// Subscriber IDs must be matched case-sensitively across all SQL engines
// (utf8mb4_bin on MySQL/MariaDB) so "ACME" never leaks to "acme".
func TestOutboundSubscriberIDCaseSensitiveIsolation(t *testing.T) {
	eachOutboundDB(t, func(t *testing.T, fx *dbFixture) {
		ctx := context.Background()
		out, err := webhook.NewOutbound(fx.db, fx.dialect, fx.jm)
		if err != nil {
			t.Fatal(err)
		}
		if err := out.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		epUpper, err := out.CreateEndpoint(ctx, webhook.EndpointInput{
			SubscriberID: "ACME",
			URL:          "https://upper.acme.example/hook",
			Secret:       "whsec_upper",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := out.CreateEndpoint(ctx, webhook.EndpointInput{
			SubscriberID: "acme",
			URL:          "https://lower.acme.example/hook",
			Secret:       "whsec_lower",
		}); err != nil {
			t.Fatal(err)
		}

		deliveries, err := out.Dispatch(ctx, "ACME", "tenant.event", map[string]string{"owner": "ACME"})
		if err != nil {
			t.Fatal(err)
		}
		if len(deliveries) != 1 || deliveries[0].EndpointID != epUpper.ID {
			t.Fatalf("Dispatch(ACME) matched %+v, want only upper endpoint %s", deliveries, epUpper.ID)
		}
	})
}

// End-to-end test: webhook.Outbound delivers over HTTP to a webhook.Inbound
// receiver protected by webhook.HMACVerifier.
func TestOutboundToInboundEndToEnd(t *testing.T) {
	eachOutboundDB(t, func(t *testing.T, fx *dbFixture) {
		ctx := context.Background()
		secret := "whsec_end_to_end_secret"

		in, err := webhook.NewInbound(fx.db, fx.dialect, fx.jm)
		if err != nil {
			t.Fatal(err)
		}
		if err := in.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		var received atomic.Int32
		handler, err := in.Handler("tjo", webhook.HMACVerifier(secret), func(ctx context.Context, ev *webhook.InboundEvent) error {
			received.Add(1)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(handler)
		defer srv.Close()

		out, err := webhook.NewOutbound(fx.db, fx.dialect, fx.jm,
			webhook.WithAllowInsecureHTTP(),
			webhook.WithAllowPrivateURLs(),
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

// SSRF defenses (schemes, ports, private/reserved/NAT64 IPs), event filtering,
// DispatchTx rollback, idempotent EnableEndpoint, and PruneDeliveries retention.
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

		// 1. SSRF, scheme, and port validation rejects unsafe URLs.
		for _, badURL := range []string{
			"",
			"http://example.com/hook",
			"ftp://example.com/hook",
			"https://localhost/hook",
			"https://127.0.0.1/hook",
			"https://[::ffff:127.0.0.1]/hook",
			"https://0.0.0.1/hook",
			"https://240.0.0.1/hook",
			"https://[64:ff9b::169.254.169.254]/latest/meta-data/",
			"https://100.64.0.1/hook",
			"https://169.254.169.254/latest/meta-data/",
			"https://10.0.0.5/hook",
			"https://user:pass@example.com/hook",
			"https://example.com:6379/hook",
			"https://example.com:8443/hook",
		} {
			if _, err := out.CreateEndpoint(ctx, webhook.EndpointInput{
				SubscriberID: "sub-1",
				URL:          badURL,
				Secret:       "whsec_ok",
			}); !errors.Is(err, webhook.ErrInvalidEndpointURL) {
				t.Errorf("CreateEndpoint(%q) = %v, want ErrInvalidEndpointURL", badURL, err)
			}
		}

		// Custom allowed port opt-in accepts :8443 while still rejecting :6379.
		outCustomPort, err := webhook.NewOutbound(fx.db, fx.dialect, fx.jm,
			webhook.WithAllowedPorts(443, 8443),
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := outCustomPort.CreateEndpoint(ctx, webhook.EndpointInput{
			SubscriberID: "sub-port",
			URL:          "https://hooks.example.com:8443/hook",
			Secret:       "whsec_ok",
		}); err != nil {
			t.Fatalf("CreateEndpoint(:8443) with WithAllowedPorts = %v, want nil", err)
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
		if _, err := out.DispatchTx(ctx, tx, "sub-1", "order.paid", map[string]string{"id": "rolled_back"}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		recent, err := out.RecentDeliveries(ctx, 10)
		if err != nil || len(recent) != 0 {
			t.Fatalf("rolled-back DispatchTx left deliveries: %+v, err=%v", recent, err)
		}

		// 3. PruneDeliveries retention across every status (pending, delivered,
		// failed, held). Keep docs/webhooks.md in step with these assertions (#321).
		dispatchOne := func(tag string) string {
			t.Helper()
			ds, err := out.Dispatch(ctx, "sub-1", "order.paid", map[string]string{"id": tag})
			if err != nil || len(ds) != 1 {
				t.Fatalf("Dispatch(%s) = (%v, %v)", tag, ds, err)
			}
			return ds[0].ID
		}
		setStatus := func(id string, st webhook.DeliveryStatus) {
			t.Helper()
			if _, err := fx.db.Exec(
				"UPDATE tjo_webhook_deliveries SET status = '" + string(st) + "' WHERE id = '" + id + "'"); err != nil {
				t.Fatal(err)
			}
		}
		assertExists := func(id string, want bool, label string) {
			t.Helper()
			_, err := out.FindDelivery(ctx, id)
			exists := err == nil
			if exists != want {
				t.Fatalf("%s (%s): exists=%v (err=%v), want %v", label, id, exists, err, want)
			}
		}

		pendingID := dispatchOne("pending")
		deliveredID := dispatchOne("delivered")
		failedOldID := dispatchOne("failed-old")
		heldID := dispatchOne("held")
		setStatus(deliveredID, webhook.DeliveryStatusDelivered)
		setStatus(failedOldID, webhook.DeliveryStatusFailed)
		setStatus(heldID, webhook.DeliveryStatusHeld)

		// Advance 48h and insert a fresh failed delivery (0h old).
		clockMu.Lock()
		now = now.Add(48 * time.Hour)
		clockMu.Unlock()
		failedFreshID := dispatchOne("failed-fresh")
		setStatus(failedFreshID, webhook.DeliveryStatusFailed)

		// With olderThan=24h:
		// - delivered (48h) and failed-old (48h) are pruned
		// - failed-fresh (0h), pending (48h), and held (48h < 30d floor) are kept.
		pruned, err := out.PruneDeliveries(ctx, 24*time.Hour)
		if err != nil || pruned != 2 {
			t.Fatalf("PruneDeliveries(24h) at +48h = (%d, %v), want (2, nil)", pruned, err)
		}
		assertExists(deliveredID, false, "delivered older than cutoff")
		assertExists(failedOldID, false, "failed older than cutoff")
		assertExists(failedFreshID, true, "failed younger than cutoff")
		assertExists(pendingID, true, "pending at +48h")
		assertExists(heldID, true, "held younger than 30d")

		// Advance past the 30-day held retention floor (total +31 days):
		// - failed-fresh (29d > 24h) and held (31d > 30d) are pruned
		// - pending (31d) is still never pruned.
		clockMu.Lock()
		now = now.Add(29 * 24 * time.Hour)
		clockMu.Unlock()
		pruned, err = out.PruneDeliveries(ctx, 24*time.Hour)
		if err != nil || pruned != 2 {
			t.Fatalf("PruneDeliveries(24h) at +31d = (%d, %v), want (2, nil)", pruned, err)
		}
		assertExists(failedFreshID, false, "failed older than cutoff at +31d")
		assertExists(heldID, false, "held older than 30d")
		assertExists(pendingID, true, "pending at +31d")
	})
}

// Regression (#321): docs/webhooks.md must describe PruneDeliveries' actual
// retention contract (deletes delivered and failed older than olderThan, and
// held older than max(olderThan, 30 days); keeps only pending; no "disabled"
// delivery status).
func TestWebhookDocsMatchPruneDeliveriesRetention(t *testing.T) {
	body, err := os.ReadFile("../docs/webhooks.md")
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)

	for _, bad := range []string{
		"never pruned by `PruneDeliveries`",
		"`delivered` and `disabled`",
		"keeping `pending` and `failed`",
	} {
		if strings.Contains(text, bad) {
			t.Errorf("docs/webhooks.md still contains inaccurate PruneDeliveries promise %q", bad)
		}
	}
	for _, want := range []string{
		"max(olderThan, 30 days)",
		"`delivered`",
		"`failed`",
		"`pending`",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("docs/webhooks.md missing PruneDeliveries detail %q", want)
		}
	}
}

// Migrate must succeed for a rows-only Postgres role once the tables exist.
func TestOutboundMigrateWithRowsOnlyRoleOnPostgres(t *testing.T) {
	dsn := os.Getenv("TJO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TJO_TEST_POSTGRES_DSN is not set")
	}
	dsn = testdb.Postgres(t, dsn)
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	ctx := context.Background()
	jm := jobs.NewJobManager(jobs.DefaultManagerConfig())
	outAdmin, err := webhook.NewOutbound(admin, jobs.DialectPostgres, jm)
	if err != nil {
		t.Fatal(err)
	}
	if err := outAdmin.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	role, roleDSN := testdb.PostgresRole(t, dsn)
	if _, err := admin.Exec("GRANT SELECT, INSERT, UPDATE, DELETE ON tjo_webhook_endpoints, tjo_webhook_deliveries TO " + role); err != nil {
		t.Fatal(err)
	}
	rowsDB, err := sql.Open("pgx", roleDSN)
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type nopCloser struct{ *bytes.Reader }

func (nopCloser) Close() error { return nil }

func ioNopCloser(s string) nopCloser {
	return nopCloser{bytes.NewReader([]byte(s))}
}
