package payments_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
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

type conformanceHarness struct {
	name            string
	driver          payments.Driver
	supportsManual  bool
	supportsMethods bool
	asyncRefunds    bool
	needsConfirm    bool // true for Klarna's 2-step session -> Confirm(authorization_token) -> order flow
	confirmToken    string
	confirmPayment  func(t *testing.T, webhookURL string, intent *payments.Intent) *http.Request
	confirmRefund   func(t *testing.T, webhookURL string, intent *payments.Intent, ref *payments.Refund, ok bool) *http.Request
	tamperedWebhook func(t *testing.T, webhookURL string, intent *payments.Intent) *http.Request
}

// TestDriverConformance runs the shared payments conformance suite against
// every shipped driver (fake, stripe, klarna, swish) through a real chi router
// and webhook.Inbound.
func TestDriverConformance(t *testing.T) {
	harnesses := []func(t *testing.T) conformanceHarness{
		newFakeHarness,
		newStripeHarness,
		newKlarnaHarness,
		newSwishHarness,
	}

	for _, build := range harnesses {
		h := build(t)
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			dbPath := filepath.Join(t.TempDir(), h.name+".db")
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
			if err := mgr.RegisterDriver(h.driver); err != nil {
				t.Fatal(err)
			}

			wh, err := mgr.WebhookHandler(h.driver.Name(), inbound)
			if err != nil {
				t.Fatalf("WebhookHandler: %v", err)
			}
			r := chi.NewRouter()
			r.Post("/webhooks/"+h.driver.Name(), wh.ServeHTTP)
			srv := httptest.NewServer(r)
			defer srv.Close()
			whURL := srv.URL + "/webhooks/" + h.driver.Name()

			if err := jm.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = jm.Shutdown(stopCtx)
			}()

			// 1. Create intent.
			intent, err := mgr.CreateIntent(ctx, h.driver.Name(), payments.CreateIntentRequest{
				Amount:         money.New(10000, "SEK"),
				CustomerID:     "cus_conf_1",
				Reference:      "ord_conf_1",
				Description:    "Conformance order",
				IdempotencyKey: "conf-pay-1",
				Lines: []payments.LineItem{{
					Name:      "Coffee",
					Quantity:  1,
					UnitPrice: money.New(10000, "SEK"),
					TaxRateBP: 2500,
					Total:     money.New(10000, "SEK"),
				}},
			})
			if err != nil {
				t.Fatalf("CreateIntent: %v", err)
			}
			if intent.ProviderID == "" {
				t.Fatalf("empty ProviderID: %+v", intent)
			}

			// Optional 2-step confirmation (e.g. Klarna authorization_token -> order_id).
			if h.needsConfirm {
				intent, err = mgr.Confirm(ctx, intent.ID, payments.ConfirmRequest{
					AuthorizationToken: h.confirmToken,
					Lines: []payments.LineItem{{
						Name:      "Coffee",
						Quantity:  1,
						UnitPrice: money.New(10000, "SEK"),
						TaxRateBP: 2500,
						Total:     money.New(10000, "SEK"),
					}},
				})
				if err != nil {
					t.Fatalf("Confirm: %v", err)
				}
			}

			// 2. Tampered webhook is rejected (400).
			badResp, err := http.DefaultClient.Do(h.tamperedWebhook(t, whURL, intent))
			if err != nil {
				t.Fatal(err)
			}
			_ = badResp.Body.Close()
			if badResp.StatusCode != http.StatusBadRequest {
				t.Fatalf("tampered webhook status = %d, want 400", badResp.StatusCode)
			}

			// 3. Verified webhook confirms payment (or driver already succeeded).
			if intent.Status != payments.StatusSucceeded {
				resp, err := http.DefaultClient.Do(h.confirmPayment(t, whURL, intent))
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusAccepted {
					t.Fatalf("confirm webhook status = %d, want 202", resp.StatusCode)
				}
				waitForCondition(t, 5*time.Second, func() bool {
					cur, err := mgr.GetIntent(ctx, intent.ID)
					return err == nil && cur.Status == payments.StatusSucceeded && cur.CapturedAmount.Amount == 10000
				})
			}

			// 4. Partial refund (4000 SEK), async confirmation if applicable, plus over-refund guard.
			part := money.New(4000, "SEK")
			ref, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{
				Amount:         &part,
				Reason:         "requested_by_customer",
				IdempotencyKey: "conf-ref-1",
			})
			if err != nil {
				t.Fatalf("partial Refund: %v", err)
			}
			if h.asyncRefunds {
				if ref.Status != payments.RefundStatusPending {
					t.Fatalf("async refund initial status = %s, want pending", ref.Status)
				}
				resp, err := http.DefaultClient.Do(h.confirmRefund(t, whURL, intent, ref, true))
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusAccepted {
					t.Fatalf("refund callback status = %d, want 202", resp.StatusCode)
				}
				waitForCondition(t, 5*time.Second, func() bool {
					list, err := mgr.ListRefunds(ctx, intent.ID)
					return err == nil && len(list) == 1 && list[0].Status == payments.RefundStatusSucceeded
				})
			} else if ref.Status != payments.RefundStatusSucceeded {
				t.Fatalf("refund status = %s, want succeeded", ref.Status)
			}

			tooMuch := money.New(6001, "SEK")
			if _, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{Amount: &tooMuch}); !errors.Is(err, payments.ErrRefundExceedsCaptured) {
				t.Fatalf("over-refund err = %v, want ErrRefundExceedsCaptured", err)
			}

			// 5. Cancel an uncaptured intent.
			canIntent, err := mgr.CreateIntent(ctx, h.driver.Name(), payments.CreateIntentRequest{
				Amount:         money.New(5000, "SEK"),
				CaptureMode:    map[bool]payments.CaptureMode{true: payments.CaptureManual, false: payments.CaptureAutomatic}[h.supportsManual],
				CustomerID:     "cus_conf_2",
				Reference:      "ord_conf_cancel",
				IdempotencyKey: "conf-cancel-1",
			})
			if err != nil {
				t.Fatalf("CreateIntent(cancel): %v", err)
			}
			if h.needsConfirm {
				canIntent, err = mgr.Confirm(ctx, canIntent.ID, payments.ConfirmRequest{AuthorizationToken: h.confirmToken})
				if err != nil {
					t.Fatalf("Confirm(cancel): %v", err)
				}
			}
			canceled, err := mgr.Cancel(ctx, canIntent.ID)
			if err != nil || canceled.Status != payments.StatusCanceled {
				t.Fatalf("Cancel = %+v, %v", canceled, err)
			}

			// 6. Capabilities: manual capture and saved methods either work or return ErrUnsupported.
			if !h.supportsManual {
				_, err := mgr.CreateIntent(ctx, h.driver.Name(), payments.CreateIntentRequest{
					Amount:      money.New(1000, "SEK"),
					CaptureMode: payments.CaptureManual,
				})
				if !errors.Is(err, payments.ErrUnsupported) {
					t.Fatalf("manual capture on unsupported driver err = %v, want ErrUnsupported", err)
				}
			}
			if !h.supportsMethods {
				_, err := mgr.SaveMethod(ctx, h.driver.Name(), payments.SaveMethodRequest{
					CustomerID:       "cus_conf_1",
					ProviderMethodID: "pm_1",
				})
				if !errors.Is(err, payments.ErrUnsupported) {
					t.Fatalf("SaveMethod on unsupported driver err = %v, want ErrUnsupported", err)
				}
			}
		})
	}
}

