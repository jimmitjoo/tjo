package payments_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/payments"
	"github.com/jimmitjoo/tjo/webhook"
)

// newTestManager is a migrated Manager in a database of its own on e. On
// SQLite the pool is one writer, as SQLite wants.
func newTestManager(t *testing.T, e testdb.Engine) *payments.Manager {
	t.Helper()
	db := e.Open(t)
	if e.Kind == testdb.KindSQLite {
		db.SetMaxOpenConns(1)
	}
	mgr, err := payments.NewManager(db, paymentsDialect(e.Kind))
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return mgr
}

func paymentsDialect(k testdb.Kind) jobs.Dialect {
	switch k {
	case testdb.KindPostgres:
		return jobs.DialectPostgres
	case testdb.KindMySQL:
		return jobs.DialectMySQL
	}
	return jobs.DialectSQLite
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
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		mgr := newTestManager(t, e)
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
	})
}

// Regression #5: ISK and UGX have 0 decimals in ISO 4217 / money.Money, but
// Stripe requires both in two-decimal minor units (5 ISK -> amount=500).
func TestStripeISKUsesTwoDecimalScale(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		for _, tc := range []struct {
			currency string
			wantPay  string
			wantRef  string
		}{
			{"ISK", "500", "200"},
			{"UGX", "500", "200"},
		} {
			t.Run(tc.currency, func(t *testing.T) {
				ctx := context.Background()
				var gotCreateAmount, gotRefundAmount string
				curLower := "isk"
				if tc.currency == "UGX" {
					curLower = "ugx"
				}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_ = r.ParseForm()
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/v1/payment_intents":
						gotCreateAmount = r.FormValue("amount")
						_ = json.NewEncoder(w).Encode(map[string]any{
							"id":              "pi_" + curLower + "_1",
							"status":          "succeeded",
							"amount":          500,
							"amount_received": 500,
							"currency":        curLower,
							"client_secret":   "sec",
						})
					case "/v1/refunds":
						gotRefundAmount = r.FormValue("amount")
						_ = json.NewEncoder(w).Encode(map[string]any{
							"id":             "re_" + curLower + "_1",
							"amount":         200,
							"currency":       curLower,
							"status":         "succeeded",
							"payment_intent": "pi_" + curLower + "_1",
						})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer srv.Close()

				mgr := newTestManager(t, e)
				sd, err := payments.NewStripeDriver("sk_test_"+curLower, payments.WithStripeBaseURL(srv.URL))
				if err != nil {
					t.Fatal(err)
				}
				_ = mgr.RegisterDriver(sd)

				intent, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
					Amount: money.New(5, tc.currency),
				})
				if err != nil {
					t.Fatal(err)
				}
				if gotCreateAmount != tc.wantPay {
					t.Fatalf("Stripe received %s amount = %q, want %q", tc.currency, gotCreateAmount, tc.wantPay)
				}
				if intent.CapturedAmount != money.New(5, tc.currency) {
					t.Fatalf("local CapturedAmount = %v, want 5 %s", intent.CapturedAmount, tc.currency)
				}

				refAmt := money.New(2, tc.currency)
				ref, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{Amount: &refAmt, IdempotencyKey: curLower + "-r1"})
				if err != nil {
					t.Fatal(err)
				}
				if gotRefundAmount != tc.wantRef || ref.Amount != money.New(2, tc.currency) {
					t.Fatalf("Stripe refund %s = %q / local %v, want %q / 2 %s", tc.currency, gotRefundAmount, ref.Amount, tc.wantRef, tc.currency)
				}
			})
		}
	})
}

// Regression #6: A late requires_action webhook must NOT move an authorized
// intent backwards.
func TestLateWebhookNeverMovesAuthorizedBackwards(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		mgr := newTestManager(t, e)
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
	})
}

// Regression #7: Total-only charge.refunded followed by refund.updated must not
// double-count refunded_amount, and a later refund.failed must revert a
// previously succeeded refund and recompute refunded_amount back to 0.
func TestRefundWebhookTotalsNeverDriftAndRevertOnRefundFailed(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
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

		mgr := newTestManager(t, e)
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
	})
}

