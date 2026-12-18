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
	"io"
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
	staleWebhook    func(t *testing.T, webhookURL string, intent *payments.Intent) *http.Request
	confirmRefund   func(t *testing.T, webhookURL string, intent *payments.Intent, ref *payments.Refund, ok bool) *http.Request
	tamperedWebhook func(t *testing.T, webhookURL string, intent *payments.Intent) *http.Request
}

// TestDriverConformance runs the shared payments conformance suite against
// every shipped driver (fake, stripe, klarna, swish) across all configured
// database engines (SQLite, PostgreSQL, MySQL, MariaDB) through a real chi
// router and webhook.Inbound.
func TestDriverConformance(t *testing.T) {
	harnesses := []func(t *testing.T) conformanceHarness{
		newFakeHarness,
		newStripeHarness,
		newKlarnaHarness,
		newSwishHarness,
	}

	for _, eng := range testEngines(t) {
		t.Run(eng.name, func(t *testing.T) {
			for _, build := range harnesses {
				h := build(t)
				t.Run(h.name, func(t *testing.T) {
					ctx := context.Background()
					db := eng.open(t)

					jm, inbound := startTestJobsAndInbound(t, db, eng.dialect)
					mgr, err := payments.NewManager(db, eng.dialect)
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

					// 1. Create intent (valid reference across all drivers including Swish).
					intent, err := mgr.CreateIntent(ctx, h.driver.Name(), payments.CreateIntentRequest{
						Amount:         money.New(10000, "SEK"),
						CustomerID:     "cus_conf_1",
						Reference:      "ord-conf-1",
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

					// Optional 2-step confirmation (Klarna authorization_token -> order_id).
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

					// 3. Verified webhook confirms payment (or driver already succeeded via auto_capture).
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

						// 3b. Duplicate webhook delivery is deduplicated / idempotent.
						dupResp, err := http.DefaultClient.Do(h.confirmPayment(t, whURL, intent))
						if err != nil {
							t.Fatal(err)
						}
						_ = dupResp.Body.Close()
						if dupResp.StatusCode != http.StatusAccepted && dupResp.StatusCode != http.StatusOK {
							t.Fatalf("duplicate webhook status = %d, want 200/202", dupResp.StatusCode)
						}
					}

					// 3c. Out-of-order stale webhook must never downgrade a succeeded intent.
					if h.staleWebhook != nil {
						staleResp, err := http.DefaultClient.Do(h.staleWebhook(t, whURL, intent))
						if err != nil {
							t.Fatal(err)
						}
						_ = staleResp.Body.Close()
						time.Sleep(50 * time.Millisecond)
						cur, err := mgr.GetIntent(ctx, intent.ID)
						if err != nil || cur.Status != payments.StatusSucceeded {
							t.Fatalf("out-of-order webhook downgraded succeeded intent: %+v, %v", cur, err)
						}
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

					// 5a. Cancel BEFORE Confirm works on every driver (including Klarna sessions).
					preConfirmIntent, err := mgr.CreateIntent(ctx, h.driver.Name(), payments.CreateIntentRequest{
						Amount:         money.New(3000, "SEK"),
						CaptureMode:    map[bool]payments.CaptureMode{true: payments.CaptureManual, false: payments.CaptureAutomatic}[h.supportsManual],
						CustomerID:     "cus_conf_pre",
						Reference:      "ord-conf-precancel",
						IdempotencyKey: "conf-precancel-1",
					})
					if err != nil {
						t.Fatalf("CreateIntent(pre-confirm cancel): %v", err)
					}
					preCanceled, err := mgr.Cancel(ctx, preConfirmIntent.ID)
					if err != nil || preCanceled.Status != payments.StatusCanceled {
						t.Fatalf("Cancel before Confirm = %+v, %v", preCanceled, err)
					}

					// 5b. Cancel an uncaptured intent (after Confirm for 2-step drivers).
					canIntent, err := mgr.CreateIntent(ctx, h.driver.Name(), payments.CreateIntentRequest{
						Amount:         money.New(5000, "SEK"),
						CaptureMode:    map[bool]payments.CaptureMode{true: payments.CaptureManual, false: payments.CaptureAutomatic}[h.supportsManual],
						CustomerID:     "cus_conf_2",
						Reference:      "ord-conf-cancel",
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
		})
	}
}

func validateStrictKlarnaOrderBody(t *testing.T, body map[string]any) (int64, error) {
	t.Helper()
	orderAmtF, _ := body["order_amount"].(float64)
	orderAmt := int64(orderAmtF)
	if orderAmt <= 0 {
		return 0, fmt.Errorf("order_amount must be > 0, got %v", body["order_amount"])
	}
	rawLines, ok := body["order_lines"].([]any)
	if !ok || len(rawLines) == 0 {
		return 0, errors.New("order_lines must be non-empty")
	}
	var sum int64
	for _, rl := range rawLines {
		l, _ := rl.(map[string]any)
		q := int64(l["quantity"].(float64))
		u := int64(l["unit_price"].(float64))
		tot := int64(l["total_amount"].(float64))
		var disc int64
		if df, ok := l["total_discount_amount"].(float64); ok {
			disc = int64(df)
		}
		if q*u-disc != tot {
			return 0, fmt.Errorf("line %v: %d*%d - %d != %d", l["name"], q, u, disc, tot)
		}
		if tot < 0 {
			lt, _ := l["type"].(string)
			if lt != "discount" {
				return 0, fmt.Errorf("negative line %v missing type=discount", l["name"])
			}
		}
		sum += tot
	}
	if sum != orderAmt {
		return 0, fmt.Errorf("sum(order_lines)=%d != order_amount=%d", sum, orderAmt)
	}
	return orderAmt, nil
}

func validateStrictSwishRef(ref string) bool {
	if len(ref) == 0 || len(ref) > 35 {
		return false
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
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
		staleWebhook: func(t *testing.T, whURL string, intent *payments.Intent) *http.Request {
			req, err := fake.NewWebhookRequest(whURL, "evt_fake_stale", "payment.pending", payments.FakeWebhookPayload{
				ProviderIntentID: intent.ProviderID,
				Status:           payments.StatusPending,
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
		staleWebhook: func(t *testing.T, whURL string, intent *payments.Intent) *http.Request {
			body := fmt.Sprintf(`{"id":"evt_st_stale","type":"payment_intent.processing","data":{"object":{"id":%q,"status":"processing","amount":10000,"amount_received":0,"currency":"sek"}}}`, intent.ProviderID)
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
		user       = "PK12345_test"
		pass       = "klarna_secret_pw"
		notifToken = "klarna_notif_token_conf"
	)
	type fakeOrder struct {
		status      string
		fraudStatus string
		captured    int64
		amount      int64
	}
	var (
		mu     sync.Mutex
		seq    int
		orders = map[string]*fakeOrder{}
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
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if _, err := validateStrictKlarnaOrderBody(t, body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error_code": "BAD_VALUE", "error_messages": []string{err.Error()}})
				return
			}
			mu.Lock()
			seq++
			id := fmt.Sprintf("ksess_%d", seq)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"session_id": id, "client_token": "tok_" + id})

		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/payments/v1/authorizations/") && strings.HasSuffix(r.URL.Path, "/order"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			amt, err := validateStrictKlarnaOrderBody(t, body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error_code": "BAD_VALUE", "error_messages": []string{err.Error()}})
				return
			}
			autoCap, _ := body["auto_capture"].(bool)
			mu.Lock()
			seq++
			id := fmt.Sprintf("kord_%d", seq)
			ord := &fakeOrder{status: "AUTHORIZED", fraudStatus: "ACCEPTED", amount: amt}
			if autoCap {
				ord.status = "CAPTURED"
				ord.captured = amt
			}
			orders[id] = ord
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"order_id": id, "fraud_status": "ACCEPTED", "redirect_url": "https://shop.example/thanks"})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/ordermanagement/v1/orders/"):
			id := strings.TrimPrefix(r.URL.Path, "/ordermanagement/v1/orders/")
			mu.Lock()
			ord, exists := orders[id]
			mu.Unlock()
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"error_code": "NOT_FOUND"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"order_id":        id,
				"status":          ord.status,
				"fraud_status":    ord.fraudStatus,
				"captured_amount": ord.captured,
			})

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/captures"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/ordermanagement/v1/orders/"), "/captures")
			mu.Lock()
			ord, exists := orders[id]
			if exists {
				ord.status = "CAPTURED"
				ord.captured = ord.amount
			}
			mu.Unlock()
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusCreated)

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cancel"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/ordermanagement/v1/orders/"), "/cancel")
			mu.Lock()
			ord, exists := orders[id]
			if exists {
				ord.status = "CANCELLED"
			}
			mu.Unlock()
			if !exists {
				// Real Klarna OM returns 404 for unknown order_id (such as an unconfirmed session_id).
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"error_code": "NOT_FOUND"})
				return
			}
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/refunds"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/ordermanagement/v1/orders/"), "/refunds")
			mu.Lock()
			_, exists := orders[id]
			mu.Unlock()
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Refund-Id", "kref_1")
			w.WriteHeader(http.StatusCreated)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(api.Close)

	d, err := payments.NewKlarnaDriver(user, pass,
		payments.WithKlarnaBaseURL(api.URL),
		payments.WithKlarnaNotificationURL("https://shop.example/webhooks/klarna?token="+notifToken),
		payments.WithKlarnaNotificationToken(notifToken),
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
			body := fmt.Sprintf(`{"event_type":"FRAUD_RISK_ACCEPTED","order_id":%q}`, intent.ProviderID)
			req, _ := http.NewRequest(http.MethodPost, whURL+"?token="+notifToken, bytes.NewBufferString(body))
			return req
		},
		staleWebhook: func(t *testing.T, whURL string, intent *payments.Intent) *http.Request {
			body := fmt.Sprintf(`{"event_type":"FRAUD_RISK_ACCEPTED","order_id":%q}`, intent.ProviderID)
			req, _ := http.NewRequest(http.MethodPost, whURL+"?token="+notifToken, bytes.NewBufferString(body))
			return req
		},
		tamperedWebhook: func(t *testing.T, whURL string, intent *payments.Intent) *http.Request {
			body := fmt.Sprintf(`{"event_type":"FRAUD_RISK_ACCEPTED","order_id":%q}`, intent.ProviderID)
			req, _ := http.NewRequest(http.MethodPost, whURL+"?token=wrong-token", bytes.NewBufferString(body))
			return req
		},
	}
}