func newFakeHarness(t *testing.T) conformanceHarness {
	t.Helper()
	fake := payments.NewFakeDriver()
	return conformanceHarness{
		name:            "fake",
		driver:          fake,
		supportsManual:  true,
		supportsMethods: true,
		confirmPayment: func(t *testing.T, whURL string, intent *payments.Intent) *http.Request {
			capAmt := intent.Amount.Amount
			req, err := fake.NewWebhookRequest(whURL, "evt_fake_ok", "payment.succeeded", payments.FakeWebhookPayload{
				ProviderIntentID: intent.ProviderID,
				Status:           payments.StatusSucceeded,
				CapturedAmount:   &capAmt,
			}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			return req
		},
		tamperedWebhook: func(t *testing.T, whURL string, intent *payments.Intent) *http.Request {
			req, err := fake.NewWebhookRequest(whURL, "evt_fake_bad", "payment.succeeded", payments.FakeWebhookPayload{
				ProviderIntentID: intent.ProviderID,
				Status:           payments.StatusSucceeded,
			}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(webhook.SignatureHeader, fmt.Sprintf("t=%d,v1=deadbeef", time.Now().Unix()))
			return req
		},
	}
}

func newStripeHarness(t *testing.T) conformanceHarness {
	t.Helper()
	const (
		apiKey = "sk_test_conf_stripe"
		secret = "whsec_conf_stripe"
	)
	var (
		mu  sync.Mutex
		seq int
	)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents":
			mu.Lock()
			seq++
			id := fmt.Sprintf("pi_conf_%d", seq)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            id,
				"status":        "requires_payment_method",
				"amount":        10000,
				"currency":      r.FormValue("currency"),
				"client_secret": id + "_sec",
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cancel"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "pi_conf_2", "status": "canceled"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "re_conf_1", "amount": 4000, "currency": "sek", "status": "succeeded"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(api.Close)

	d, err := payments.NewStripeDriver(apiKey,
		payments.WithStripeBaseURL(api.URL),
		payments.WithStripeWebhookSecrets(secret),
	)
	if err != nil {
		t.Fatal(err)
	}
	return conformanceHarness{
		name:            "stripe",
		driver:          d,
		supportsManual:  true,
		supportsMethods: true,
		confirmPayment: func(t *testing.T, whURL string, intent *payments.Intent) *http.Request {
			body := fmt.Sprintf(`{"id":"evt_st_1","type":"payment_intent.succeeded","data":{"object":{"id":%q,"status":"succeeded","amount":10000,"amount_received":10000,"currency":"sek"}}}`, intent.ProviderID)
			req, _ := http.NewRequest(http.MethodPost, whURL, bytes.NewBufferString(body))
			req.Header.Set("Stripe-Signature", webhook.SignStripe([]byte(body), secret, time.Now()))
			return req
		},
		tamperedWebhook: func(t *testing.T, whURL string, intent *payments.Intent) *http.Request {
			body := fmt.Sprintf(`{"id":"evt_st_bad","type":"payment_intent.succeeded","data":{"object":{"id":%q}}}`, intent.ProviderID)
			req, _ := http.NewRequest(http.MethodPost, whURL, bytes.NewBufferString(body))
			req.Header.Set("Stripe-Signature", fmt.Sprintf("t=%d,v1=deadbeef", time.Now().Unix()))
			return req
		},
	}
}

func newKlarnaHarness(t *testing.T) conformanceHarness {
	t.Helper()
	const (
		user   = "PK12345_test"
		pass   = "klarna_secret_pw"
		secret = "whsec_conf_klarna"
	)
	var (
		mu  sync.Mutex
		seq int
	)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != user || p != pass {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/payments/v1/sessions":
			mu.Lock()
			seq++
			id := fmt.Sprintf("ksess_%d", seq)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"session_id": id, "client_token": "tok_" + id})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/payments/v1/authorizations/") && strings.HasSuffix(r.URL.Path, "/order"):
			mu.Lock()
			seq++
			id := fmt.Sprintf("kord_%d", seq)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"order_id": id, "fraud_status": "ACCEPTED", "redirect_url": "https://shop.example/thanks"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/captures"):
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cancel"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/refunds"):
			w.Header().Set("Refund-Id", "kref_1")
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(api.Close)

	d, err := payments.NewKlarnaDriver(user, pass,
		payments.WithKlarnaBaseURL(api.URL),
		payments.WithKlarnaWebhookSecrets(secret),
	)
	if err != nil {
		t.Fatal(err)
	}
	return conformanceHarness{
		name:           "klarna",
		driver:         d,
		supportsManual: true,
		needsConfirm:   true,
		confirmToken:   "auth_tok_conf",
		confirmPayment: func(t *testing.T, whURL string, intent *payments.Intent) *http.Request {
			body := fmt.Sprintf(`{"event_type":"ORDER_CAPTURED","order_id":%q,"captured_amount":10000}`, intent.ProviderID)
			req, _ := http.NewRequest(http.MethodPost, whURL, bytes.NewBufferString(body))
			req.Header.Set(webhook.EventIDHeader, "evt_kl_1")
			req.Header.Set(webhook.EventTypeHeader, "ORDER_CAPTURED")
			req.Header.Set(webhook.SignatureHeader, webhook.Sign("evt_kl_1", []byte(body), secret, time.Now()))
			return req
		},
		tamperedWebhook: func(t *testing.T, whURL string, intent *payments.Intent) *http.Request {
			body := fmt.Sprintf(`{"event_type":"ORDER_CAPTURED","order_id":%q}`, intent.ProviderID)
			req, _ := http.NewRequest(http.MethodPost, whURL, bytes.NewBufferString(body))
			req.Header.Set(webhook.EventIDHeader, "evt_kl_bad")
			req.Header.Set(webhook.EventTypeHeader, "ORDER_CAPTURED")
			req.Header.Set(webhook.SignatureHeader, fmt.Sprintf("t=%d,v1=deadbeef", time.Now().Unix()))
			return req
		},
	}
}