// Regression #8 & #10: Unknown intent webhooks return ErrNotFound (so
// webhook.Inbound retries instead of silently dropping), Reconcile repairs
// missed webhooks via FetchIntent, and Confirm transitions intents cleanly.
func TestReconcileConfirmAndUnknownIntentWebhook(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		mgr := newTestManager(t, e)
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
	})
}

// Regression #226-R1: A keyless refund that hits a timeout must return the
// pending *Refund (carrying its generated IdempotencyKey) alongside the error
// so the caller can safely retry with that exact key instead of refunding twice.
func TestKeylessRefundTimeoutReturnsPendingKeyForSafeRetry(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		mgr := newTestManager(t, e)
		fake := payments.NewFakeDriver(payments.WithFakeAutoSucceed(true))
		_ = mgr.RegisterDriver(fake)

		intent, err := mgr.CreateIntent(ctx, "fake", payments.CreateIntentRequest{
			Amount: money.New(10000, "SEK"),
		})
		if err != nil {
			t.Fatal(err)
		}

		fake.SetNextRefundError(context.DeadlineExceeded)
		part := money.New(5000, "SEK")
		pendingRef, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{Amount: &part})
		if err == nil {
			t.Fatal("expected timeout error")
		}
		if pendingRef == nil || pendingRef.IdempotencyKey == "" || pendingRef.Status != payments.RefundStatusPending {
			t.Fatalf("keyless timeout returned refund=%+v, want non-nil pending refund with generated IdempotencyKey", pendingRef)
		}

		// Retry using the returned key succeeds once with total refunded=5000.
		ref, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{
			Amount:         &part,
			IdempotencyKey: pendingRef.IdempotencyKey,
		})
		if err != nil || ref.Status != payments.RefundStatusSucceeded {
			t.Fatalf("retry with returned key = %+v, %v", ref, err)
		}
		cur, _ := mgr.GetIntent(ctx, intent.ID)
		if cur.RefundedAmount.Amount != 5000 {
			t.Fatalf("RefundedAmount = %d, want 5000", cur.RefundedAmount.Amount)
		}
	})
}

// Regression #226-R2: When a refund times out (leaving a pending row without
// provider_refund_id) and the provider's webhook arrives for that same refund,
// the webhook must adopt the pending row instead of counting both (1000 vs 500).
func TestPendingRefundAdoptedByWebhookWithoutDoubleCount(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		mgr := newTestManager(t, e)
		fake := payments.NewFakeDriver(payments.WithFakeAutoSucceed(true))
		_ = mgr.RegisterDriver(fake)

		intent, err := mgr.CreateIntent(ctx, "fake", payments.CreateIntentRequest{
			Amount: money.New(1000, "SEK"),
		})
		if err != nil {
			t.Fatal(err)
		}

		fake.SetNextRefundError(context.DeadlineExceeded)
		part := money.New(500, "SEK")
		_, _ = mgr.Refund(ctx, intent.ID, payments.RefundRequest{Amount: &part, IdempotencyKey: "k-adopt"})

		// Webhook arrives reporting that the 500 refund actually succeeded at provider.
		b, _ := json.Marshal(payments.FakeWebhookPayload{
			ProviderIntentID: intent.ProviderID,
			Refunds: []payments.WebhookRefund{{
				ProviderRefundID: "re_provider_500",
				Status:           payments.RefundStatusSucceeded,
				Amount:           500,
			}},
		})
		if err := mgr.ApplyWebhook(ctx, "fake", &webhook.InboundEvent{EventType: "refund.updated", Payload: b}); err != nil {
			t.Fatal(err)
		}

		cur, _ := mgr.GetIntent(ctx, intent.ID)
		if cur.RefundedAmount.Amount != 500 {
			t.Fatalf("RefundedAmount = %d, want 500 (pending row and webhook row double-counted)", cur.RefundedAmount.Amount)
		}
		refunds, _ := mgr.ListRefunds(ctx, intent.ID)
		if len(refunds) != 1 || refunds[0].ProviderRefundID != "re_provider_500" || refunds[0].Status != payments.RefundStatusSucceeded {
			t.Fatalf("refunds = %+v, want single adopted succeeded row", refunds)
		}
	})
}