func newSwishHarness(t *testing.T) conformanceHarness {
	t.Helper()
	const cbToken = "swish_cb_secret_token"

	type swishPayRec struct {
		status     string
		payeeAlias string
		amount     any
		ref        string
	}
	type swishRefRec struct {
		status  string
		parent  string
		origRef string
		amount  any
	}
	var (
		mu   sync.Mutex
		pays = map[string]*swishPayRec{}
		refs = map[string]*swishRefRec{}
	)

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/paymentrequests/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v2/paymentrequests/")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if rawRef, present := body["payeePaymentReference"]; present {
				ref, _ := rawRef.(string)
				if !validateStrictSwishRef(ref) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnprocessableEntity)
					_, _ = io.WriteString(w, `[{"errorCode":"FF08","errorMessage":"Payment Reference is invalid"}]`)
					return
				}
			}
			mu.Lock()
			if _, used := pays[id]; used {
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = io.WriteString(w, `[{"errorCode":"RP09","errorMessage":"The given instructionUUID is not available"}]`)
				return
			}
			refStr, _ := body["payeePaymentReference"].(string)
			alias, _ := body["payeeAlias"].(string)
			pays[id] = &swishPayRec{status: "CREATED", payeeAlias: alias, amount: body["amount"], ref: refStr}
			mu.Unlock()
			w.Header().Set("PaymentRequestToken", "swish_app_tok_123")
			w.WriteHeader(http.StatusCreated)

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/paymentrequests/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v1/paymentrequests/")
			mu.Lock()
			rec, ok := pays[id]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                    id,
				"payeeAlias":            rec.payeeAlias,
				"payeePaymentReference": rec.ref,
				"paymentReference":      "BANKREF_" + id[:8],
				"amount":                rec.amount,
				"currency":              "SEK",
				"status":                rec.status,
			})

		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/api/v1/paymentrequests/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v1/paymentrequests/")
			raw, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(raw), `"cancelled"`) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			mu.Lock()
			rec, ok := pays[id]
			if ok {
				rec.status = "CANCELLED"
			}
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/refunds/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v2/refunds/")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			parent, _ := body["payerPaymentReference"].(string)
			origRef, _ := body["originalPaymentReference"].(string)
			mu.Lock()
			if _, used := refs[id]; used {
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = io.WriteString(w, `[{"errorCode":"RP09","errorMessage":"The given instructionUUID is not available"}]`)
				return
			}
			refs[id] = &swishRefRec{status: "CREATED", parent: parent, origRef: origRef, amount: body["amount"]}
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/refunds/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v1/refunds/")
			mu.Lock()
			rec, ok := refs[id]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                       id,
				"originalPaymentReference": rec.origRef,
				"payerPaymentReference":    rec.parent,
				"amount":                   rec.amount,
				"currency":                 "SEK",
				"status":                   rec.status,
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
			if rec, ok := pays[intent.ProviderID]; ok {
				rec.status = "PAID"
			}
			mu.Unlock()
			body := fmt.Sprintf(`{"id":%q,"payeePaymentReference":%q,"paymentReference":"BANKREF_%s","status":"PAID","amount":100.00,"currency":"SEK"}`,
				intent.ProviderID, intent.Reference, intent.ProviderID[:8])
			req, _ := http.NewRequest(http.MethodPost, whURL, bytes.NewBufferString(body))
			req.Header.Set(payments.SwishCallbackTokenHeader, cbToken)
			return req
		},
		staleWebhook: func(t *testing.T, whURL string, intent *payments.Intent) *http.Request {
			body := fmt.Sprintf(`{"id":%q,"payeePaymentReference":%q,"status":"CREATED","amount":100.00,"currency":"SEK"}`,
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
			if rec, exists := refs[ref.ProviderRefundID]; exists {
				rec.status = status
			}
			mu.Unlock()
			body := fmt.Sprintf(`{"id":%q,"originalPaymentReference":"BANKREF_%s","payerPaymentReference":%q,"status":%q,"amount":40.00,"currency":"SEK","errorMessage":%q}`,
				ref.ProviderRefundID, intent.ProviderID[:8], intent.ProviderID, status, errMsg)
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
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if _, err := validateStrictKlarnaOrderBody(t, body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error_code": "BAD_VALUE", "error_messages": []string{err.Error()}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"session_id": "ksess_42", "client_token": "ctok_42"})
		case r.Method == http.MethodPost && r.URL.Path == "/payments/v1/authorizations/auth_ok/order":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if _, err := validateStrictKlarnaOrderBody(t, body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error_code": "BAD_VALUE", "error_messages": []string{err.Error()}})
				return
			}
			if ac, _ := body["auto_capture"].(bool); ac {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error_code": "BAD_VALUE", "error_messages": []string{"expected auto_capture=false for CaptureManual"}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"order_id": "kord_42", "fraud_status": "ACCEPTED"})
		case r.Method == http.MethodPost && r.URL.Path == "/payments/v1/authorizations/auth_bad/order":
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error_code": "BAD_VALUE", "error_messages": []string{"Invalid authorization token"}})
		case r.Method == http.MethodPost && r.URL.Path == "/ordermanagement/v1/orders/kord_42/captures":
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && r.URL.Path == "/ordermanagement/v1/orders/kord_42":
			_ = json.NewEncoder(w).Encode(map[string]any{"order_id": "kord_42", "status": "PART_CAPTURED", "fraud_status": "ACCEPTED", "captured_amount": 20000})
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
		Reference:   "ord-kl-42",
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

// Confirm's default Idempotency-Key is deterministic for Klarna
// AuthorizationToken retries, while Swish portal refunds match via
// originalPaymentReference -> provider_reference.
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
	swAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer swAPI.Close()
	swish, _ := payments.NewSwishDriver(payments.SwishConfig{
		PayeeAlias:  "1231181189",
		CallbackURL: "https://shop.example/webhooks/swish",
		BaseURL:     swAPI.URL,
	}, payments.WithSwishVerifyCallbacksViaAPI(false))
	_ = mgr.RegisterDriver(swish)

	swIntent, err := mgr.CreateIntent(ctx, "swish", payments.CreateIntentRequest{Amount: money.New(5000, "SEK")})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.ApplyWebhook(ctx, "swish", &webhook.InboundEvent{
		EventType: "swish.payment.paid",
		Payload:   []byte(fmt.Sprintf(`{"id":%q,"paymentReference":"BANK_ORIG_99","status":"PAID","amount":50.00,"currency":"SEK"}`, swIntent.ProviderID)),
	}); err != nil {
		t.Fatal(err)
	}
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
// callbacks against Swish's v1 GET API (refusing a forged PAID body while the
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
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/paymentrequests/"):
			mu.Lock()
			st := payState
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":               "x",
				"payeeAlias":       "1231181189",
				"paymentReference": "BANK_MTLS_1",
				"amount":           100.00,
				"currency":         "SEK",
				"status":           st,
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/refunds/"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			refParent, _ = body["payerPaymentReference"].(string)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/refunds/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v1/refunds/")
			mu.Lock()
			st := refState
			p := refParent
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                       id,
				"originalPaymentReference": "BANK_MTLS_1",
				"payerPaymentReference":    p,
				"amount":                   40.00,
				"currency":                 "SEK",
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
		Reference:   "ord-mtls-1",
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