func newSwishHarness(t *testing.T) conformanceHarness {
	t.Helper()
	const cbToken = "swish_cb_secret_token"

	var (
		mu        sync.Mutex
		payStatus = map[string]string{}
		refStatus = map[string]string{}
		refParent = map[string]string{}
	)

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/paymentrequests/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v2/paymentrequests/")
			mu.Lock()
			payStatus[id] = "CREATED"
			mu.Unlock()
			w.Header().Set("PaymentRequestToken", "swish_app_tok_123")
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v2/paymentrequests/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v2/paymentrequests/")
			mu.Lock()
			st := payStatus[id]
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":               id,
				"paymentReference": "BANKREF_" + id[:8],
				"status":           st,
			})
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/api/v2/paymentrequests/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v2/paymentrequests/")
			mu.Lock()
			payStatus[id] = "CANCELLED"
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/refunds/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v2/refunds/")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			parent, _ := body["payerPaymentReference"].(string)
			mu.Lock()
			refStatus[id] = "CREATED"
			refParent[id] = parent
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v2/refunds/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v2/refunds/")
			mu.Lock()
			st := refStatus[id]
			parent := refParent[id]
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                       id,
				"originalPaymentReference": "BANKREF_1",
				"payerPaymentReference":    parent,
				"status":                   st,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(api.Close)

	d, err := payments.NewSwishDriver(payments.SwishConfig{
		PayeeAlias:  "1231181189",
		CallbackURL: "https://shop.example/webhooks/swish",
		BaseURL:     api.URL,
	}, payments.WithSwishCallbackToken(cbToken))
	if err != nil {
		t.Fatal(err)
	}
	return conformanceHarness{
		name:         "swish",
		driver:       d,
		asyncRefunds: true,
		confirmPayment: func(t *testing.T, whURL string, intent *payments.Intent) *http.Request {
			mu.Lock()
			payStatus[intent.ProviderID] = "PAID"
			mu.Unlock()
			body := fmt.Sprintf(`{"id":%q,"payeePaymentReference":%q,"paymentReference":"BANKREF_1","status":"PAID","amount":100.00,"currency":"SEK"}`,
				intent.ProviderID, intent.Reference)
			req, _ := http.NewRequest(http.MethodPost, whURL, bytes.NewBufferString(body))
			req.Header.Set(payments.SwishCallbackTokenHeader, cbToken)
			return req
		},
		confirmRefund: func(t *testing.T, whURL string, intent *payments.Intent, ref *payments.Refund, ok bool) *http.Request {
			status := "PAID"
			errMsg := ""
			if !ok {
				status = "ERROR"
				errMsg = "Bank rejected refund"
			}
			mu.Lock()
			refStatus[ref.ProviderRefundID] = status
			mu.Unlock()
			body := fmt.Sprintf(`{"id":%q,"originalPaymentReference":"BANKREF_1","payerPaymentReference":%q,"status":%q,"amount":40.00,"currency":"SEK","errorMessage":%q}`,
				ref.ProviderRefundID, intent.ProviderID, status, errMsg)
			req, _ := http.NewRequest(http.MethodPost, whURL, bytes.NewBufferString(body))
			req.Header.Set(payments.SwishCallbackTokenHeader, cbToken)
			return req
		},
		tamperedWebhook: func(t *testing.T, whURL string, intent *payments.Intent) *http.Request {
			body := fmt.Sprintf(`{"id":%q,"status":"PAID"}`, intent.ProviderID)
			req, _ := http.NewRequest(http.MethodPost, whURL, bytes.NewBufferString(body))
			req.Header.Set(payments.SwishCallbackTokenHeader, "wrong-token")
			return req
		},
	}
}

