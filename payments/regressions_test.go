package payments_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/payments"
	"github.com/jimmitjoo/tjo/webhook"
	_ "modernc.org/sqlite"
)

func newTestSQLiteManager(t *testing.T) *payments.Manager {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	mgr, err := payments.NewManager(db, jobs.DialectSQLite)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return mgr
}

// Regression #1: Two default FakeDrivers must not share a predictable public secret.
func TestFakeDriverUsesRandomSecretByDefault(t *testing.T) {
	a := payments.NewFakeDriver()
	b := payments.NewFakeDriver()
	if a.WebhookSecret() == "" || a.WebhookSecret() == b.WebhookSecret() {
		t.Fatalf("default FakeDriver secrets must be non-empty and unique per instance: a=%q b=%q",
			a.WebhookSecret(), b.WebhookSecret())
	}
}

// Regression #4: Ambiguous error on Refund (e.g. network timeout) must keep the
// reservation pending so retrying with the SAME key asks the provider again
// instead of releasing the reservation or returning a failed row with nil error.
func TestAmbiguousRefundErrorKeepsPendingAndRetriesSameKey(t *testing.T) {
	ctx := context.Background()
	mgr := newTestSQLiteManager(t)
	fake := payments.NewFakeDriver(payments.WithFakeAutoSucceed(true))
	_ = mgr.RegisterDriver(fake)

	intent, err := mgr.CreateIntent(ctx, "fake", payments.CreateIntentRequest{
		Amount: money.New(10000, "SEK"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate ambiguous timeout (not a permanent 4xx).
	fake.SetNextRefundError(context.DeadlineExceeded)
	part := money.New(4000, "SEK")
	if _, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{
		Amount:         &part,
		IdempotencyKey: "ambig-1",
	}); err == nil {
		t.Fatal("expected timeout error")
	}

	// Reservation MUST remain held while the refund is pending/ambiguous.
	afterTimeout, _ := mgr.GetIntent(ctx, intent.ID)
	if afterTimeout.RefundedAmount.Amount != 4000 {
		t.Fatalf("RefundedAmount after ambiguous timeout = %d, want 4000 (must stay reserved)", afterTimeout.RefundedAmount.Amount)
	}

	// Retrying with the SAME idempotency key calls the provider again and succeeds.
	ref, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{
		Amount:         &part,
		IdempotencyKey: "ambig-1",
	})
	if err != nil {
		t.Fatalf("same-key retry after timeout failed: %v", err)
	}
	if ref.Status != payments.RefundStatusSucceeded || ref.ProviderRefundID == "" {
		t.Fatalf("same-key retry returned %+v, want succeeded with ProviderRefundID", ref)
	}
}

// Regression #5: ISK has 0 decimals in money.Money, but Stripe requires ISK in
// two-decimal minor units (5 ISK -> amount=500).
func TestStripeISKUsesTwoDecimalScale(t *testing.T) {
	ctx := context.Background()
	var gotCreateAmount, gotRefundAmount string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/payment_intents":
			gotCreateAmount = r.FormValue("amount")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":              "pi_isk_1",
				"status":          "succeeded",
				"amount":          500,
				"amount_received": 500,
				"currency":        "isk",
				"client_secret":   "sec",
			})
		case "/v1/refunds":
			gotRefundAmount = r.FormValue("amount")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "re_isk_1",
				"amount":         200,
				"status":         "succeeded",
				"payment_intent": "pi_isk_1",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mgr := newTestSQLiteManager(t)
	sd, err := payments.NewStripeDriver("sk_test_isk", payments.WithStripeBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	_ = mgr.RegisterDriver(sd)

	intent, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
		Amount: money.New(5, "ISK"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotCreateAmount != "500" {
		t.Fatalf("Stripe received ISK amount = %q, want \"500\" (for 5 ISK)", gotCreateAmount)
	}
	if intent.CapturedAmount != money.New(5, "ISK") {
		t.Fatalf("local CapturedAmount = %v, want 5 ISK", intent.CapturedAmount)
	}

	refAmt := money.New(2, "ISK")
	ref, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{Amount: &refAmt, IdempotencyKey: "isk-r1"})
	if err != nil {
		t.Fatal(err)
	}
	if gotRefundAmount != "200" || ref.Amount != money.New(2, "ISK") {
		t.Fatalf("Stripe refund ISK = %q / local %v, want \"200\" / 2 ISK", gotRefundAmount, ref.Amount)
	}
}

// Regression #6: A late requires_action webhook must NOT move an authorized
// intent backwards.
func TestLateWebhookNeverMovesAuthorizedBackwards(t *testing.T) {
	ctx := context.Background()
	mgr := newTestSQLiteManager(t)
	fake := payments.NewFakeDriver()
	_ = mgr.RegisterDriver(fake)

	intent, err := mgr.CreateIntent(ctx, "fake", payments.CreateIntentRequest{
		Amount:      money.New(10000, "SEK"),
		CaptureMode: payments.CaptureManual,
	})
	if err != nil {
		t.Fatal(err)
	}

	apply := func(st payments.Status) {
		b, _ := json.Marshal(payments.FakeWebhookPayload{
			ProviderIntentID: intent.ProviderID,
			Status:           st,
		})
		if err := mgr.ApplyWebhook(ctx, "fake", &webhook.InboundEvent{EventType: "payment.update", Payload: b}); err != nil {
			t.Fatal(err)
		}
	}

	apply(payments.StatusAuthorized)
	apply(payments.StatusRequiresAction) // late out-of-order webhook!

	cur, _ := mgr.GetIntent(ctx, intent.ID)
	if cur.Status != payments.StatusAuthorized {
		t.Fatalf("status moved backwards to %q, want authorized", cur.Status)
	}
}

