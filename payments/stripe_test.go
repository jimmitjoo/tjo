package payments_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/payments"
	"github.com/jimmitjoo/tjo/webhook"
	_ "modernc.org/sqlite"
)

func TestStripeDriverAndSignedWebhooksAgainstFakeStripeAPI(t *testing.T) {
	ctx := context.Background()
	const (
		apiKey        = "sk_test_fake_123456"
		webhookSecret = "whsec_stripe_test_secret"
	)

	var (
		mu             sync.Mutex
		seenIdemKeys   = map[string]int{}
		seenStripeVers []string
		detachedMethod string
	)

	// Fake Stripe v1 REST server verifying auth, Stripe-Version, form encoding,
	// Idempotency-Key, and returning realistic Stripe JSON objects.
	stripeAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+apiKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"type":"authentication_error","message":"Invalid API key"}}`))
			return
		}
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		if v := r.Header.Get("Stripe-Version"); v != "" {
			seenStripeVers = append(seenStripeVers, v)
		}
		if ik := r.Header.Get("Idempotency-Key"); ik != "" {
			seenIdemKeys[ik]++
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents":
			if r.FormValue("amount") == "999999" {
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = w.Write([]byte(`{"error":{"type":"card_error","code":"card_declined","message":"Your card was declined."}}`))
				return
			}
			status := "requires_payment_method"
			if r.FormValue("capture_method") == "manual" {
				status = "requires_capture"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            "pi_stripe_101",
				"status":        status,
				"amount":        19950,
				"currency":      r.FormValue("currency"),
				"client_secret": "pi_stripe_101_secret_xyz",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents/pi_stripe_101/capture":
			amtCap := int64(19950)
			if v := r.FormValue("amount_to_capture"); v != "" {
				_, _ = fmt.Sscanf(v, "%d", &amtCap)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":              "pi_stripe_101",
				"status":          "succeeded",
				"amount":          19950,
				"amount_received": amtCap,
				"currency":        "sek",
				"client_secret":   "pi_stripe_101_secret_xyz",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents/pi_stripe_101/cancel":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "pi_stripe_101",
				"status": "canceled",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
			var amt int64
			_, _ = fmt.Sscanf(r.FormValue("amount"), "%d", &amt)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "re_stripe_501",
				"amount":         amt,
				"status":         "succeeded",
				"payment_intent": r.FormValue("payment_intent"),
			})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_methods/pm_card_visa/attach":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "pm_card_visa",
				"type": "card",
				"card": map[string]any{
					"brand":     "visa",
					"last4":     "4242",
					"exp_month": 12,
					"exp_year":  2030,
				},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_methods/pm_card_visa/detach":
			mu.Lock()
			detachedMethod = "pm_card_visa"
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "pm_card_visa"})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer stripeAPI.Close()

	dbPath := filepath.Join(t.TempDir(), "stripe.db")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	jm, inbound := startTestJobsAndInbound(t, db, jobs.DialectSQLite)
	mgr, err := payments.NewManager(db, jobs.DialectSQLite)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	stripeDriver, err := payments.NewStripeDriver(apiKey,
		payments.WithStripeBaseURL(stripeAPI.URL),
		payments.WithStripeWebhookSecrets(webhookSecret),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.RegisterDriver(stripeDriver); err != nil {
		t.Fatal(err)
	}

	whHandler, err := mgr.WebhookHandler("stripe", inbound)
	if err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Handle("/webhooks/stripe", whHandler)
	appSrv := httptest.NewServer(r)
	defer appSrv.Close()

	if err := jm.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = jm.Shutdown(stopCtx)
	}()

	// 1. Declined card returns *payments.StripeError without leaking API key.
	_, err = mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
		Amount: money.New(999999, "SEK"),
	})
	var se *payments.StripeError
	if !errors.As(err, &se) || se.Code != "card_declined" {
		t.Fatalf("declined err = %v, want *StripeError card_declined", err)
	}
	if strings.Contains(err.Error(), apiKey) {
		t.Fatalf("error leaked Stripe API key: %v", err)
	}

	// 2. Save payment method + delete later.
	savedPM, err := mgr.SaveMethod(ctx, "stripe", payments.SaveMethodRequest{
		CustomerID:       "cus_stripe_1",
		ProviderMethodID: "pm_card_visa",
	})
	if err != nil || savedPM.Brand != "visa" || savedPM.Last4 != "4242" {
		t.Fatalf("SaveMethod = %+v, %v", savedPM, err)
	}

	// 3. Create intent -> starts pending, then Stripe signed webhook confirms it.
	intent, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
		Amount:         money.New(19950, "SEK"),
		CustomerID:     "cus_stripe_1",
		Reference:      "ord_stripe_1",
		MethodID:       savedPM.ID,
		IdempotencyKey: "stripe-idem-1",
	})
	if err != nil {
		t.Fatalf("CreateIntent: %v", err)
	}
	if intent.ProviderID != "pi_stripe_101" || intent.ClientSecret != "pi_stripe_101_secret_xyz" {
		t.Fatalf("unexpected Stripe intent: %+v", intent)
	}

	sendStripeWebhook := func(body string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, appSrv.URL+"/webhooks/stripe", bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Stripe-Signature", webhook.SignStripe([]byte(body), webhookSecret, time.Now()))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// Unrecognized event type is accepted (202) and ignored cleanly.
	if code := sendStripeWebhook(`{"id":"evt_other","type":"customer.created","data":{"object":{"id":"cus_1"}}}`); code != http.StatusAccepted {
		t.Fatalf("unrecognized Stripe event status = %d, want 202", code)
	}

	// payment_intent.succeeded transitions intent to succeeded.
	if code := sendStripeWebhook(`{"id":"evt_pi_ok","type":"payment_intent.succeeded","data":{"object":{"id":"pi_stripe_101","status":"succeeded","amount":19950,"amount_received":19950,"currency":"sek"}}}`); code != http.StatusAccepted {
		t.Fatalf("succeeded webhook status = %d, want 202", code)
	}
	waitForCondition(t, 5*time.Second, func() bool {
		cur, err := mgr.GetIntent(ctx, intent.ID)
		return err == nil && cur.Status == payments.StatusSucceeded && cur.CapturedAmount.Amount == 19950
	})

	// 4. Partial refund through API, followed by Stripe charge.refunded webhook
	// for the SAME refund: must NOT double-count refunded_amount!
	part := money.New(5000, "SEK")
	ref, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{
		Amount:         &part,
		Reason:         "requested_by_customer",
		IdempotencyKey: "stripe-ref-1",
	})
	if err != nil || ref.ProviderRefundID != "re_stripe_501" {
		t.Fatalf("Refund = %+v, %v", ref, err)
	}

	if code := sendStripeWebhook(`{"id":"evt_ch_ref","type":"charge.refunded","data":{"object":{"payment_intent":"pi_stripe_101","amount_refunded":5000,"refunds":{"data":[{"id":"re_stripe_501","amount":5000,"status":"succeeded","payment_intent":"pi_stripe_101"}]}}}}`); code != http.StatusAccepted {
		t.Fatalf("charge.refunded status = %d, want 202", code)
	}
	time.Sleep(150 * time.Millisecond)

	afterRef, err := mgr.GetIntent(ctx, intent.ID)
	if err != nil || afterRef.RefundedAmount.Amount != 5000 {
		t.Fatalf("RefundedAmount after charge.refunded webhook = %v (err=%v), want 5000 SEK (no double count)", afterRef.RefundedAmount, err)
	}

	// 5. Detach saved payment method.
	if err := mgr.DeleteMethod(ctx, savedPM.ID); err != nil {
		t.Fatalf("DeleteMethod: %v", err)
	}
	mu.Lock()
	gotDetached := detachedMethod
	gotCreateIdem := seenIdemKeys["create:stripe-idem-1"]
	gotRefundIdem := seenIdemKeys["refund:"+intent.ID+":stripe-ref-1"]
	gotVersions := append([]string(nil), seenStripeVers...)
	mu.Unlock()
	if gotDetached != "pm_card_visa" || gotCreateIdem != 1 || gotRefundIdem != 1 || len(gotVersions) == 0 {
		t.Fatalf("unexpected Stripe API calls: detached=%q createIdem=%d refundIdem=%d versions=%v", gotDetached, gotCreateIdem, gotRefundIdem, gotVersions)
	}
	for _, v := range gotVersions {
		if v != "2024-06-20" {
			t.Fatalf("Stripe-Version = %q, want 2024-06-20", v)
		}
	}
}

// TestStripeLiveTestMode exercises CreateIntent and Cancel against Stripe's
// real test-mode API when TJO_TEST_STRIPE_KEY (sk_test_...) is configured.
func TestStripeLiveTestMode(t *testing.T) {
	key := strings.TrimSpace(os.Getenv("TJO_TEST_STRIPE_KEY"))
	if key == "" {
		t.Skip("TJO_TEST_STRIPE_KEY not set; skipping live Stripe test-mode check")
	}
	if !strings.HasPrefix(key, "sk_test_") {
		t.Fatalf("refusing to run live Stripe test with non-test key")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	mgr, err := payments.NewManager(db, jobs.DialectSQLite)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	driver, err := payments.NewStripeDriver(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.RegisterDriver(driver); err != nil {
		t.Fatal(err)
	}

	intent, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
		Amount:      money.New(1000, "SEK"),
		CaptureMode: payments.CaptureManual,
		Reference:   "tjo-ci-smoke",
		Description: "Tjo Stripe test-mode smoke test",
	})
	if err != nil {
		t.Fatalf("live CreateIntent: %v", err)
	}
	if !strings.HasPrefix(intent.ProviderID, "pi_") || intent.ClientSecret == "" {
		t.Fatalf("unexpected live Stripe intent: %+v", intent)
	}

	canceled, err := mgr.Cancel(ctx, intent.ID)
	if err != nil || canceled.Status != payments.StatusCanceled {
		t.Fatalf("live Cancel = %+v, %v", canceled, err)
	}
}