// Klarna two-step checkout: CreateIntent (session) -> Confirm (authorization
// token replaces ProviderID with order_id) -> manual partial capture -> Reconcile.
func TestKlarnaSessionConfirmAndManualPartialCapture(t *testing.T) {
	ctx := context.Background()
	const (
		user = "PK_test_user"
		pass = "super_secret_klarna_pw"
	)

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/payments/v1/sessions":
			_ = json.NewEncoder(w).Encode(map[string]any{"session_id": "ksess_42", "client_token": "ctok_42"})
		case r.Method == http.MethodPost && r.URL.Path == "/payments/v1/authorizations/auth_ok/order":
			var body struct {
				OrderAmount int64 `json:"order_amount"`
				OrderLines  []struct {
					TotalAmount int64 `json:"total_amount"`
				} `json:"order_lines"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			var lineSum int64
			for _, ol := range body.OrderLines {
				lineSum += ol.TotalAmount
			}
			if body.OrderAmount != lineSum {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error_code": "BAD_VALUE", "error_messages": []string{"order_amount != sum(order_lines)"}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"order_id": "kord_42", "fraud_status": "ACCEPTED"})
		case r.Method == http.MethodPost && r.URL.Path == "/payments/v1/authorizations/auth_bad/order":
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error_code": "BAD_VALUE", "error_messages": []string{"Invalid authorization token"}})
		case r.Method == http.MethodPost && r.URL.Path == "/ordermanagement/v1/orders/kord_42/captures":
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && r.URL.Path == "/ordermanagement/v1/orders/kord_42":
			_ = json.NewEncoder(w).Encode(map[string]any{"order_id": "kord_42", "status": "PART_CAPTURED", "captured_amount": 20000})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()

	db, _ := sql.Open("sqlite", ":memory:")
	db.SetMaxOpenConns(1)
	defer db.Close()
	mgr, _ := payments.NewManager(db, jobs.DialectSQLite)
	_ = mgr.Migrate(ctx)

	kd, err := payments.NewKlarnaDriver(user, pass, payments.WithKlarnaBaseURL(api.URL))
	if err != nil {
		t.Fatal(err)
	}
	_ = mgr.RegisterDriver(kd)

	// Step 1: Create Klarna session with explicit order lines.
	sess, err := mgr.CreateIntent(ctx, "klarna", payments.CreateIntentRequest{
		Amount:      money.New(25000, "SEK"),
		CaptureMode: payments.CaptureManual,
		Reference:   "ord_kl_42",
		Description: "Coffee grinder",
		Lines: []payments.LineItem{{
			Name:      "Coffee grinder",
			Quantity:  1,
			UnitPrice: money.New(25000, "SEK"),
			TaxRateBP: 2500,
			Total:     money.New(25000, "SEK"),
		}},
	})
	if err != nil || sess.ProviderID != "ksess_42" || sess.ClientSecret != "ctok_42" || sess.Status != payments.StatusRequiresAction {
		t.Fatalf("session intent = %+v, %v", sess, err)
	}

	// Bad authorization token returns permanent *KlarnaError without leaking password.
	_, err = mgr.Confirm(ctx, sess.ID, payments.ConfirmRequest{AuthorizationToken: "auth_bad"})
	var ke *payments.KlarnaError
	if !errors.As(err, &ke) || ke.ErrorCode != "BAD_VALUE" || !ke.Permanent() {
		t.Fatalf("bad auth err = %v, want permanent *KlarnaError BAD_VALUE", err)
	}
	if strings.Contains(err.Error(), pass) {
		t.Fatalf("Klarna error leaked password: %v", err)
	}

	// Step 2: Confirm with authorization_token and a discounted line without explicit Total ->
	// order_amount must equal UnitPrice*Qty - DiscountAmount, ProviderID becomes kord_42, status authorized.
	ord, err := mgr.Confirm(ctx, sess.ID, payments.ConfirmRequest{
		AuthorizationToken: "auth_ok",
		Lines: []payments.LineItem{{
			Name:           "Coffee grinder",
			Quantity:       1,
			UnitPrice:      money.New(27500, "SEK"),
			DiscountAmount: money.New(2500, "SEK"),
			TaxRateBP:      2500,
		}},
	})
	if err != nil || ord.ProviderID != "kord_42" || ord.Status != payments.StatusAuthorized {
		t.Fatalf("confirmed order = %+v, %v", ord, err)
	}
	if (&payments.KlarnaError{HTTPStatus: http.StatusConflict}).Permanent() {
		t.Fatal("Klarna HTTP 409 must not be treated as permanent")
	}
	if (&payments.SwishError{HTTPStatus: http.StatusConflict}).Permanent() {
		t.Fatal("Swish HTTP 409 must not be treated as permanent")
	}

	// Step 3: Partial capture + Reconcile via FetchIntent.
	partCap := money.New(20000, "SEK")
	captured, err := mgr.Capture(ctx, ord.ID, &partCap)
	if err != nil || captured.Status != payments.StatusSucceeded || captured.CapturedAmount.Amount != 20000 {
		t.Fatalf("partial Capture = %+v, %v", captured, err)
	}
	reconciled, err := mgr.Reconcile(ctx, ord.ID)
	if err != nil || reconciled.Status != payments.StatusSucceeded {
		t.Fatalf("Reconcile = %+v, %v", reconciled, err)
	}
}

// Regression X4: Confirm's default Idempotency-Key must be deterministic on
// (intent, MethodID, AuthorizationToken) so retrying Klarna Confirm with the
// same authorization token after a timeout reuses the exact same key (preventing
// duplicate Klarna orders), while a new token gets a fresh key.
func TestKlarnaConfirmIdempotencyAndSwishRefFallback(t *testing.T) {
	ctx := context.Background()
	var (
		mu   sync.Mutex
		keys []string
	)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/payments/v1/sessions":
			_ = json.NewEncoder(w).Encode(map[string]any{"session_id": "ksess_x4", "client_token": "ctok_x4"})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/payments/v1/authorizations/"):
			mu.Lock()
			keys = append(keys, r.Header.Get("Klarna-Idempotency-Key"))
			n := len(keys)
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"order_id": "kord_x4", "fraud_status": "ACCEPTED"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()

	db, _ := sql.Open("sqlite", ":memory:")
	db.SetMaxOpenConns(1)
	defer db.Close()
	mgr, _ := payments.NewManager(db, jobs.DialectSQLite)
	_ = mgr.Migrate(ctx)

	kd, _ := payments.NewKlarnaDriver("u", "p",
		payments.WithKlarnaBaseURL(api.URL),
		payments.WithKlarnaHTTPClient(&http.Client{}),
	)
	_ = mgr.RegisterDriver(kd)

	sess, err := mgr.CreateIntent(ctx, "klarna", payments.CreateIntentRequest{
		Amount: money.New(10000, "SEK"),
		Lines:  []payments.LineItem{{Name: "Item", Quantity: 1, UnitPrice: money.New(10000, "SEK"), Total: money.New(10000, "SEK")}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// First Confirm times out; retry with same AuthorizationToken must reuse the exact same key.
	if _, err := mgr.Confirm(ctx, sess.ID, payments.ConfirmRequest{AuthorizationToken: "tok_same"}); err == nil {
		t.Fatal("expected timeout error on first Confirm")
	}
	if _, err := mgr.Confirm(ctx, sess.ID, payments.ConfirmRequest{AuthorizationToken: "tok_same"}); err != nil {
		t.Fatalf("retry Confirm failed: %v", err)
	}
	if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("Klarna-Idempotency-Key on retry = %v, want two identical non-empty keys", keys)
	}

	// Swish refund callback whose payerPaymentReference is an unrelated merchant
	// reference must still match the intent via originalPaymentReference -> provider_reference.
	swish, _ := payments.NewSwishDriver(payments.SwishConfig{
		PayeeAlias:  "1231181189",
		CallbackURL: "https://shop.example/webhooks/swish",
	}, payments.WithSwishVerifyCallbacksViaAPI(false))
	_ = mgr.RegisterDriver(swish)

	swAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer swAPI.Close()
	swish2, _ := payments.NewSwishDriver(payments.SwishConfig{
		PayeeAlias:  "1231181189",
		CallbackURL: "https://shop.example/webhooks/swish",
		BaseURL:     swAPI.URL,
	}, payments.WithSwishVerifyCallbacksViaAPI(false))
	_ = mgr.RegisterDriver(swish2)

	swIntent, err := mgr.CreateIntent(ctx, "swish", payments.CreateIntentRequest{Amount: money.New(5000, "SEK")})
	if err != nil {
		t.Fatal(err)
	}
	// Mark paid with bank paymentReference.
	if err := mgr.ApplyWebhook(ctx, "swish", &webhook.InboundEvent{
		EventType: "swish.payment.paid",
		Payload:   []byte(fmt.Sprintf(`{"id":%q,"paymentReference":"BANK_ORIG_99","status":"PAID","amount":50.00,"currency":"SEK"}`, swIntent.ProviderID)),
	}); err != nil {
		t.Fatal(err)
	}
	// Refund callback from Swish Merchant Portal carries arbitrary payerPaymentReference,
	// matching only by originalPaymentReference = BANK_ORIG_99.
	if err := mgr.ApplyWebhook(ctx, "swish", &webhook.InboundEvent{
		EventType: "swish.refund.paid",
		Payload:   []byte(`{"id":"SWREF_PORTAL_1","originalPaymentReference":"BANK_ORIG_99","payerPaymentReference":"PORTAL-REF-1","status":"PAID","amount":20.50,"currency":"SEK"}`),
	}); err != nil {
		t.Fatalf("ApplyWebhook(portal refund via originalPaymentReference): %v", err)
	}
	cur, _ := mgr.GetIntent(ctx, swIntent.ID)
	if cur.RefundedAmount.Amount != 2050 {
		t.Fatalf("RefundedAmount = %d, want 2050", cur.RefundedAmount.Amount)
	}
}

// SwishDriver completes a real mutual TLS handshake, verifies unsigned
// callbacks against Swish's GET API (refusing a forged PAID body while the
// server still reports CREATED), and rolls back refunded_amount on ERROR.
func TestSwishMTLSAPIVerifiedCallbackAndAsyncRefundRollback(t *testing.T) {
	ctx := context.Background()
	caPEM, serverCert, clientCertPEM, clientKeyPEM := generateTestMTLSCerts(t)

	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(caPEM)

	var (
		mu        sync.Mutex
		payState  = "CREATED"
		refState  = "CREATED"
		refParent string
	)

	mtlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/paymentrequests/"):
			w.Header().Set("PaymentRequestToken", "mtls_tok_1")
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v2/paymentrequests/"):
			mu.Lock()
			st := payState
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "x", "paymentReference": "BANK_MTLS_1", "status": st})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/refunds/"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			refParent, _ = body["payerPaymentReference"].(string)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v2/refunds/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v2/refunds/")
			mu.Lock()
			st := refState
			p := refParent
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                       id,
				"originalPaymentReference": "BANK_MTLS_1",
				"payerPaymentReference":    p,
				"status":                   st,
				"errorMessage":             "Insufficient merchant balance",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	mtlsSrv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{serverCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	mtlsSrv.StartTLS()
	defer mtlsSrv.Close()

	dbPath := filepath.Join(t.TempDir(), "swish_mtls.db")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	jm, inbound := startTestJobsAndInbound(t, db, jobs.DialectSQLite)
	mgr, _ := payments.NewManager(db, jobs.DialectSQLite)
	_ = mgr.Migrate(ctx)

	const cbToken = "mtls_cb_token"
	swish, err := payments.NewSwishDriver(payments.SwishConfig{
		PayeeAlias:  "1231181189",
		CallbackURL: "https://shop.example/webhooks/swish",
		BaseURL:     mtlsSrv.URL,
	},
		payments.WithSwishCertPEM(clientCertPEM, clientKeyPEM, caPEM),
		payments.WithSwishCallbackToken(cbToken),
	)
	if err != nil {
		t.Fatalf("NewSwishDriver(mTLS): %v", err)
	}
	_ = mgr.RegisterDriver(swish)

	// Non-SEK currency is refused cleanly.
	if _, err := mgr.CreateIntent(ctx, "swish", payments.CreateIntentRequest{
		Amount: money.New(1000, "EUR"),
	}); !errors.Is(err, payments.ErrInvalidAmount) {
		t.Fatalf("EUR on Swish err = %v, want ErrInvalidAmount", err)
	}

	// Create payment over real mTLS.
	intent, err := mgr.CreateIntent(ctx, "swish", payments.CreateIntentRequest{
		Amount:      money.New(10000, "SEK"),
		Reference:   "ord_mtls_1",
		Description: "Fika",
	})
	if err != nil || intent.ClientSecret != "mtls_tok_1" {
		t.Fatalf("mTLS CreateIntent = %+v, %v", intent, err)
	}

	wh, err := mgr.WebhookHandler("swish", inbound)
	if err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Post("/webhooks/swish", wh.ServeHTTP)
	appSrv := httptest.NewServer(r)
	defer appSrv.Close()

	_ = jm.Start()
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = jm.Shutdown(stopCtx)
	}()

	postCB := func(body string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, appSrv.URL+"/webhooks/swish?token="+cbToken, bytes.NewBufferString(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("callback status = %d, want 202", resp.StatusCode)
		}
	}

	// Even with a valid callback token, a forged "PAID" body while Swish's mTLS
	// API still says "CREATED" must NOT mark the payment succeeded!
	if err := mgr.ApplyWebhook(ctx, "swish", &webhook.InboundEvent{
		EventType: "swish.payment.paid",
		Payload:   []byte(fmt.Sprintf(`{"id":%q,"status":"PAID","amount":100.00,"currency":"SEK"}`, intent.ProviderID)),
	}); err == nil {
		t.Fatal("expected error when forged PAID callback contradicts CREATED API state")
	}
	stillPending, _ := mgr.GetIntent(ctx, intent.ID)
	if stillPending.Status == payments.StatusSucceeded {
		t.Fatal("forged callback marked unpaid Swish intent as succeeded")
	}

	// Now Swish's mTLS API reports PAID, and callback confirms it.
	mu.Lock()
	payState = "PAID"
	mu.Unlock()
	postCB(fmt.Sprintf(`{"id":%q,"paymentReference":"BANK_MTLS_1","status":"PAID","amount":100.00,"currency":"SEK"}`, intent.ProviderID))
	waitForCondition(t, 5*time.Second, func() bool {
		cur, err := mgr.GetIntent(ctx, intent.ID)
		return err == nil && cur.Status == payments.StatusSucceeded
	})

	// Issue async refund, then simulate Swish ERROR callback: refunded_amount rolls back to 0.
	part := money.New(4000, "SEK")
	ref, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{Amount: &part, IdempotencyKey: "swish-fail-ref"})
	if err != nil || ref.Status != payments.RefundStatusPending {
		t.Fatalf("Refund = %+v, %v", ref, err)
	}
	mu.Lock()
	refState = "ERROR"
	mu.Unlock()
	postCB(fmt.Sprintf(`{"id":%q,"originalPaymentReference":"BANK_MTLS_1","payerPaymentReference":%q,"status":"ERROR"}`,
		ref.ProviderRefundID, intent.ProviderID))

	waitForCondition(t, 5*time.Second, func() bool {
		cur, err := mgr.GetIntent(ctx, intent.ID)
		return err == nil && cur.RefundedAmount.Amount == 0
	})
	refunds, _ := mgr.ListRefunds(ctx, intent.ID)
	if len(refunds) != 1 || refunds[0].Status != payments.RefundStatusFailed {
		t.Fatalf("refund after ERROR callback = %+v, want failed", refunds)
	}
}

func generateTestMTLSCerts(t *testing.T) (caPEM []byte, serverCert tls.Certificate, clientCertPEM, clientKeyPEM []byte) {
	t.Helper()
	now := time.Now().Add(-time.Hour)
	until := now.Add(24 * time.Hour)

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Tjo Test CA"},
		NotBefore:             now,
		NotAfter:              until,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	makeLeaf := func(serial int64, cn string, isServer bool) ([]byte, []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    now,
			NotAfter:     until,
			KeyUsage:     x509.KeyUsageDigitalSignature,
		}
		if isServer {
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
			tmpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
		} else {
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, _ := x509.MarshalECPrivateKey(key)
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	}

	srvCertPEM, srvKeyPEM := makeLeaf(2, "127.0.0.1", true)
	serverCert, err = tls.X509KeyPair(srvCertPEM, srvKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	clientCertPEM, clientKeyPEM = makeLeaf(3, "swish-merchant", false)
	return caPEM, serverCert, clientCertPEM, clientKeyPEM
}