// Regression #226-R3: Recomputing from refund rows must not drop refunded_amount
// below a higher cumulative total reported by a total-only charge.refunded event.
func TestRecomputeNeverDropsBelowReportedRefundTotal(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":              "pi_floor_1",
				"status":          "succeeded",
				"amount":          1000,
				"amount_received": 1000,
				"currency":        "sek",
				"client_secret":   "sec",
			})
		}))
		defer srv.Close()

		mgr := newTestManager(t, e)
		sd, _ := payments.NewStripeDriver("sk_test_floor", payments.WithStripeBaseURL(srv.URL))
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

		// Two out-of-band refunds total 500; total-only charge.refunded arrives first.
		applyRaw("charge.refunded", `{"id":"evt_f1","type":"charge.refunded","data":{"object":{"payment_intent":"pi_floor_1","amount_refunded":500,"currency":"sek"}}}`)
		// Only one of the two refunds (200) reports via refund.updated.
		applyRaw("refund.updated", `{"id":"evt_f2","type":"refund.updated","data":{"object":{"id":"re_part_200","amount":200,"currency":"sek","status":"succeeded","payment_intent":"pi_floor_1"}}}`)

		cur, _ := mgr.GetIntent(ctx, intent.ID)
		if cur.RefundedAmount.Amount != 500 {
			t.Fatalf("RefundedAmount dropped to %d, want 500 (must keep reported total floor)", cur.RefundedAmount.Amount)
		}
	})
}

// Regression #226-R4: Stripe HTTP 409 idempotency_key_in_use means the first
// call with that key is still running. It must be treated as ambiguous (never
// releasing the pending reservation), and the first call's success path must
// leave RefundedAmount at 600 and refuse a second 600 refund on 1000 captured.
func TestStripe409IdempotencyInUseDoesNotReleaseRefund(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		firstIn := make(chan struct{})
		release := make(chan struct{})
		var refundCalls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":              "pi_409_1",
					"status":          "succeeded",
					"amount":          1000,
					"amount_received": 1000,
					"currency":        "sek",
					"client_secret":   "sec",
				})
			case r.Method == http.MethodGet && r.URL.Path == "/v1/payment_intents/pi_409_1":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":              "pi_409_1",
					"status":          "succeeded",
					"amount":          1000,
					"amount_received": 1000,
					"currency":        "sek",
				})
			case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
				n := refundCalls.Add(1)
				switch n {
				case 1:
					close(firstIn)
					<-release
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id":             "re_1",
						"amount":         600,
						"currency":       "sek",
						"status":         "succeeded",
						"payment_intent": "pi_409_1",
					})
				case 2:
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error": map[string]any{
							"type":    "idempotency_error",
							"code":    "idempotency_key_in_use",
							"message": "A request with this idempotency key is currently in progress.",
						},
					})
				default:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id":             "re_2",
						"amount":         600,
						"currency":       "sek",
						"status":         "succeeded",
						"payment_intent": "pi_409_1",
					})
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		mgr := newTestManager(t, e)
		sd, err := payments.NewStripeDriver("sk_test_409", payments.WithStripeBaseURL(srv.URL))
		if err != nil {
			t.Fatal(err)
		}
		_ = mgr.RegisterDriver(sd)

		intent, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
			Amount: money.New(1000, "SEK"),
		})
		if err != nil {
			t.Fatal(err)
		}

		amt600 := money.New(600, "SEK")
		done := make(chan error, 1)
		go func() {
			_, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{Amount: &amt600, IdempotencyKey: "k1"})
			done <- err
		}()
		<-firstIn

		// Concurrent same-key call hits Stripe 409 idempotency_key_in_use.
		_, errB := mgr.Refund(ctx, intent.ID, payments.RefundRequest{Amount: &amt600, IdempotencyKey: "k1"})
		if errB == nil {
			t.Fatal("expected error from 409 response")
		}

		close(release)
		if errA := <-done; errA != nil {
			t.Fatalf("first refund failed: %v", errA)
		}

		cur, err := mgr.GetIntent(ctx, intent.ID)
		if err != nil {
			t.Fatal(err)
		}
		if cur.RefundedAmount.Amount != 600 {
			t.Fatalf("RefundedAmount = %d, want 600", cur.RefundedAmount.Amount)
		}

		// A second 600 refund on 1000 captured must be refused locally (never sent to Stripe).
		_, err2 := mgr.Refund(ctx, intent.ID, payments.RefundRequest{Amount: &amt600, IdempotencyKey: "k2"})
		if !errors.Is(err2, payments.ErrRefundExceedsCaptured) {
			t.Fatalf("second 600 refund err = %v, want ErrRefundExceedsCaptured", err2)
		}
		if got := refundCalls.Load(); got != 2 {
			t.Fatalf("Stripe /v1/refunds calls = %d, want 2 (second 600 refund must not reach Stripe)", got)
		}
	})
}