// Regression #7: Total-only charge.refunded followed by refund.updated must not
// double-count refunded_amount, and a later refund.failed must revert a
// previously succeeded refund and recompute refunded_amount back to 0.
func TestRefundWebhookTotalsNeverDriftAndRevertOnRefundFailed(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":              "pi_drift_1",
			"status":          "succeeded",
			"amount":          1000,
			"amount_received": 1000,
			"currency":        "sek",
			"client_secret":   "sec",
		})
	}))
	defer srv.Close()

	mgr := newTestSQLiteManager(t)
	sd, _ := payments.NewStripeDriver("sk_test_drift", payments.WithStripeBaseURL(srv.URL))
	_ = mgr.RegisterDriver(sd)

	intent, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
		Amount: money.New(1000, "SEK"),
	})
	if err != nil {
		t.Fatal(err)
	}

	applyRaw := func(evType, raw string) {
		t.Helper()
		if err := mgr.ApplyWebhook(ctx, "stripe", &webhook.InboundEvent{EventType: evType, Payload: []byte(raw)}); err != nil {
			t.Fatalf("ApplyWebhook(%s): %v", evType, err)
		}
	}

	// 1. Total-only charge.refunded (no refunds.data array) sets refunded=1000.
	applyRaw("charge.refunded", `{"id":"evt_1","type":"charge.refunded","data":{"object":{"payment_intent":"pi_drift_1","amount_refunded":1000}}}`)
	// 2. refund.updated arrives for re_1 (1000): must stay 1000, NOT jump to 2000!
	applyRaw("refund.updated", `{"id":"evt_2","type":"refund.updated","data":{"object":{"id":"re_1","amount":1000,"status":"succeeded","payment_intent":"pi_drift_1"}}}`)

	cur, _ := mgr.GetIntent(ctx, intent.ID)
	if cur.RefundedAmount.Amount != 1000 {
		t.Fatalf("RefundedAmount after total-only + refund.updated = %d, want 1000", cur.RefundedAmount.Amount)
	}

	// 3. Stripe later sends refund.failed for re_1: refund row must become failed and refunded_amount must drop back to 0!
	applyRaw("refund.failed", `{"id":"evt_3","type":"refund.failed","data":{"object":{"id":"re_1","amount":1000,"status":"failed","payment_intent":"pi_drift_1","failure_reason":"expired_or_canceled_card"}}}`)

	cur, _ = mgr.GetIntent(ctx, intent.ID)
	if cur.RefundedAmount.Amount != 0 {
		t.Fatalf("RefundedAmount after refund.failed = %d, want 0", cur.RefundedAmount.Amount)
	}
	refunds, _ := mgr.ListRefunds(ctx, intent.ID)
	if len(refunds) != 1 || refunds[0].Status != payments.RefundStatusFailed {
		t.Fatalf("refund row after refund.failed = %+v, want failed", refunds)
	}
}

// Regression #8 & #10: Unknown intent webhooks return ErrNotFound (so
// webhook.Inbound retries instead of silently dropping), Reconcile repairs
// missed webhooks via FetchIntent, and Confirm transitions intents cleanly.
func TestReconcileConfirmAndUnknownIntentWebhook(t *testing.T) {
	ctx := context.Background()
	mgr := newTestSQLiteManager(t)
	fake := payments.NewFakeDriver()
	_ = mgr.RegisterDriver(fake)

	// Unknown intent webhook must return ErrNotFound rather than nil.
	b, _ := json.Marshal(payments.FakeWebhookPayload{
		ProviderIntentID: "fake_pi_does_not_exist",
		Status:           payments.StatusSucceeded,
	})
	if err := mgr.ApplyWebhook(ctx, "fake", &webhook.InboundEvent{EventType: "payment.succeeded", Payload: b}); !errors.Is(err, payments.ErrNotFound) {
		t.Fatalf("unknown intent webhook err = %v, want ErrNotFound", err)
	}

	// Missed webhook is repaired by Reconcile via Driver.FetchIntent.
	intent, err := mgr.CreateIntent(ctx, "fake", payments.CreateIntentRequest{
		Amount: money.New(7500, "SEK"),
	})
	if err != nil {
		t.Fatal(err)
	}
	fake.SetIntentStatus(intent.ProviderID, payments.StatusSucceeded, 7500)
	reconciled, err := mgr.Reconcile(ctx, intent.ID)
	if err != nil || reconciled.Status != payments.StatusSucceeded || reconciled.CapturedAmount.Amount != 7500 {
		t.Fatalf("Reconcile = %+v, %v; want succeeded with 7500 captured", reconciled, err)
	}

	// Server-side Confirm moves a pending intent to succeeded.
	intent2, err := mgr.CreateIntent(ctx, "fake", payments.CreateIntentRequest{
		Amount: money.New(3000, "SEK"),
	})
	if err != nil {
		t.Fatal(err)
	}
	confirmed, err := mgr.Confirm(ctx, intent2.ID, payments.ConfirmRequest{IdempotencyKey: "conf-1"})
	if err != nil || confirmed.Status != payments.StatusSucceeded || confirmed.CapturedAmount.Amount != 3000 {
		t.Fatalf("Confirm = %+v, %v; want succeeded with 3000 captured", confirmed, err)
	}
}
