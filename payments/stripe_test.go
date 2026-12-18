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

func TestStripeCustomerSetupFutureUsageAndOffSession(t *testing.T) {
	const webhookSecret = "whsec_test_offsession"

	var (
		mu            sync.Mutex
		customerCalls int
		lastCustIdem  string
		createForms   []map[string]string
		confirmForms  []map[string]string
		attachCalls   int
		nextPI        int
	)
	stripeAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/customers":
			customerCalls++
			lastCustIdem = r.Header.Get("Idempotency-Key")
			_, _ = w.Write([]byte(`{"id":"cus_stripe_900"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents":
			nextPI++
			f := map[string]string{
				"customer":           r.FormValue("customer"),
				"payment_method":     r.FormValue("payment_method"),
				"setup_future_usage": r.FormValue("setup_future_usage"),
				"off_session":        r.FormValue("off_session"),
				"confirm":            r.FormValue("confirm"),
			}
			createForms = append(createForms, f)
			if f["off_session"] == "true" && f["confirm"] == "true" {
				_, _ = fmt.Fprintf(w, `{"id":"pi_off_%d","status":"succeeded","amount":4900,"amount_received":4900,"currency":"usd","payment_method":"pm_card_saved","client_secret":"pi_off_%d_sec"}`, nextPI, nextPI)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":"pi_on_%d","status":"requires_payment_method","amount":4900,"amount_received":0,"currency":"usd","client_secret":"pi_on_%d_sec"}`, nextPI, nextPI)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/confirm"):
			piID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/payment_intents/"), "/confirm")
			confirmForms = append(confirmForms, map[string]string{
				"payment_method": r.FormValue("payment_method"),
				"off_session":    r.FormValue("off_session"),
			})
			_, _ = fmt.Fprintf(w, `{"id":%q,"status":"succeeded","amount":4900,"amount_received":4900,"currency":"usd","payment_method":"pm_card_saved"}`, piID)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_methods/pm_card_saved/attach":
			attachCalls++
			_, _ = w.Write([]byte(`{"id":"pm_card_saved","type":"card","card":{"brand":"visa","last4":"4242","exp_month":12,"exp_year":2030}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer stripeAPI.Close()

	for _, eng := range testEngines(t) {
		t.Run(eng.name, func(t *testing.T) {
			mu.Lock()
			customerCalls = 0
			lastCustIdem = ""
			createForms = nil
			confirmForms = nil
			attachCalls = 0
			nextPI = 0
			mu.Unlock()

			db := eng.open(t)
			mgr, err := payments.NewManager(db, eng.dialect)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := mgr.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			driver, err := payments.NewStripeDriver("sk_test_off",
				payments.WithStripeBaseURL(stripeAPI.URL),
				payments.WithStripeWebhookSecrets(webhookSecret),
			)
			if err != nil {
				t.Fatal(err)
			}
			if err := mgr.RegisterDriver(driver); err != nil {
				t.Fatal(err)
			}

			// 1. CreateCustomer sends prefixed Idempotency-Key and returns cus_...
			cusID, err := mgr.CreateCustomer(ctx, "stripe", payments.CreateCustomerRequest{
				Name:           "Acme Inc",
				Reference:      "team:1",
				IdempotencyKey: "team:1",
			})
			if err != nil || cusID != "cus_stripe_900" {
				t.Fatalf("CreateCustomer = (%q, %v), want cus_stripe_900", cusID, err)
			}
			if lastCustIdem != "customer:team:1" {
				t.Fatalf("customer Idempotency-Key = %q, want customer:team:1", lastCustIdem)
			}

			// 2. Off-session CreateIntent without CustomerID or MethodID fails closed before HTTP.
			if _, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
				Amount:     money.New(4900, "USD"),
				OffSession: true,
			}); err == nil {
				t.Fatal("expected error for off-session CreateIntent without customer/method")
			}

			// 3. Initial on-session checkout sets setup_future_usage=off_session.
			in1, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
				Amount:           money.New(4900, "USD"),
				CustomerID:       cusID,
				SetupFutureUsage: payments.SetupFutureUsageOffSession,
				IdempotencyKey:   "initial-1",
			})
			if err != nil {
				t.Fatal(err)
			}
			if createForms[0]["setup_future_usage"] != "off_session" || createForms[0]["customer"] != cusID {
				t.Fatalf("initial CreateIntent form = %+v", createForms[0])
			}

			// 4. payment_intent.succeeded webhook records payment_method on Intent.MethodID.
			payload := []byte(`{"id":"evt_pm_1","type":"payment_intent.succeeded","data":{"object":{"id":"pi_on_1","status":"succeeded","amount":4900,"amount_received":4900,"currency":"usd","payment_method":"pm_card_saved"}}}`)
			if err := mgr.ApplyWebhook(ctx, "stripe", &webhook.InboundEvent{Payload: payload}); err != nil {
				t.Fatalf("ApplyWebhook: %v", err)
			}
			got1, err := mgr.GetIntent(ctx, in1.ID)
			if err != nil || got1.MethodID != "pm_card_saved" {
				t.Fatalf("Intent after webhook = %+v (err=%v), want MethodID=pm_card_saved", got1, err)
			}

			// 5. SaveMethod is idempotent and avoids redundant Stripe attach calls on repeat.
			sm1, err := mgr.SaveMethod(ctx, "stripe", payments.SaveMethodRequest{
				CustomerID:       cusID,
				ProviderMethodID: got1.MethodID,
			})
			if err != nil {
				t.Fatalf("SaveMethod 1: %v", err)
			}
			sm2, err := mgr.SaveMethod(ctx, "stripe", payments.SaveMethodRequest{
				CustomerID:       cusID,
				ProviderMethodID: got1.MethodID,
			})
			if err != nil || sm2.ID != sm1.ID || attachCalls != 1 {
				t.Fatalf("SaveMethod repeat = (%+v, %v) attachCalls=%d, want same ID and 1 attach", sm2, err, attachCalls)
			}

			// 6. Off-session CreateIntent resolves local SavedMethod ID and sends off_session=true&confirm=true.
			in2, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
				Amount:         money.New(4900, "USD"),
				CustomerID:     cusID,
				MethodID:       sm1.ID,
				OffSession:     true,
				IdempotencyKey: "renew-1",
			})
			if err != nil {
				t.Fatalf("off-session CreateIntent: %v", err)
			}
			if in2.Status != payments.StatusSucceeded || in2.CapturedAmount.Amount != 4900 {
				t.Fatalf("off-session intent = %+v, want succeeded/4900", in2)
			}
			if f := createForms[1]; f["off_session"] != "true" || f["confirm"] != "true" || f["payment_method"] != "pm_card_saved" || f["customer"] != cusID {
				t.Fatalf("off-session form = %+v", f)
			}

			// 7. Confirm with OffSession: true forwards off_session=true.
			in3, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
				Amount:         money.New(4900, "USD"),
				CustomerID:     cusID,
				IdempotencyKey: "confirm-off-1",
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := mgr.Confirm(ctx, in3.ID, payments.ConfirmRequest{
				MethodID:   sm1.ID,
				OffSession: true,
			}); err != nil {
				t.Fatalf("Confirm off-session: %v", err)
			}
			if len(confirmForms) != 1 || confirmForms[0]["off_session"] != "true" || confirmForms[0]["payment_method"] != "pm_card_saved" {
				t.Fatalf("confirmForms = %+v", confirmForms)
			}
		})
	}
}

// Regression (#236 Blocker A): when an off-session CreateIntent charges the
// card at Stripe but returns an ambiguous 500/timeout, Manager must have
// pre-reserved a local pending row carrying the idempotency key and return it
// alongside the error, so a subsequent payment_intent.succeeded webhook
// carrying metadata[tjo_idempotency_key] adopts the row instead of failing
// with ErrNotFound.
func TestOffSessionCreateIntentAmbiguous500AdoptedByWebhook(t *testing.T) {
	for _, eng := range testEngines(t) {
		t.Run(eng.name, func(t *testing.T) {
			var capturedKey string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseForm()
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents" {
					capturedKey = r.Form.Get("metadata[tjo_idempotency_key]")
					w.WriteHeader(http.StatusInternalServerError)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error": map[string]any{"type": "api_error", "message": "upstream 500 after charge"},
					})
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			defer srv.Close()

			var updatedEvents []payments.Event
			db := eng.open(t)
			mgr, err := payments.NewManager(db, eng.dialect, payments.WithOnEvent(func(_ context.Context, ev payments.Event) {
				if ev.Type == "intent.updated" {
					updatedEvents = append(updatedEvents, ev)
				}
			}))
			if err != nil {
				t.Fatal(err)
			}
			if err := mgr.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			sd, err := payments.NewStripeDriver("sk_test_500",
				payments.WithStripeBaseURL(srv.URL),
				payments.WithStripeHTTPClient(&http.Client{}),
			)
			if err != nil {
				t.Fatal(err)
			}
			if err := mgr.RegisterDriver(sd); err != nil {
				t.Fatal(err)
			}

			ctx := context.Background()
			reserved, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
				Amount:         money.New(4900, "USD"),
				CustomerID:     "cus_500",
				MethodID:       "pm_500",
				OffSession:     true,
				IdempotencyKey: "renew-500-key",
			})
			if err == nil {
				t.Fatal("expected 500 error from off-session CreateIntent")
			}
			if reserved == nil || reserved.ID == "" {
				t.Fatalf("reserved intent = %+v, want non-nil local reserved intent on ambiguous 500", reserved)
			}
			if capturedKey != "renew-500-key" {
				t.Fatalf("metadata[tjo_idempotency_key] = %q, want renew-500-key", capturedKey)
			}

			// Stripe delivers payment_intent.succeeded for the charge whose POST returned 500.
			payload, _ := json.Marshal(map[string]any{
				"id":   "evt_off_500",
				"type": "payment_intent.succeeded",
				"data": map[string]any{
					"object": map[string]any{
						"id":              "pi_stripe_500_real",
						"status":          "succeeded",
						"amount":          4900,
						"amount_received": 4900,
						"currency":        "usd",
						"payment_method":  "pm_500",
						"metadata":        map[string]string{"tjo_idempotency_key": "renew-500-key"},
					},
				},
			})
			if err := mgr.ApplyWebhook(ctx, "stripe", &webhook.InboundEvent{
				EventType: "payment_intent.succeeded",
				Payload:   payload,
			}); err != nil {
				t.Fatalf("ApplyWebhook after ambiguous 500: %v", err)
			}

			got, err := mgr.GetIntent(ctx, reserved.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.ProviderID != "pi_stripe_500_real" || got.Status != payments.StatusSucceeded || got.CapturedAmount.Amount != 4900 {
				t.Fatalf("adopted intent = %+v, want pi_stripe_500_real / succeeded / 4900", got)
			}
			if len(updatedEvents) != 1 || updatedEvents[0].Intent == nil || updatedEvents[0].Intent.ID != reserved.ID {
				t.Fatalf("intent.updated events = %+v, want 1 event for %s", updatedEvents, reserved.ID)
			}
		})
	}
}

// Regression (#236 nit): Klarna and Swish do not support off-session payments
// and must fail closed with ErrUnsupported rather than silently ignoring OffSession.
func TestKlarnaAndSwishRejectOffSession(t *testing.T) {
	ctx := context.Background()
	kd, err := payments.NewKlarnaDriver("u", "p", payments.WithKlarnaBaseURL("http://127.0.0.1:1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kd.CreateIntent(ctx, payments.CreateIntentRequest{
		Amount: money.New(1000, "SEK"), CustomerID: "cus_1", MethodID: "pm_1", OffSession: true,
	}, "pm_1"); !errors.Is(err, payments.ErrUnsupported) {
		t.Fatalf("Klarna CreateIntent(OffSession) = %v, want ErrUnsupported", err)
	}
	if _, err := kd.Confirm(ctx, "ord_1", payments.ConfirmRequest{OffSession: true}); !errors.Is(err, payments.ErrUnsupported) {
		t.Fatalf("Klarna Confirm(OffSession) = %v, want ErrUnsupported", err)
	}

	sd, err := payments.NewSwishDriver(payments.SwishConfig{
		PayeeAlias: "1231181189", CallbackURL: "https://shop.example/cb", BaseURL: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sd.CreateIntent(ctx, payments.CreateIntentRequest{
		Amount: money.New(1000, "SEK"), CustomerID: "cus_1", MethodID: "pm_1", OffSession: true,
	}, "pm_1"); !errors.Is(err, payments.ErrUnsupported) {
		t.Fatalf("Swish CreateIntent(OffSession) = %v, want ErrUnsupported", err)
	}
	if _, err := sd.Confirm(ctx, "sw_1", payments.ConfirmRequest{OffSession: true}); !errors.Is(err, payments.ErrUnsupported) {
		t.Fatalf("Swish Confirm(OffSession) = %v, want ErrUnsupported", err)
	}
}

type bareStripeWrapper struct{ payments.Driver }

type unwrappingStripeWrapper struct{ payments.Driver }

func (w unwrappingStripeWrapper) Unwrap() payments.Driver { return w.Driver }

// Regression (#236 Blocker G, H1-H4, I1-I5): Reconcile on a pre-reserved
// pending:<id> off-session intent must be strictly read-only via
// GET /v1/payment_intents (never issuing POST /v1/payment_intents):
//   - when Stripe already created the intent (e.g. 500 + lost webhook, even
//     past the 24h idempotency window), Reconcile adopts it immediately;
//   - before pendingAbsenceMinAge (5m), absence is NOT marked failed and Cancel
//     refuses to cancel locally (protecting slow-create / list-lag windows);
//   - once >= 5m elapsed and absence is confirmed (has_more=false OR list
//     reaches intents created before the reservation minus clock skew),
//     Reconcile marks failed and Cancel cancels locally;
//   - a late payment_intent.succeeded webhook still adopts a locally canceled
//     pending:<id> row so callers can refund it;
//   - a wrapped driver implementing Unwrap() delegates FindPendingIntent, and a
//     bare wrapper without Unwrap() still unblocks Cancel once >= 5m elapsed.
func TestOffSessionPendingReconcileResolves429AndDecline(t *testing.T) {
	for _, eng := range testEngines(t) {
		t.Run(eng.name, func(t *testing.T) {
			var (
				mu        sync.Mutex
				now       = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
				postMode  = "500"
				postCalls int
				listCalls int
				listData  []map[string]any
				listMore  bool
			)
			clock := func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseForm()
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents":
					mu.Lock()
					postCalls++
					m := postMode
					mu.Unlock()
					if m == "429" {
						w.WriteHeader(http.StatusTooManyRequests)
						_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "rate_limit", "message": "too many requests"}})
						return
					}
					w.WriteHeader(http.StatusInternalServerError)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "api_error", "message": "500 after charge"}})
				case r.Method == http.MethodGet && r.URL.Path == "/v1/payment_intents":
					mu.Lock()
					listCalls++
					data := append([]map[string]any(nil), listData...)
					more := listMore
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]any{
						"object":   "list",
						"data":     data,
						"has_more": more,
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			db := eng.open(t)
			var events []payments.Event
			mgr, err := payments.NewManager(db, eng.dialect,
				payments.WithClock(clock),
				payments.WithOnEvent(func(_ context.Context, ev payments.Event) {
					events = append(events, ev)
				}),
			)
			if err != nil {
				t.Fatal(err)
			}
			if err := mgr.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			sd, err := payments.NewStripeDriver("sk_test_g",
				payments.WithStripeBaseURL(srv.URL),
				payments.WithStripeHTTPClient(&http.Client{}),
			)
			if err != nil {
				t.Fatal(err)
			}
			if err := mgr.RegisterDriver(unwrappingStripeWrapper{sd}); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()

			// Case 1: 500 after charge -> read-only Reconcile finds pi_reconciled_500 immediately (even at age 0) via Unwrap() with 0 extra POSTs.
			res1, err1 := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
				Amount: money.New(4900, "USD"), CustomerID: "cus_g", MethodID: "pm_g",
				OffSession: true, IdempotencyKey: "renew-g-1",
			})
			if err1 == nil || res1 == nil {
				t.Fatalf("500 CreateIntent = (%+v, %v), want (reserved, err)", res1, err1)
			}
			mu.Lock()
			postsBeforeRec1 := postCalls
			listData = []map[string]any{{
				"id": "pi_reconciled_500", "status": "succeeded",
				"amount": 4900, "amount_received": 4900, "currency": "usd",
				"payment_method": "pm_g",
				"metadata":       map[string]string{"tjo_idempotency_key": "renew-g-1"},
			}}
			listMore = false
			mu.Unlock()

			rec1, err := mgr.Reconcile(ctx, res1.ID)
			if err != nil {
				t.Fatalf("Reconcile after 500: %v", err)
			}
			if rec1.Status != payments.StatusSucceeded || rec1.ProviderID != "pi_reconciled_500" {
				t.Fatalf("Reconcile after 500 = %+v, want succeeded / pi_reconciled_500", rec1)
			}
			mu.Lock()
			if postCalls != postsBeforeRec1 {
				mu.Unlock()
				t.Fatalf("read-only Reconcile sent POST /v1/payment_intents: %d -> %d", postsBeforeRec1, postCalls)
			}
			postMode = "429"
			mu.Unlock()

			// Case 2: 429 never reached Stripe -> before 5m stays pending & Cancel refuses;
			// after 5m Reconcile marks failed and Cancel cancels locally; a late
			// payment_intent.succeeded webhook still adopts the locally canceled row (I1).
			res2, err2 := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
				Amount: money.New(4900, "USD"), CustomerID: "cus_g", MethodID: "pm_g",
				OffSession: true, IdempotencyKey: "renew-g-2",
			})
			if err2 == nil || res2 == nil {
				t.Fatalf("429 CreateIntent = (%+v, %v), want (reserved, err)", res2, err2)
			}
			mu.Lock()
			postsBeforeRec2 := postCalls
			listData = nil
			listMore = false
			mu.Unlock()

			rec2Early, err := mgr.Reconcile(ctx, res2.ID)
			if err != nil || rec2Early.Status != payments.StatusPending {
				t.Fatalf("early Reconcile (<5m) = (%+v, %v), want pending", rec2Early, err)
			}
			if _, err := mgr.Cancel(ctx, res2.ID); !errors.Is(err, payments.ErrInvalidState) {
				t.Fatalf("early Cancel (<5m) = %v, want ErrInvalidState", err)
			}

			mu.Lock()
			now = now.Add(6 * time.Minute)
			mu.Unlock()

			rec2, err := mgr.Reconcile(ctx, res2.ID)
			if err != nil {
				t.Fatalf("Reconcile absent (>=5m): %v", err)
			}
			if rec2.Status != payments.StatusFailed {
				t.Fatalf("Reconcile absent status = %q, want failed", rec2.Status)
			}
			mu.Lock()
			if postCalls != postsBeforeRec2 {
				mu.Unlock()
				t.Fatalf("read-only Reconcile sent POST: %d -> %d", postsBeforeRec2, postCalls)
			}
			mu.Unlock()
			canceled, err := mgr.Cancel(ctx, res2.ID)
			if err != nil || canceled.Status != payments.StatusCanceled {
				t.Fatalf("Cancel after failed pending: (%+v, %v), want canceled", canceled, err)
			}

			// Late payment_intent.succeeded webhook arrives for the locally canceled placeholder.
			latePayload := []byte(`{"id":"evt_late_i1","type":"payment_intent.succeeded","data":{"object":{"id":"pi_late_i1","status":"succeeded","amount":4900,"amount_received":4900,"currency":"usd","payment_method":"pm_g","metadata":{"tjo_idempotency_key":"renew-g-2"}}}}`)
			if err := mgr.ApplyWebhook(ctx, "stripe", &webhook.InboundEvent{
				Provider: "stripe", EventType: "payment_intent.succeeded", Payload: latePayload,
			}); err != nil {
				t.Fatalf("ApplyWebhook late succeeded on locally canceled pending: %v", err)
			}
			adopted, err := mgr.GetIntent(ctx, res2.ID)
			if err != nil {
				t.Fatal(err)
			}
			if adopted.Status != payments.StatusSucceeded || adopted.ProviderID != "pi_late_i1" || adopted.CapturedAmount.Amount != 4900 {
				t.Fatalf("late webhook did not adopt locally canceled pending row: %+v", adopted)
			}

			// Case 3: has_more=true, but page reaches an intent created before CreatedAt - 1h ->
			// proves absence on page 1 (I3) and marks failed once >= 5m elapsed.
			res3, err3 := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
				Amount: money.New(4900, "USD"), CustomerID: "cus_g", MethodID: "pm_g",
				OffSession: true, IdempotencyKey: "renew-g-3",
			})
			if err3 == nil || res3 == nil {
				t.Fatalf("429 CreateIntent #3 = (%+v, %v), want (reserved, err)", res3, err3)
			}
			mu.Lock()
			oldCreated := now.Add(-2 * time.Hour).Unix()
			now = now.Add(6 * time.Minute)
			listBefore3 := listCalls
			listData = []map[string]any{{"id": "pi_older", "status": "succeeded", "created": oldCreated, "amount": 100, "currency": "usd"}}
			listMore = true
			mu.Unlock()
			rec3, err := mgr.Reconcile(ctx, res3.ID)
			if err != nil {
				t.Fatalf("Reconcile created-cutoff: %v", err)
			}
			if rec3.Status != payments.StatusFailed {
				t.Fatalf("created-cutoff Reconcile status = %q, want failed", rec3.Status)
			}
			mu.Lock()
			if listCalls-listBefore3 != 1 {
				mu.Unlock()
				t.Fatalf("created-cutoff listCalls = %d, want 1 page", listCalls-listBefore3)
			}
			mu.Unlock()

			// Case 4: has_more=true with newer/missing created -> Reconcile keeps pending,
			// but Cancel past 5m still locally cancels to avoid wedging the team (I3).
			res4, err4 := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
				Amount: money.New(4900, "USD"), CustomerID: "cus_g", MethodID: "pm_g",
				OffSession: true, IdempotencyKey: "renew-g-4",
			})
			if err4 == nil || res4 == nil {
				t.Fatalf("429 CreateIntent #4 = (%+v, %v), want (reserved, err)", res4, err4)
			}
			mu.Lock()
			now = now.Add(6 * time.Minute)
			listData = []map[string]any{{"id": "pi_newer", "status": "succeeded", "amount": 100, "currency": "usd"}}
			listMore = true
			mu.Unlock()
			rec4, err := mgr.Reconcile(ctx, res4.ID)
			if err != nil || rec4.Status != payments.StatusPending {
				t.Fatalf("truncated Reconcile = (%+v, %v), want pending", rec4, err)
			}
			canceled4, err := mgr.Cancel(ctx, res4.ID)
			if err != nil || canceled4.Status != payments.StatusCanceled {
				t.Fatalf("Cancel past 5m with truncated list = (%+v, %v), want canceled", canceled4, err)
			}

			// Case 5: bare decorator without Unwrap() or PendingIntentFinder ->
			// Cancel still unblocks once >= 5m elapsed (I5).
			bareMgr, err := payments.NewManager(db, eng.dialect, payments.WithClock(clock))
			if err != nil {
				t.Fatal(err)
			}
			if err := bareMgr.RegisterDriver(bareStripeWrapper{sd}); err != nil {
				t.Fatal(err)
			}
			res5, err5 := bareMgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
				Amount: money.New(4900, "USD"), CustomerID: "cus_g", MethodID: "pm_g",
				OffSession: true, IdempotencyKey: "renew-g-5",
			})
			if err5 == nil || res5 == nil {
				t.Fatalf("429 CreateIntent #5 = (%+v, %v), want (reserved, err)", res5, err5)
			}
			mu.Lock()
			now = now.Add(6 * time.Minute)
			mu.Unlock()
			canceled5, err := bareMgr.Cancel(ctx, res5.ID)
			if err != nil || canceled5.Status != payments.StatusCanceled {
				t.Fatalf("Cancel behind bare decorator past 5m = (%+v, %v), want canceled", canceled5, err)
			}
		})
	}
}

type nonComparableDecorator struct {
	payments.Driver
	tags []string
}

func (w nonComparableDecorator) Unwrap() payments.Driver { return w.Driver }

type cyclicDecorator struct {
	payments.Driver
	next *cyclicDecorator
	hops int
}

func (c *cyclicDecorator) Unwrap() payments.Driver {
	c.hops++
	return c.next
}

// Regression (#236 J3, #259): unwrapDriver must never panic when unwrapping
// nested non-comparable decorators (such as structs containing slices) and must
// terminate within a bounded hop limit on cyclic Unwrap chains.
func TestDriverUnwrapSafetyNonComparableAndCycles(t *testing.T) {
	eng := testEngines(t)[0]
	db := eng.open(t)
	mgr, err := payments.NewManager(db, eng.dialect)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Nested non-comparable decorator wrapping FakeDriver (which implements CustomerDriver).
	fd := payments.NewFakeDriver()
	nested := nonComparableDecorator{
		Driver: nonComparableDecorator{Driver: fd, tags: []string{"inner"}},
		tags:   []string{"outer"},
	}
	if err := mgr.RegisterDriver(nested); err != nil {
		t.Fatal(err)
	}
	cusID, err := mgr.CreateCustomer(context.Background(), "fake", payments.CreateCustomerRequest{
		Name: "J3", IdempotencyKey: "j3-nested",
	})
	if err != nil || cusID == "" {
		t.Fatalf("CreateCustomer through nested non-comparable decorators = (%q, %v)", cusID, err)
	}

	// Cyclic Unwrap chain A -> B -> A must stop cleanly without hanging.
	mgr2, err := payments.NewManager(db, eng.dialect)
	if err != nil {
		t.Fatal(err)
	}
	a := &cyclicDecorator{Driver: fd}
	b := &cyclicDecorator{Driver: fd, next: a}
	a.next = b
	if err := mgr2.RegisterDriver(a); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr2.CreateCustomer(context.Background(), "fake", payments.CreateCustomerRequest{
		Name: "J3-cycle", IdempotencyKey: "j3-cycle",
	}); !errors.Is(err, payments.ErrUnsupported) {
		t.Fatalf("CreateCustomer through cyclic decorator = %v, want ErrUnsupported", err)
	}
	if a.hops+b.hops > 32 {
		t.Fatalf("cyclic decorator unwrapped %d times, want bounded <= 32", a.hops+b.hops)
	}
}

// Regression (#264): Stripe caches idempotent responses (including 4xx errors)
// for 24h per Idempotency-Key. If Manager.Cancel is refused while a
// PaymentIntent is processing, a subsequent Manager.Cancel call after the
// intent becomes cancelable must use a fresh Idempotency-Key instead of
// receiving the cached 400 refusal, while transport retries within one Cancel
// call keep the same key and an already-canceled intent recovers via Reconcile.
func TestStripeCancelRetriesWithFreshKeyAfterCachedRefusal(t *testing.T) {
	for _, eng := range testEngines(t) {
		t.Run(eng.name, func(t *testing.T) {
			type cachedResp struct {
				status int
				body   []byte
			}
			var (
				mu             sync.Mutex
				piStatus       = "processing"
				failNext503    bool
				cancelKeys     []string
				cancelKeyCache = map[string]cachedResp{}
				nextPI         int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseForm()
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents":
					mu.Lock()
					nextPI++
					id := fmt.Sprintf("pi_cancel_%d", nextPI)
					st := piStatus
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id":            id,
						"status":        st,
						"amount":        1900,
						"currency":      "usd",
						"client_secret": "cs_" + id,
					})
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cancel"):
					id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/payment_intents/"), "/cancel")
					key := r.Header.Get("Idempotency-Key")
					mu.Lock()
					cancelKeys = append(cancelKeys, key)
					if key != "" {
						if cached, ok := cancelKeyCache[key]; ok {
							mu.Unlock()
							w.WriteHeader(cached.status)
							_, _ = w.Write(cached.body)
							return
						}
					}
					if failNext503 {
						failNext503 = false
						mu.Unlock()
						w.WriteHeader(http.StatusServiceUnavailable)
						_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "api_error", "message": "transient 503"}})
						return
					}
					var resp cachedResp
					if piStatus == "processing" || piStatus == "canceled" {
						resp.status = http.StatusBadRequest
						resp.body, _ = json.Marshal(map[string]any{"error": map[string]any{
							"type":    "invalid_request_error",
							"code":    "payment_intent_unexpected_state",
							"message": "cannot cancel PaymentIntent in status " + piStatus,
						}})
					} else {
						piStatus = "canceled"
						resp.status = http.StatusOK
						resp.body, _ = json.Marshal(map[string]any{
							"id":       id,
							"status":   "canceled",
							"amount":   1900,
							"currency": "usd",
						})
					}
					if key != "" {
						cancelKeyCache[key] = resp
					}
					mu.Unlock()
					w.WriteHeader(resp.status)
					_, _ = w.Write(resp.body)
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/payment_intents/"):
					id := strings.TrimPrefix(r.URL.Path, "/v1/payment_intents/")
					mu.Lock()
					st := piStatus
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id":       id,
						"status":   st,
						"amount":   1900,
						"currency": "usd",
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			db := eng.open(t)
			mgr, err := payments.NewManager(db, eng.dialect)
			if err != nil {
				t.Fatal(err)
			}
			if err := mgr.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			sd, err := payments.NewStripeDriver("sk_test_cancel264",
				payments.WithStripeBaseURL(srv.URL),
				payments.WithStripeHTTPClient(&http.Client{}),
			)
			if err != nil {
				t.Fatal(err)
			}
			if err := mgr.RegisterDriver(sd); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()

			// 1. Create PI in processing -> first Cancel refused and cached by Stripe.
			in1, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
				Amount: money.New(1900, "USD"), IdempotencyKey: "cancel264-1",
			})
			if err != nil {
				t.Fatalf("CreateIntent: %v", err)
			}
			if _, err := mgr.Cancel(ctx, in1.ID); err == nil {
				t.Fatal("first Cancel while processing succeeded, want refusal")
			}

			// PI becomes cancelable -> second Cancel must use a fresh key and succeed.
			mu.Lock()
			piStatus = "requires_payment_method"
			mu.Unlock()
			canceled1, err := mgr.Cancel(ctx, in1.ID)
			if err != nil || canceled1.Status != payments.StatusCanceled {
				t.Fatalf("second Cancel after processing cleared = (%+v, %v), want canceled", canceled1, err)
			}
			mu.Lock()
			if len(cancelKeys) < 2 || cancelKeys[0] == "" || cancelKeys[1] == "" || cancelKeys[0] == cancelKeys[1] {
				mu.Unlock()
				t.Fatalf("expected distinct non-empty cancel keys across calls, got %v", cancelKeys)
			}
			mu.Unlock()

			// 2. Already canceled at Stripe (lost response) -> fresh-key Cancel gets
			// 400 "already canceled" and recovers via read-only Reconcile.
			mu.Lock()
			piStatus = "requires_payment_method"
			mu.Unlock()
			in2, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
				Amount: money.New(1900, "USD"), IdempotencyKey: "cancel264-2",
			})
			if err != nil {
				t.Fatalf("CreateIntent #2: %v", err)
			}
			mu.Lock()
			piStatus = "canceled"
			mu.Unlock()
			canceled2, err := mgr.Cancel(ctx, in2.ID)
			if err != nil || canceled2.Status != payments.StatusCanceled {
				t.Fatalf("Cancel on already-canceled remote PI = (%+v, %v), want canceled", canceled2, err)
			}

			// 3. Transport retry inside one Cancel call reuses the exact same key.
			sdRetry, err := payments.NewStripeDriver("sk_test_cancel264_retry",
				payments.WithStripeBaseURL(srv.URL),
			)
			if err != nil {
				t.Fatal(err)
			}
			mgrRetry, err := payments.NewManager(db, eng.dialect)
			if err != nil {
				t.Fatal(err)
			}
			if err := mgrRetry.RegisterDriver(sdRetry); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			piStatus = "requires_payment_method"
			cancelKeys = nil
			failNext503 = true
			mu.Unlock()
			in3, err := mgrRetry.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
				Amount: money.New(1900, "USD"), IdempotencyKey: "cancel264-3",
			})
			if err != nil {
				t.Fatalf("CreateIntent #3: %v", err)
			}
			canceled3, err := mgrRetry.Cancel(ctx, in3.ID)
			if err != nil || canceled3.Status != payments.StatusCanceled {
				t.Fatalf("Cancel with transient 503 retry = (%+v, %v), want canceled", canceled3, err)
			}
			mu.Lock()
			if len(cancelKeys) != 2 || cancelKeys[0] == "" || cancelKeys[0] != cancelKeys[1] {
				mu.Unlock()
				t.Fatalf("transport retry within one Cancel should reuse one key, got %v", cancelKeys)
			}
			mu.Unlock()
		})
	}
}