// Regression #226-R5: When a refund starts as pending, a total-only
// charge.refunded sets the reported floor to 1000, and then refund.failed
// transitions pending -> failed, RefundedAmount must drop back to 0.
func TestPendingRefundFailedAfterChargeRefundedReducesTotal(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":              "pi_pendfail_1",
					"status":          "succeeded",
					"amount":          1000,
					"amount_received": 1000,
					"currency":        "sek",
					"client_secret":   "sec",
				})
			case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":             "re_p",
					"amount":         1000,
					"currency":       "sek",
					"status":         "pending",
					"payment_intent": "pi_pendfail_1",
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		mgr := newTestManager(t, e)
		sd, _ := payments.NewStripeDriver("sk_test_pf", payments.WithStripeBaseURL(srv.URL))
		_ = mgr.RegisterDriver(sd)

		intent, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
			Amount: money.New(1000, "SEK"),
		})
		if err != nil {
			t.Fatal(err)
		}

		ref, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{IdempotencyKey: "kp"})
		if err != nil {
			t.Fatal(err)
		}
		if ref.Status != payments.RefundStatusPending {
			t.Fatalf("refund status = %q, want pending", ref.Status)
		}

		applyRaw := func(evType, raw string) {
			t.Helper()
			if err := mgr.ApplyWebhook(ctx, "stripe", &webhook.InboundEvent{EventType: evType, Payload: []byte(raw)}); err != nil {
				t.Fatalf("ApplyWebhook(%s): %v", evType, err)
			}
		}

		applyRaw("charge.refunded", `{"id":"evt_pf1","type":"charge.refunded","data":{"object":{"payment_intent":"pi_pendfail_1","amount_refunded":1000,"currency":"sek"}}}`)
		applyRaw("refund.failed", `{"id":"evt_pf2","type":"refund.failed","data":{"object":{"id":"re_p","amount":1000,"currency":"sek","status":"failed","payment_intent":"pi_pendfail_1","failure_reason":"expired_or_canceled_card"}}}`)

		cur, err := mgr.GetIntent(ctx, intent.ID)
		if err != nil {
			t.Fatal(err)
		}
		if cur.RefundedAmount.Amount != 0 {
			t.Fatalf("RefundedAmount = %d, want 0 after pending->failed", cur.RefundedAmount.Amount)
		}
	})
}

// Regression #226-R6: StripeDriver sends metadata[tjo_idempotency_key], handles
// refund.created, expands latest_charge.refunds on FetchIntent, and Manager.Refund
// reconciles orphan pending rows before retrying so a retry after 24h cannot
// create a second refund at Stripe.
func TestRefundCreatedAndReconcilePrevent24hDoubleRefund(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		var (
			refundCalls    atomic.Int32
			sentMetaKey    string
			sawExpandQuery string
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":              "pi_rec24_1",
					"status":          "succeeded",
					"amount":          1000,
					"amount_received": 1000,
					"currency":        "sek",
					"client_secret":   "sec",
				})
			case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
				_ = r.ParseForm()
				sentMetaKey = r.Form.Get("metadata[tjo_idempotency_key]")
				if refundCalls.Add(1) == 1 {
					// Simulate Stripe completing the refund server-side while returning 504 timeout.
					w.WriteHeader(http.StatusGatewayTimeout)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "timeout"}})
					return
				}
				t.Errorf("unexpected second POST /v1/refunds after refund was already reconciled")
				w.WriteHeader(http.StatusInternalServerError)
			case r.Method == http.MethodGet && r.URL.Path == "/v1/payment_intents/pi_rec24_1":
				sawExpandQuery = r.URL.RawQuery
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":              "pi_rec24_1",
					"status":          "succeeded",
					"amount":          1000,
					"amount_received": 1000,
					"currency":        "sek",
					"latest_charge": map[string]any{
						"payment_intent":  "pi_rec24_1",
						"currency":        "sek",
						"amount_refunded": 500,
						"refunds": map[string]any{
							"data": []map[string]any{{
								"id":             "re_from_expand",
								"amount":         500,
								"currency":       "sek",
								"status":         "succeeded",
								"payment_intent": "pi_rec24_1",
								"metadata":       map[string]string{"tjo_idempotency_key": sentMetaKey},
							}},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		mgr := newTestManager(t, e)
		sd, _ := payments.NewStripeDriver("sk_test_rec24",
			payments.WithStripeBaseURL(srv.URL),
			payments.WithStripeHTTPClient(&http.Client{}), // disable retry so 504 returns immediately
		)
		_ = mgr.RegisterDriver(sd)

		intent, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
			Amount: money.New(1000, "SEK"),
		})
		if err != nil {
			t.Fatal(err)
		}

		amt500 := money.New(500, "SEK")
		pendingRef, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{Amount: &amt500, IdempotencyKey: "k24"})
		if err == nil || pendingRef == nil {
			t.Fatalf("expected (pendingRefund, err) on 504, got (%+v, %v)", pendingRef, err)
		}
		if sentMetaKey == "" {
			t.Fatal("StripeDriver.Refund did not send metadata[tjo_idempotency_key]")
		}

		// Retry with the same key: Manager must reconcile via FetchIntent (expanding latest_charge.refunds)
		// and return the reconciled refund WITHOUT calling POST /v1/refunds again.
		reconciled, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{Amount: &amt500, IdempotencyKey: "k24"})
		if err != nil {
			t.Fatalf("reconciled retry failed: %v", err)
		}
		if reconciled.ProviderRefundID != "re_from_expand" || reconciled.Status != payments.RefundStatusSucceeded {
			t.Fatalf("reconciled = %+v, want re_from_expand/succeeded", reconciled)
		}
		if !strings.Contains(sawExpandQuery, "latest_charge.refunds") {
			t.Fatalf("FetchIntent query = %q, want latest_charge.refunds expansion", sawExpandQuery)
		}
		if got := refundCalls.Load(); got != 1 {
			t.Fatalf("POST /v1/refunds calls = %d, want 1", got)
		}

		// Also verify refund.created webhook event is handled (not ignored) and attaches provider_refund_id.
		rawCreated := `{"id":"evt_rc1","type":"refund.created","data":{"object":{"id":"re_created_200","amount":200,"currency":"sek","status":"pending","payment_intent":"pi_rec24_1"}}}`
		if err := mgr.ApplyWebhook(ctx, "stripe", &webhook.InboundEvent{EventType: "refund.created", Payload: []byte(rawCreated)}); err != nil {
			t.Fatalf("ApplyWebhook(refund.created): %v", err)
		}
		cur, _ := mgr.GetIntent(ctx, intent.ID)
		if cur.RefundedAmount.Amount != 700 {
			t.Fatalf("RefundedAmount after refund.created = %d, want 700", cur.RefundedAmount.Amount)
		}
	})
}

// Regression #226-R7: Capture must not move an authorized intent backwards to
// pending if Stripe responds with status="processing".
func TestCaptureProcessingDoesNotRegressAuthorizedToPending(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":              "pi_cap_proc",
					"status":          "requires_capture",
					"amount":          1000,
					"amount_received": 0,
					"currency":        "sek",
					"client_secret":   "sec",
				})
			case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents/pi_cap_proc/capture":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":              "pi_cap_proc",
					"status":          "processing",
					"amount":          1000,
					"amount_received": 0,
					"currency":        "sek",
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		mgr := newTestManager(t, e)
		sd, _ := payments.NewStripeDriver("sk_test_cap", payments.WithStripeBaseURL(srv.URL))
		_ = mgr.RegisterDriver(sd)

		intent, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
			Amount:      money.New(1000, "SEK"),
			CaptureMode: payments.CaptureManual,
		})
		if err != nil {
			t.Fatal(err)
		}
		if intent.Status != payments.StatusAuthorized {
			t.Fatalf("initial status = %q, want authorized", intent.Status)
		}

		got, err := mgr.Capture(ctx, intent.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != payments.StatusAuthorized {
			t.Fatalf("status after processing capture = %q, want authorized (must not regress to pending)", got.Status)
		}
	})
}
