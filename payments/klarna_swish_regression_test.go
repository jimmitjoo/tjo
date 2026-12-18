package payments_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/httpclient"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/payments"
	"github.com/jimmitjoo/tjo/webhook"
)

func regManagerWithClock(t *testing.T, eng testEngine, d payments.Driver, clock func() time.Time) *payments.Manager {
	t.Helper()
	var opts []payments.ManagerOption
	if clock != nil {
		opts = append(opts, payments.WithClock(clock))
	}
	mgr, err := payments.NewManager(eng.open(t), eng.dialect, opts...)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RegisterDriver(d); err != nil {
		t.Fatal(err)
	}
	return mgr
}

func regManager(t *testing.T, eng testEngine, d payments.Driver) *payments.Manager {
	return regManagerWithClock(t, eng, d, nil)
}

func fastSwishRetryClient() *http.Client {
	return httpclient.New(httpclient.WithBackoff(time.Millisecond, 2*time.Millisecond))
}

func writeSwishRP09(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_, _ = io.WriteString(w, `[{"errorCode":"RP09","errorMessage":"The given instructionUUID is not available"}]`)
}

// B1 / N1 / R3-1: Swish refund settle-window and tracked provider_attempts:
//   - get200_adopts_refund: 504 -> RP09 -> GET 200 adopts the refund immediately.
//   - delayed_read_no_double_refund (R3-1): 504 -> RP09 -> 1st GET 404 never
//     sends gen1 in the same call; subsequent Reconcile/Refund reads 200 and adopts gen0.
//   - get503_holds_pending: unknown GET 503 holds pending reservation forever.
//   - transient500_recovers_after_settle: 500 consumed without creating a refund;
//     inside 15m settle window retry refuses gen1; after 15m with GET 404 it
//     sends gen1 (201 Created) and succeeds.
//   - persistent500_releases_after_settle: 500 across both gen0 and gen1; after
//     settle window with GET 404 for every recorded UUID, reservation releases cleanly.
func TestSwishRefundLostResponseThenRP09_NoDoubleRefund(t *testing.T) {
	if (&payments.SwishError{HTTPStatus: 422, ErrorCode: "RP09"}).Permanent() {
		t.Fatal("Swish RP09 must not be permanent")
	}
	if (&payments.SwishError{HTTPStatus: 422, ErrorCode: "RF09"}).Permanent() {
		t.Fatal("Swish RF09 must not be permanent")
	}

	modes := []string{
		"get200_adopts_refund",
		"delayed_read_no_double_refund",
		"get503_holds_pending",
		"transient500_recovers_after_settle",
		"persistent500_releases_after_settle",
	}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			for _, eng := range testEngines(t) {
				t.Run(eng.name, func(t *testing.T) {
					var (
						mu       sync.Mutex
						curTime  = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
						pays     = map[string]string{}
						usedUUID = map[string]bool{}
						refunds  = map[string]string{}
						reads    = map[string]int{}
						nRefund  int
					)
					clockFn := func() time.Time {
						mu.Lock()
						defer mu.Unlock()
						return curTime
					}
					advance := func(d time.Duration) {
						mu.Lock()
						curTime = curTime.Add(d)
						mu.Unlock()
					}

					api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						mu.Lock()
						defer mu.Unlock()
						p := r.URL.Path
						switch {
						case r.Method == http.MethodPut && strings.HasPrefix(p, "/api/v2/paymentrequests/"):
							pays[strings.TrimPrefix(p, "/api/v2/paymentrequests/")] = "PAID"
							w.WriteHeader(http.StatusCreated)
						case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/paymentrequests/"):
							id := strings.TrimPrefix(p, "/api/v1/paymentrequests/")
							_ = json.NewEncoder(w).Encode(map[string]any{
								"id":               id,
								"payeeAlias":       "1231181189",
								"status":           pays[id],
								"paymentReference": "BANKREF1",
								"amount":           1000.00,
								"currency":         "SEK",
							})
						case r.Method == http.MethodPut && strings.HasPrefix(p, "/api/v2/refunds/"):
							id := strings.TrimPrefix(p, "/api/v2/refunds/")
							if usedUUID[id] {
								writeSwishRP09(w)
								return
							}
							var body map[string]any
							_ = json.NewDecoder(r.Body).Decode(&body)
							usedUUID[id] = true
							nRefund++
							switch mode {
							case "get200_adopts_refund", "delayed_read_no_double_refund", "get503_holds_pending":
								refunds[id] = fmt.Sprint(body["amount"])
								if nRefund == 1 {
									w.WriteHeader(http.StatusGatewayTimeout)
									return
								}
								w.WriteHeader(http.StatusCreated)
							case "transient500_recovers_after_settle":
								if nRefund == 1 {
									w.WriteHeader(http.StatusInternalServerError)
									return
								}
								refunds[id] = fmt.Sprint(body["amount"])
								w.WriteHeader(http.StatusCreated)
							case "persistent500_releases_after_settle":
								w.WriteHeader(http.StatusInternalServerError)
							}
						case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/refunds/"):
							if mode == "get503_holds_pending" {
								w.WriteHeader(http.StatusServiceUnavailable)
								return
							}
							id := strings.TrimPrefix(p, "/api/v1/refunds/")
							reads[id]++
							amt, ok := refunds[id]
							if !ok || (mode == "delayed_read_no_double_refund" && reads[id] == 1) {
								w.WriteHeader(http.StatusNotFound)
								return
							}
							_ = json.NewEncoder(w).Encode(map[string]any{
								"id":                       id,
								"originalPaymentReference": "BANKREF1",
								"amount":                   amt,
								"currency":                 "SEK",
								"status":                   "CREATED",
							})
						default:
							w.WriteHeader(http.StatusNotFound)
						}
					}))
					defer api.Close()

					d, err := payments.NewSwishDriver(payments.SwishConfig{
						PayeeAlias:  "1231181189",
						CallbackURL: "https://shop.example/cb",
						BaseURL:     api.URL,
					}, payments.WithSwishHTTPClient(fastSwishRetryClient()), payments.WithSwishCallbackToken("tok"))
					if err != nil {
						t.Fatal(err)
					}
					mgr := regManagerWithClock(t, eng, d, clockFn)
					ctx := context.Background()

					in, err := mgr.CreateIntent(ctx, "swish", payments.CreateIntentRequest{
						Amount:         money.New(100000, "SEK"),
						Reference:      "order-1",
						IdempotencyKey: "k-pay",
					})
					if err != nil {
						t.Fatal(err)
					}
					cb := fmt.Sprintf(`{"id":%q,"status":"PAID","paymentReference":"BANKREF1"}`, in.ProviderID)
					if err := mgr.ApplyWebhook(ctx, "swish", &webhook.InboundEvent{Payload: []byte(cb)}); err != nil {
						t.Fatal(err)
					}

					amt := money.New(30000, "SEK")
					switch mode {
					case "get200_adopts_refund":
						ref, err1 := mgr.Refund(ctx, in.ID, payments.RefundRequest{Amount: &amt, IdempotencyKey: "refund-1"})
						if err1 != nil || ref == nil || ref.ProviderRefundID == "" {
							t.Fatalf("expected adopted refund, got ref=%+v err=%v", ref, err1)
						}
						if len(refunds) != 1 {
							t.Fatalf("Swish executed %d refunds, want 1", len(refunds))
						}
					case "delayed_read_no_double_refund":
						// Call 1: 504 -> RP09 -> 1st GET 404. Must NOT send gen1 in the same call!
						_, err1 := mgr.Refund(ctx, in.ID, payments.RefundRequest{Amount: &amt, IdempotencyKey: "refund-1"})
						if err1 == nil {
							t.Fatal("expected ambiguous error on 1st GET 404")
						}
						if len(refunds) != 1 {
							t.Fatalf("first call executed %d Swish refunds, want 1", len(refunds))
						}
						// Call 2: Reconcile (or Refund retry) does 2nd GET -> 200 OK -> adopts gen0!
						ref2, err2 := mgr.Refund(ctx, in.ID, payments.RefundRequest{Amount: &amt, IdempotencyKey: "refund-1"})
						if err2 != nil || ref2 == nil || ref2.ProviderRefundID == "" {
							t.Fatalf("retry should adopt gen0 on 2nd GET, got ref=%+v err=%v", ref2, err2)
						}
						if len(refunds) != 1 {
							t.Fatalf("Swish executed %d refunds total, want 1", len(refunds))
						}
					case "get503_holds_pending":
						_, err1 := mgr.Refund(ctx, in.ID, payments.RefundRequest{Amount: &amt, IdempotencyKey: "refund-1"})
						advance(20 * time.Minute)
						_, err2 := mgr.Refund(ctx, in.ID, payments.RefundRequest{Amount: &amt, IdempotencyKey: "refund-1"})
						list, _ := mgr.ListRefunds(ctx, in.ID)
						if err1 == nil || err2 == nil || len(list) != 1 || list[0].Status != payments.RefundStatusPending {
							t.Fatalf("expected pending reservation held on GET 503, got list=%+v err1=%v err2=%v", list, err1, err2)
						}
						if len(refunds) != 1 {
							t.Fatalf("Swish executed %d refunds, want 1", len(refunds))
						}
					case "transient500_recovers_after_settle":
						// t=0: gen0 hits 500 (consumed, not created).
						_, _ = mgr.Refund(ctx, in.ID, payments.RefundRequest{Amount: &amt, IdempotencyKey: "refund-1"})
						// t=5m: still inside 15m settle window -> must NOT send gen1 yet.
						advance(5 * time.Minute)
						if _, errEarly := mgr.Refund(ctx, in.ID, payments.RefundRequest{Amount: &amt, IdempotencyKey: "refund-1"}); errEarly == nil {
							t.Fatal("expected settle-window refusal before 15m")
						}
						if len(usedUUID) != 1 {
							t.Fatalf("sent %d UUIDs before settle window, want 1", len(usedUUID))
						}
						// t=16m: past settle window + GET gen0 == 404 -> sends gen1 (201 Created)!
						advance(11 * time.Minute)
						ref, err2 := mgr.Refund(ctx, in.ID, payments.RefundRequest{Amount: &amt, IdempotencyKey: "refund-1"})
						if err2 != nil || ref == nil || ref.ProviderRefundID == "" {
							t.Fatalf("expected gen1 recovery after settle window, got ref=%+v err=%v", ref, err2)
						}
						if len(refunds) != 1 {
							t.Fatalf("Swish executed %d refunds, want 1", len(refunds))
						}
					case "persistent500_releases_after_settle":
						// t=0: gen0 -> 500.
						_, _ = mgr.Refund(ctx, in.ID, payments.RefundRequest{Amount: &amt, IdempotencyKey: "refund-1"})
						// t=16m: gen1 -> 500.
						advance(16 * time.Minute)
						_, _ = mgr.Refund(ctx, in.ID, payments.RefundRequest{Amount: &amt, IdempotencyKey: "refund-1"})
						// t=32m: Reconcile checks gen0 & gen1 (both 404 past settle window) -> releases!
						advance(16 * time.Minute)
						if _, err := mgr.Reconcile(ctx, in.ID); err != nil {
							t.Fatalf("Reconcile after settle window: %v", err)
						}
						list, _ := mgr.ListRefunds(ctx, in.ID)
						got, _ := mgr.GetIntent(ctx, in.ID)
						if len(list) != 1 || list[0].Status != payments.RefundStatusFailed || got.RefundedAmount.Amount != 0 {
							t.Fatalf("expected confirmed-absent release after settle window, got list=%+v refunded=%d", list, got.RefundedAmount.Amount)
						}
					}
				})
			}
		})
	}
}

// B2: Swish CreateIntent PUT that hits 504 and retries with the same
// instructionUUID receives 422 RP09. SwishDriver checks GET
// /api/v1/paymentrequests/{id}, verifies payee, amount, currency, and
// reference, and adopts it (refusing adoption if payee/amount mismatch).
func TestSwishCreateLostResponseThenRP09_AdoptsVerifiedRequest(t *testing.T) {
	for _, eng := range testEngines(t) {
		t.Run(eng.name, func(t *testing.T) {
			var (
				mu   sync.Mutex
				seen = map[string]map[string]any{}
				paid = map[string]bool{}
			)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				p := r.URL.Path
				switch {
				case r.Method == http.MethodPut && strings.HasPrefix(p, "/api/v2/paymentrequests/"):
					id := strings.TrimPrefix(p, "/api/v2/paymentrequests/")
					if _, ok := seen[id]; ok {
						writeSwishRP09(w)
						return
					}
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					seen[id] = body
					w.WriteHeader(http.StatusGatewayTimeout)
				case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/paymentrequests/"):
					id := strings.TrimPrefix(p, "/api/v1/paymentrequests/")
					rec, ok := seen[id]
					if !ok {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					st := "CREATED"
					if paid[id] {
						st = "PAID"
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id":                    id,
						"payeeAlias":            rec["payeeAlias"],
						"payeePaymentReference": rec["payeePaymentReference"],
						"amount":                rec["amount"],
						"currency":              rec["currency"],
						"paymentReference":      "BANKADOPT1",
						"status":                st,
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer api.Close()

			d, err := payments.NewSwishDriver(payments.SwishConfig{
				PayeeAlias:  "1231181189",
				CallbackURL: "https://shop.example/cb",
				BaseURL:     api.URL,
			}, payments.WithSwishHTTPClient(fastSwishRetryClient()), payments.WithSwishCallbackToken("tok"))
			if err != nil {
				t.Fatal(err)
			}
			mgr := regManager(t, eng, d)
			ctx := context.Background()

			req := payments.CreateIntentRequest{
				Amount:         money.New(10000, "SEK"),
				Reference:      "order-adopt-1",
				IdempotencyKey: "k-adopt-1",
				PayerPhone:     "46701234567",
			}
			in1, err1 := mgr.CreateIntent(ctx, "swish", req)
			if err1 != nil {
				t.Fatalf("CreateIntent after 504->RP09 should adopt verified request, got err=%v", err1)
			}
			in2, err2 := mgr.CreateIntent(ctx, "swish", req)
			if err2 != nil || in2.ID != in1.ID {
				t.Fatalf("idempotent retry = %+v (%v), want same intent %s", in2, err2, in1.ID)
			}

			// A PAID callback now matches the adopted local intent cleanly.
			mu.Lock()
			paid[in1.ProviderID] = true
			mu.Unlock()
			cb := fmt.Sprintf(`{"id":%q,"status":"PAID","paymentReference":"BANKADOPT1"}`, in1.ProviderID)
			if err := mgr.ApplyWebhook(ctx, "swish", &webhook.InboundEvent{Payload: []byte(cb)}); err != nil {
				t.Fatalf("ApplyWebhook on adopted Swish intent: %v", err)
			}
			cur, _ := mgr.GetIntent(ctx, in1.ID)
			if cur.Status != payments.StatusSucceeded {
				t.Fatalf("adopted intent status = %s, want succeeded", cur.Status)
			}
		})
	}

	// Mismatched amount on GET after RP09 must NOT be adopted.
	t.Run("mismatch_refused", func(t *testing.T) {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p := r.URL.Path
			switch {
			case r.Method == http.MethodPut && strings.HasPrefix(p, "/api/v2/paymentrequests/"):
				writeSwishRP09(w)
			case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/paymentrequests/"):
				id := strings.TrimPrefix(p, "/api/v1/paymentrequests/")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":                    id,
					"payeeAlias":            "1231181189",
					"payeePaymentReference": "order-adopt-1",
					"amount":                999.00, // wrong amount!
					"currency":              "SEK",
					"status":                "CREATED",
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer api.Close()
		d, _ := payments.NewSwishDriver(payments.SwishConfig{
			PayeeAlias:  "1231181189",
			CallbackURL: "https://shop.example/cb",
			BaseURL:     api.URL,
		}, payments.WithSwishHTTPClient(&http.Client{}))
		if _, err := d.CreateIntent(context.Background(), payments.CreateIntentRequest{
			Amount:         money.New(10000, "SEK"),
			Reference:      "order-adopt-1",
			IdempotencyKey: "k-mismatch",
		}, ""); err == nil {
			t.Fatal("CreateIntent adopted a mismatched Swish payment request")
		}
	})

	// M-commerce (no PayerPhone) adopted after RP09 has no PaymentRequestToken,
	// so it must be canceled and return an error for caller retry.
	t.Run("mcommerce_lost_token_canceled", func(t *testing.T) {
		var canceled bool
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p := r.URL.Path
			switch {
			case r.Method == http.MethodPut && strings.HasPrefix(p, "/api/v2/paymentrequests/"):
				writeSwishRP09(w)
			case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/paymentrequests/"):
				id := strings.TrimPrefix(p, "/api/v1/paymentrequests/")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":                    id,
					"payeeAlias":            "1231181189",
					"payeePaymentReference": "order-mcom-1",
					"amount":                100.00,
					"currency":              "SEK",
					"status":                "CREATED",
				})
			case r.Method == http.MethodPatch && strings.HasPrefix(p, "/api/v1/paymentrequests/"):
				canceled = true
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer api.Close()
		d, _ := payments.NewSwishDriver(payments.SwishConfig{
			PayeeAlias:  "1231181189",
			CallbackURL: "https://shop.example/cb",
			BaseURL:     api.URL,
		}, payments.WithSwishHTTPClient(&http.Client{}))
		if _, err := d.CreateIntent(context.Background(), payments.CreateIntentRequest{
			Amount:         money.New(10000, "SEK"),
			Reference:      "order-mcom-1",
			IdempotencyKey: "k-mcom",
		}, ""); err == nil {
			t.Fatal("m-commerce CreateIntent adopted CREATED request without PaymentRequestToken")
		}
		if !canceled {
			t.Fatal("m-commerce CreateIntent did not cancel unreachable CREATED request")
		}
	})
}

// B3: Swish uses documented /api/v1/paymentrequests/{id} for GET and PATCH
// (with lowercase "cancelled") and /api/v1/refunds/{id} for GET.
func TestSwishDocumentedV1ReadAndCancelPaths(t *testing.T) {
	var (
		mu    sync.Mutex
		state = map[string]string{}
		calls []string
	)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		p := r.URL.Path
		id := p[strings.LastIndex(p, "/")+1:]
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(p, "/api/v2/paymentrequests/"):
			state[id] = "CREATED"
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/paymentrequests/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":               id,
				"payeeAlias":       "1231181189",
				"status":           state[id],
				"paymentReference": "BANKREF1",
				"amount":           100.00,
				"currency":         "SEK",
			})
		case r.Method == http.MethodPatch && strings.HasPrefix(p, "/api/v1/paymentrequests/"):
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(body), `"cancelled"`) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			state[id] = "CANCELLED"
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()

	d, err := payments.NewSwishDriver(payments.SwishConfig{
		PayeeAlias:  "1231181189",
		CallbackURL: "https://shop.example/cb",
		BaseURL:     api.URL,
	}, payments.WithSwishHTTPClient(&http.Client{}), payments.WithSwishCallbackToken("tok"))
	if err != nil {
		t.Fatal(err)
	}
	mgr := regManager(t, testEngines(t)[0], d)
	ctx := context.Background()

	in, err := mgr.CreateIntent(ctx, "swish", payments.CreateIntentRequest{Amount: money.New(10000, "SEK"), Reference: "order1"})
	if err != nil {
		t.Fatal(err)
	}
	// Cancel via PATCH /api/v1/paymentrequests/{id} with lowercase "cancelled".
	canceled, err := mgr.Cancel(ctx, in.ID)
	if err != nil || canceled.Status != payments.StatusCanceled {
		t.Fatalf("Cancel = %+v, %v (calls: %v)", canceled, err, calls)
	}

	// Paid callback + Reconcile via GET /api/v1/paymentrequests/{id}.
	in2, err := mgr.CreateIntent(ctx, "swish", payments.CreateIntentRequest{Amount: money.New(10000, "SEK"), Reference: "order2"})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	state[in2.ProviderID] = "PAID"
	mu.Unlock()
	cb := fmt.Sprintf(`{"id":%q,"status":"PAID","paymentReference":"BANKREF1"}`, in2.ProviderID)
	if err := mgr.ApplyWebhook(ctx, "swish", &webhook.InboundEvent{Payload: []byte(cb)}); err != nil {
		t.Fatalf("ApplyWebhook: %v (calls: %v)", err, calls)
	}
	if _, err := mgr.Reconcile(ctx, in2.ID); err != nil {
		t.Fatalf("Reconcile: %v (calls: %v)", err, calls)
	}
}

// S6: Swish omits payeePaymentReference when Reference is empty and rejects
// references violating Swish's [a-zA-Z0-9-]{1,35} rule before sending HTTP.
func TestSwishPayeePaymentReferenceValidation(t *testing.T) {
	var (
		mu     sync.Mutex
		bodies []map[string]any
	)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer api.Close()

	d, _ := payments.NewSwishDriver(payments.SwishConfig{
		PayeeAlias:  "1231181189",
		CallbackURL: "https://shop.example/cb",
		BaseURL:     api.URL,
	}, payments.WithSwishHTTPClient(&http.Client{}), payments.WithSwishCallbackToken("tok"))
	ctx := context.Background()

	// Empty reference is allowed and omitted from the body.
	if _, err := d.CreateIntent(ctx, payments.CreateIntentRequest{Amount: money.New(100, "SEK"), IdempotencyKey: "a"}, ""); err != nil {
		t.Fatalf("empty reference failed: %v", err)
	}
	// Invalid references (underscore, space, >35 chars) are refused before hitting Swish.
	for _, bad := range []string{"ord_conf_1", "order 1", strings.Repeat("a", 36)} {
		if _, err := d.CreateIntent(ctx, payments.CreateIntentRequest{Amount: money.New(100, "SEK"), Reference: bad, IdempotencyKey: bad}, ""); err == nil {
			t.Errorf("invalid reference %q was accepted; want error", bad)
		}
	}
	// Valid reference is forwarded.
	if _, err := d.CreateIntent(ctx, payments.CreateIntentRequest{Amount: money.New(100, "SEK"), Reference: "ord-valid-1", IdempotencyKey: "c"}, ""); err != nil {
		t.Fatalf("valid reference failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("HTTP calls = %d, want 2 (empty + valid)", len(bodies))
	}
	if _, present := bodies[0]["payeePaymentReference"]; present {
		t.Fatalf("empty reference sent payeePaymentReference=%v, want omitted", bodies[0]["payeePaymentReference"])
	}
	if bodies[1]["payeePaymentReference"] != "ord-valid-1" {
		t.Fatalf("valid reference sent %v, want ord-valid-1", bodies[1]["payeePaymentReference"])
	}
}

// S1: User-initiated Stripe Confirm retries without an explicit IdempotencyKey
// must use a fresh key per attempt so retrying the same card after a decline
// or abandoned 3DS does not replay Stripe's 24h cached decline.
func TestConfirmSameMethodAfterDeclineUsesFreshKey(t *testing.T) {
	e := newBookkeepingEnv(t, testEngines(t)[0], nil, func(e *bookkeepingEnv) {
		e.initial = "requires_payment_method"
		e.onConfirm = func(w http.ResponseWriter, r *http.Request, n int) {
			bkWriteJSON(w, 402, map[string]any{"error": map[string]any{"type": "card_error", "code": "card_declined", "decline_code": "insufficient_funds", "message": "declined"}})
		}
	})
	ctx := context.Background()
	_, _ = e.mgr.Confirm(ctx, e.intent.ID, payments.ConfirmRequest{MethodID: "pm_card"})
	_, _ = e.mgr.Confirm(ctx, e.intent.ID, payments.ConfirmRequest{MethodID: "pm_card"})
	_, _ = e.mgr.Confirm(ctx, e.intent.ID, payments.ConfirmRequest{})
	_, _ = e.mgr.Confirm(ctx, e.intent.ID, payments.ConfirmRequest{})
	if e.confKeys[0] == e.confKeys[1] || e.confKeys[2] == e.confKeys[3] {
		t.Fatalf("user-initiated Confirm retries reused Idempotency-Key: %v", e.confKeys)
	}
}

type strictKlarnaMock struct {
	mu       sync.Mutex
	seq      int
	bodies   map[string][]map[string]any
	paths    []string
	omStatus string
	fraud    string
	orders   map[string]bool
}

func newStrictKlarnaMock(t *testing.T, opts ...payments.KlarnaOption) (*strictKlarnaMock, *payments.KlarnaDriver) {
	t.Helper()
	k := &strictKlarnaMock{
		bodies:   map[string][]map[string]any{},
		omStatus: "AUTHORIZED",
		fraud:    "ACCEPTED",
		orders:   map[string]bool{},
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		k.mu.Lock()
		defer k.mu.Unlock()
		p := r.URL.Path
		k.paths = append(k.paths, r.Method+" "+p)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && p == "/payments/v1/sessions":
			k.seq++
			id := fmt.Sprintf("sess_%d", k.seq)
			k.bodies["session"] = append(k.bodies["session"], b)
			_ = json.NewEncoder(w).Encode(map[string]any{"session_id": id, "client_token": "ct_" + id})
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/order"):
			k.seq++
			id := fmt.Sprintf("ord_%d", k.seq)
			k.orders[id] = true
			k.bodies["order"] = append(k.bodies["order"], b)
			_ = json.NewEncoder(w).Encode(map[string]any{"order_id": id, "fraud_status": k.fraud})
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/ordermanagement/v1/orders/"):
			id := strings.TrimPrefix(p, "/ordermanagement/v1/orders/")
			if !k.orders[id] {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error_code":"NOT_FOUND","error_messages":["not found"]}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"order_id":        id,
				"status":          k.omStatus,
				"fraud_status":    k.fraud,
				"captured_amount": 0,
			})
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/cancel"):
			id := strings.TrimSuffix(strings.TrimPrefix(p, "/ordermanagement/v1/orders/"), "/cancel")
			if !k.orders[id] {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error_code":"NOT_FOUND","error_messages":["not found"]}`)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error_code":"NOT_FOUND","error_messages":["not found"]}`)
		}
	}))
	t.Cleanup(api.Close)

	allOpts := append([]payments.KlarnaOption{
		payments.WithKlarnaBaseURL(api.URL),
		payments.WithKlarnaHTTPClient(&http.Client{}),
	}, opts...)
	d, err := payments.NewKlarnaDriver("u", "p", allOpts...)
	if err != nil {
		t.Fatal(err)
	}
	return k, d
}

// S2, S3, S4, S5, S7, K6: Klarna Confirm, auto_capture, line totals, discounts,
// Cancel before Confirm, OM-verified notifications, and fraud_status handling.
func TestKlarnaReviewRegressions(t *testing.T) {
	t.Run("S2_confirm_inherits_intent_amount_currency_country_locale", func(t *testing.T) {
		k, d := newStrictKlarnaMock(t, payments.WithKlarnaNotificationURL("https://shop.example/klarna/notify?token=secret"))
		mgr := regManager(t, testEngines(t)[0], d)
		ctx := context.Background()

		in, err := mgr.CreateIntent(ctx, "klarna", payments.CreateIntentRequest{
			Amount:    money.New(5000, "EUR"),
			Reference: "o1",
			Metadata:  map[string]string{"purchase_country": "DE", "locale": "de-DE"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.Confirm(ctx, in.ID, payments.ConfirmRequest{AuthorizationToken: "tok"}); err != nil {
			t.Fatal(err)
		}
		o := k.bodies["order"][0]
		if o["order_amount"] != float64(5000) || o["purchase_currency"] != "EUR" || o["purchase_country"] != "DE" || o["locale"] != "de-DE" {
			t.Fatalf("place-order body = %v, want 5000 EUR DE de-DE", o)
		}
		urls, _ := o["merchant_urls"].(map[string]any)
		if urls["notification"] != "https://shop.example/klarna/notify?token=secret" {
			t.Fatalf("merchant_urls.notification = %v", urls)
		}

		// Confirm with Lines that do not sum to Intent.Amount must be rejected.
		in2, _ := mgr.CreateIntent(ctx, "klarna", payments.CreateIntentRequest{Amount: money.New(5000, "EUR")})
		if _, err := mgr.Confirm(ctx, in2.ID, payments.ConfirmRequest{
			AuthorizationToken: "tok",
			Lines:              []payments.LineItem{{Name: "Wrong", Quantity: 1, UnitPrice: money.New(4000, "EUR"), Total: money.New(4000, "EUR")}},
		}); !errors.Is(err, payments.ErrInvalidAmount) {
			t.Fatalf("mismatched Confirm lines err = %v, want ErrInvalidAmount", err)
		}
	})

	t.Run("S3_automatic_capture_sends_auto_capture_and_succeeds", func(t *testing.T) {
		k, d := newStrictKlarnaMock(t)
		mgr := regManager(t, testEngines(t)[0], d)
		ctx := context.Background()

		lines := []payments.LineItem{{Name: "x", Quantity: 1, UnitPrice: money.New(5000, "SEK"), Total: money.New(5000, "SEK")}}
		in, err := mgr.CreateIntent(ctx, "klarna", payments.CreateIntentRequest{Amount: money.New(5000, "SEK"), Lines: lines})
		if err != nil {
			t.Fatal(err)
		}
		got, err := mgr.Confirm(ctx, in.ID, payments.ConfirmRequest{AuthorizationToken: "tok", Lines: lines})
		if err != nil {
			t.Fatal(err)
		}
		if k.bodies["order"][0]["auto_capture"] != true || got.Status != payments.StatusSucceeded || got.CapturedAmount.Amount != 5000 {
			t.Fatalf("automatic capture got status=%s captured=%d auto_capture=%v", got.Status, got.CapturedAmount.Amount, k.bodies["order"][0]["auto_capture"])
		}
	})

	t.Run("S5_line_totals_exact_and_negative_discount_type", func(t *testing.T) {
		k, d := newStrictKlarnaMock(t)
		ctx := context.Background()

		// Indivisible quantity=3, total=100 must still satisfy q*u - disc == total.
		if _, err := d.CreateIntent(ctx, payments.CreateIntentRequest{
			Amount: money.New(100, "SEK"),
			Lines:  []payments.LineItem{{Name: "3 for 1 kr", Quantity: 3, Total: money.New(100, "SEK"), TaxRateBP: 2500}},
		}, ""); err != nil {
			t.Fatalf("CreateIntent(3 for 100): %v", err)
		}
		l := k.bodies["session"][0]["order_lines"].([]any)[0].(map[string]any)
		q, u, tot := l["quantity"].(float64), l["unit_price"].(float64), l["total_amount"].(float64)
		disc, _ := l["total_discount_amount"].(float64)
		if q*u-disc != tot {
			t.Fatalf("order line %v: %v*%v-%v != %v", l, q, u, disc, tot)
		}

		// Negative line gets type="discount" and lines sum to order_amount.
		if _, err := d.CreateIntent(ctx, payments.CreateIntentRequest{
			Amount: money.New(4000, "SEK"),
			Lines: []payments.LineItem{
				{Name: "Item", Quantity: 1, UnitPrice: money.New(5000, "SEK"), Total: money.New(5000, "SEK")},
				{Name: "Promo", Quantity: 1, Total: money.New(-1000, "SEK")},
			},
		}, ""); err != nil {
			t.Fatalf("CreateIntent(with discount line): %v", err)
		}
		discLine := k.bodies["session"][1]["order_lines"].([]any)[1].(map[string]any)
		if discLine["type"] != "discount" {
			t.Fatalf("negative line type = %v, want discount", discLine["type"])
		}

		// Lines whose sum != order_amount must be rejected.
		if _, err := d.CreateIntent(ctx, payments.CreateIntentRequest{
			Amount: money.New(5000, "SEK"),
			Lines:  []payments.LineItem{{Name: "Item", Quantity: 1, UnitPrice: money.New(4999, "SEK"), Total: money.New(4999, "SEK")}},
		}, ""); !errors.Is(err, payments.ErrInvalidAmount) {
			t.Fatalf("mismatched line sum err = %v, want ErrInvalidAmount", err)
		}
	})

	t.Run("S7_cancel_before_confirm_succeeds_locally", func(t *testing.T) {
		k, d := newStrictKlarnaMock(t)
		mgr := regManager(t, testEngines(t)[0], d)
		ctx := context.Background()

		in, err := mgr.CreateIntent(ctx, "klarna", payments.CreateIntentRequest{Amount: money.New(5000, "SEK")})
		if err != nil {
			t.Fatal(err)
		}
		got, err := mgr.Cancel(ctx, in.ID)
		if err != nil || got.Status != payments.StatusCanceled {
			t.Fatalf("Cancel before Confirm = %+v, %v (paths: %v)", got, err, k.paths)
		}
	})

	t.Run("S4_webhook_ignores_invented_events_and_verifies_fraud_via_OM", func(t *testing.T) {
		k, d := newStrictKlarnaMock(t, payments.WithKlarnaNotificationToken("ntok"))
		mgr := regManager(t, testEngines(t)[0], d)
		ctx := context.Background()

		lines := []payments.LineItem{{Name: "x", Quantity: 1, UnitPrice: money.New(5000, "SEK"), Total: money.New(5000, "SEK")}}
		in, _ := mgr.CreateIntent(ctx, "klarna", payments.CreateIntentRequest{Amount: money.New(5000, "SEK"), CaptureMode: payments.CaptureManual, Lines: lines})
		in, _ = mgr.Confirm(ctx, in.ID, payments.ConfirmRequest{AuthorizationToken: "tok", Lines: lines})

		// Invented ORDER_CAPTURED event must be ignored, not trust body.
		body := fmt.Sprintf(`{"event_type":"ORDER_CAPTURED","order_id":%q}`, in.ProviderID)
		if err := mgr.ApplyWebhook(ctx, "klarna", &webhook.InboundEvent{Payload: []byte(body)}); err != nil {
			t.Fatal(err)
		}
		got, _ := mgr.GetIntent(ctx, in.ID)
		if got.Status == payments.StatusSucceeded {
			t.Fatalf("invented ORDER_CAPTURED moved intent to succeeded while OM says %s", k.omStatus)
		}

		// Documented FRAUD_RISK_ACCEPTED must query Order Management; if OM still says
		// fraud_status=PENDING, status stays pending rather than trusting body.
		k.mu.Lock()
		k.fraud = "PENDING"
		k.mu.Unlock()
		in2, err := mgr.CreateIntent(ctx, "klarna", payments.CreateIntentRequest{Amount: money.New(5000, "SEK"), CaptureMode: payments.CaptureManual, Lines: lines})
		if err != nil {
			t.Fatal(err)
		}
		in2, err = mgr.Confirm(ctx, in2.ID, payments.ConfirmRequest{AuthorizationToken: "tok2", Lines: lines})
		if err != nil {
			t.Fatal(err)
		}
		if in2.Status == payments.StatusAuthorized || in2.Status == payments.StatusSucceeded {
			t.Fatalf("fraud_status=PENDING Confirm status = %s, must not be authorized/succeeded", in2.Status)
		}
		if _, capErr := mgr.Capture(ctx, in2.ID, nil); !errors.Is(capErr, payments.ErrInvalidState) {
			t.Fatalf("Capture on fraud_status=PENDING err = %v, want ErrInvalidState", capErr)
		}
		notif := fmt.Sprintf(`{"event_type":"FRAUD_RISK_ACCEPTED","order_id":%q}`, in2.ProviderID)
		if err := mgr.ApplyWebhook(ctx, "klarna", &webhook.InboundEvent{Payload: []byte(notif)}); err != nil {
			t.Fatal(err)
		}
		got2, _ := mgr.GetIntent(ctx, in2.ID)
		if got2.Status == payments.StatusAuthorized || got2.Status == payments.StatusSucceeded {
			t.Fatalf("FRAUD_RISK_ACCEPTED trusted body while OM said fraud_status=PENDING: got %s", got2.Status)
		}

		// Once OM confirms fraud_status=ACCEPTED, notification promotes to authorized.
		k.mu.Lock()
		k.fraud = "ACCEPTED"
		k.mu.Unlock()
		if err := mgr.ApplyWebhook(ctx, "klarna", &webhook.InboundEvent{Payload: []byte(notif)}); err != nil {
			t.Fatal(err)
		}
		got2, _ = mgr.GetIntent(ctx, in2.ID)
		if got2.Status != payments.StatusAuthorized {
			t.Fatalf("after OM confirmed ACCEPTED, status = %s, want authorized", got2.Status)
		}
	})

	t.Run("K6_reconcile_respects_fraud_pending", func(t *testing.T) {
		k, d := newStrictKlarnaMock(t)
		k.fraud = "PENDING"
		mgr := regManager(t, testEngines(t)[0], d)
		ctx := context.Background()

		lines := []payments.LineItem{{Name: "x", Quantity: 1, UnitPrice: money.New(5000, "SEK"), Total: money.New(5000, "SEK")}}
		in, _ := mgr.CreateIntent(ctx, "klarna", payments.CreateIntentRequest{Amount: money.New(5000, "SEK"), CaptureMode: payments.CaptureManual, Lines: lines})
		in, _ = mgr.Confirm(ctx, in.ID, payments.ConfirmRequest{AuthorizationToken: "tok", Lines: lines})
		got, err := mgr.Reconcile(ctx, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == payments.StatusAuthorized || got.Status == payments.StatusSucceeded {
			t.Fatalf("fraud_status=PENDING reconciled to %s (capturable)", got.Status)
		}
		if _, capErr := mgr.Capture(ctx, got.ID, nil); !errors.Is(capErr, payments.ErrInvalidState) {
			t.Fatalf("Capture on reconciled fraud_status=PENDING err = %v, want ErrInvalidState", capErr)
		}
		// Canceling a fraud-PENDING placed order still calls Order Management /cancel.
		if _, err := mgr.Cancel(ctx, got.ID); err != nil {
			t.Fatalf("Cancel on fraud-PENDING order: %v", err)
		}
		foundOMCancel := false
		for _, p := range k.paths {
			if strings.HasPrefix(p, "POST /ordermanagement/v1/orders/") && strings.HasSuffix(p, "/cancel") {
				foundOMCancel = true
			}
		}
		if !foundOMCancel {
			t.Fatalf("Cancel on fraud-PENDING placed order skipped OM cancel; paths=%v", k.paths)
		}
	})

	t.Run("N2_cancel_refused_after_ambiguous_confirm_and_allowed_after_permanent_confirm_error", func(t *testing.T) {
		var (
			mu          sync.Mutex
			confirmMode = "timeout" // "timeout", "ok", "bad"
			orders      = map[string]string{}
		)
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			mu.Lock()
			defer mu.Unlock()
			p := r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && p == "/payments/v1/sessions":
				_ = json.NewEncoder(w).Encode(map[string]any{"session_id": fmt.Sprintf("sess_%d", len(orders)+1), "client_token": "ct"})
			case r.Method == http.MethodPost && strings.HasSuffix(p, "/order"):
				switch confirmMode {
				case "timeout":
					orders["ord_n2"] = "CAPTURED"
					w.WriteHeader(http.StatusGatewayTimeout)
				case "ok":
					orders["ord_n2"] = "CAPTURED"
					_ = json.NewEncoder(w).Encode(map[string]any{"order_id": "ord_n2", "fraud_status": "ACCEPTED"})
				case "bad":
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"error_code": "BAD_VALUE", "error_messages": []string{"invalid token"}})
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer api.Close()

		d, _ := payments.NewKlarnaDriver("u", "p", payments.WithKlarnaBaseURL(api.URL), payments.WithKlarnaHTTPClient(&http.Client{}))
		mgr := regManager(t, testEngines(t)[0], d)
		ctx := context.Background()

		// 1. Ambiguous 504 on Confirm: local Cancel MUST be refused so the captured order is not orphaned.
		in, err := mgr.CreateIntent(ctx, "klarna", payments.CreateIntentRequest{Amount: money.New(5000, "SEK"), Reference: "o-n2"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.Confirm(ctx, in.ID, payments.ConfirmRequest{AuthorizationToken: "tok_n2"}); err == nil {
			t.Fatal("expected 504 error from Confirm")
		}
		if _, err := mgr.Cancel(ctx, in.ID); !errors.Is(err, payments.ErrInvalidState) {
			t.Fatalf("Cancel after ambiguous Confirm err = %v, want ErrInvalidState", err)
		}
		// Retrying Confirm with the same AuthorizationToken recovers ord_n2 cleanly.
		mu.Lock()
		confirmMode = "ok"
		mu.Unlock()
		recovered, err := mgr.Confirm(ctx, in.ID, payments.ConfirmRequest{AuthorizationToken: "tok_n2"})
		if err != nil || recovered.ProviderID != "ord_n2" || recovered.Status != payments.StatusSucceeded {
			t.Fatalf("retry Confirm = %+v, %v", recovered, err)
		}

		// 2. Permanent 400 on first Confirm resets confirm_attempted so local Cancel still works.
		mu.Lock()
		confirmMode = "bad"
		mu.Unlock()
		in2, err := mgr.CreateIntent(ctx, "klarna", payments.CreateIntentRequest{Amount: money.New(5000, "SEK"), Reference: "o-n2b"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.Confirm(ctx, in2.ID, payments.ConfirmRequest{AuthorizationToken: "bad_tok"}); err == nil {
			t.Fatal("expected permanent 400 from Confirm")
		}
		canceled, err := mgr.Cancel(ctx, in2.ID)
		if err != nil || canceled.Status != payments.StatusCanceled {
			t.Fatalf("Cancel after permanent Confirm failure = %+v, %v", canceled, err)
		}
	})

	t.Run("R3_2_klarna_incomplete_session_clears_confirm_attempted_and_cancels", func(t *testing.T) {
		var (
			mu         sync.Mutex
			sessStatus = "incomplete"
			orderN     int
		)
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			p := r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && p == "/payments/v1/sessions":
				_ = json.NewEncoder(w).Encode(map[string]any{"session_id": "sess_r3", "client_token": "ct"})
			case r.Method == http.MethodGet && p == "/payments/v1/sessions/sess_r3":
				_ = json.NewEncoder(w).Encode(map[string]any{"status": sessStatus})
			case r.Method == http.MethodPost && strings.HasSuffix(p, "/order"):
				orderN++
				if orderN == 1 {
					w.WriteHeader(http.StatusGatewayTimeout)
					return
				}
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error_code":"NOT_FOUND","error_messages":["The authorization does not exist"]}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer api.Close()

		d, _ := payments.NewKlarnaDriver("u", "p", payments.WithKlarnaBaseURL(api.URL), payments.WithKlarnaHTTPClient(&http.Client{}))
		for _, eng := range testEngines(t) {
			t.Run(eng.name, func(t *testing.T) {
				mu.Lock()
				orderN = 0
				sessStatus = "incomplete"
				mu.Unlock()
				mgr := regManager(t, eng, d)
				ctx := context.Background()

				in, err := mgr.CreateIntent(ctx, "klarna", payments.CreateIntentRequest{Amount: money.New(5000, "SEK"), Reference: "o-r3"})
				if err != nil {
					t.Fatal(err)
				}
				// Lost 504 on Confirm, then expired 404 on retry.
				_, _ = mgr.Confirm(ctx, in.ID, payments.ConfirmRequest{AuthorizationToken: "tok"})
				_, _ = mgr.Confirm(ctx, in.ID, payments.ConfirmRequest{AuthorizationToken: "tok"})

				// If Klarna says session is complete, Reconcile and Cancel refuse.
				mu.Lock()
				sessStatus = "complete"
				mu.Unlock()
				if _, err := mgr.Reconcile(ctx, in.ID); !errors.Is(err, payments.ErrInvalidState) {
					t.Fatalf("Reconcile on complete session err = %v, want ErrInvalidState", err)
				}
				if _, err := mgr.Cancel(ctx, in.ID); !errors.Is(err, payments.ErrInvalidState) {
					t.Fatalf("Cancel on complete session err = %v, want ErrInvalidState", err)
				}

				// When Klarna says session is incomplete, Reconcile heals and Cancel succeeds!
				mu.Lock()
				sessStatus = "incomplete"
				mu.Unlock()
				if _, err := mgr.Reconcile(ctx, in.ID); err != nil {
					t.Fatalf("Reconcile on incomplete session: %v", err)
				}
				canceled, err := mgr.Cancel(ctx, in.ID)
				if err != nil || canceled.Status != payments.StatusCanceled {
					t.Fatalf("Cancel on incomplete session = %+v, %v", canceled, err)
				}
			})
		}
	})

	t.Run("R4_2_klarna_cancel_races_inflight_confirm_same_and_cross_manager", func(t *testing.T) {
		for _, eng := range testEngines(t) {
			t.Run(eng.name, func(t *testing.T) {
				for _, crossManager := range []bool{false, true} {
					mode := "same_manager"
					if crossManager {
						mode = "cross_manager"
					}
					t.Run(mode, func(t *testing.T) {
						var (
							mu      sync.Mutex
							placed  bool
							started = make(chan struct{})
							release = make(chan struct{})
						)
						api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							p := r.URL.Path
							w.Header().Set("Content-Type", "application/json")
							switch {
							case r.Method == http.MethodPost && p == "/payments/v1/sessions":
								_ = json.NewEncoder(w).Encode(map[string]any{"session_id": "sess_r4", "client_token": "ct"})
							case r.Method == http.MethodGet && p == "/payments/v1/sessions/sess_r4":
								mu.Lock()
								st := "incomplete"
								if placed {
									st = "complete"
								}
								mu.Unlock()
								_ = json.NewEncoder(w).Encode(map[string]any{"status": st})
							case r.Method == http.MethodPost && strings.HasSuffix(p, "/order"):
								close(started)
								<-release
								mu.Lock()
								placed = true
								mu.Unlock()
								_ = json.NewEncoder(w).Encode(map[string]any{"order_id": "ord_r4", "fraud_status": "ACCEPTED"})
							default:
								w.WriteHeader(http.StatusNotFound)
							}
						}))
						defer api.Close()

						d, err := payments.NewKlarnaDriver("u", "p", payments.WithKlarnaBaseURL(api.URL), payments.WithKlarnaHTTPClient(&http.Client{}))
						if err != nil {
							t.Fatal(err)
						}
						db := eng.open(t)
						mgr1, err := payments.NewManager(db, eng.dialect)
						if err != nil {
							t.Fatal(err)
						}
						if err := mgr1.Migrate(context.Background()); err != nil {
							t.Fatal(err)
						}
						if err := mgr1.RegisterDriver(d); err != nil {
							t.Fatal(err)
						}
						cancelMgr := mgr1
						if crossManager {
							mgr2, err := payments.NewManager(db, eng.dialect)
							if err != nil {
								t.Fatal(err)
							}
							if err := mgr2.RegisterDriver(d); err != nil {
								t.Fatal(err)
							}
							cancelMgr = mgr2
						}

						ctx := context.Background()
						in, err := mgr1.CreateIntent(ctx, "klarna", payments.CreateIntentRequest{Amount: money.New(5000, "SEK"), Reference: "o-r4"})
						if err != nil {
							t.Fatal(err)
						}

						done := make(chan struct{})
						var confErr error
						go func() {
							_, confErr = mgr1.Confirm(ctx, in.ID, payments.ConfirmRequest{AuthorizationToken: "tok"})
							close(done)
						}()
						<-started
						_, cancelErr := cancelMgr.Cancel(ctx, in.ID)
						close(release)
						<-done

						final, err := mgr1.GetIntent(ctx, in.ID)
						if err != nil {
							t.Fatal(err)
						}
						if final.Status != payments.StatusSucceeded || final.ProviderID != "ord_r4" || final.CapturedAmount.Amount != 5000 {
							t.Fatalf("final = %+v (cancelErr=%v confErr=%v); want succeeded with ord_r4 and captured 5000", final, cancelErr, confErr)
						}
						if !crossManager && !errors.Is(cancelErr, payments.ErrInvalidState) {
							t.Fatalf("same-manager Cancel during in-flight Confirm err = %v, want ErrInvalidState", cancelErr)
						}
						if crossManager && !errors.Is(confErr, payments.ErrInvalidState) {
							t.Fatalf("cross-manager Confirm after concurrent Cancel err = %v, want ErrInvalidState alongside recovered intent", confErr)
						}
					})
				}
			})
		}
	})

	t.Run("R5_2_klarna_cross_process_cancel_wins_fraud_pending_recovers_order", func(t *testing.T) {
		for _, eng := range testEngines(t) {
			t.Run(eng.name, func(t *testing.T) {
				var (
					mu         sync.Mutex
					placed     bool
					orderStart = make(chan struct{})
					orderGo    = make(chan struct{})
				)
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					p := r.URL.Path
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodPost && p == "/payments/v1/sessions":
						_ = json.NewEncoder(w).Encode(map[string]any{"session_id": "sess_r5_2", "client_token": "ct"})
					case r.Method == http.MethodGet && p == "/payments/v1/sessions/sess_r5_2":
						mu.Lock()
						st := "incomplete"
						if placed {
							st = "complete"
						}
						mu.Unlock()
						_ = json.NewEncoder(w).Encode(map[string]any{"status": st})
					case r.Method == http.MethodPost && strings.HasSuffix(p, "/order"):
						close(orderStart)
						<-orderGo
						mu.Lock()
						placed = true
						mu.Unlock()
						_ = json.NewEncoder(w).Encode(map[string]any{"order_id": "ord_r5_2", "fraud_status": "PENDING"})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer api.Close()

				d, err := payments.NewKlarnaDriver("u", "p", payments.WithKlarnaBaseURL(api.URL), payments.WithKlarnaHTTPClient(&http.Client{}))
				if err != nil {
					t.Fatal(err)
				}
				db := eng.open(t)
				mgr1, err := payments.NewManager(db, eng.dialect)
				if err != nil {
					t.Fatal(err)
				}
				if err := mgr1.Migrate(context.Background()); err != nil {
					t.Fatal(err)
				}
				if err := mgr1.RegisterDriver(d); err != nil {
					t.Fatal(err)
				}
				mgr2, err := payments.NewManager(db, eng.dialect)
				if err != nil {
					t.Fatal(err)
				}
				if err := mgr2.RegisterDriver(d); err != nil {
					t.Fatal(err)
				}

				ctx := context.Background()
				in, err := mgr1.CreateIntent(ctx, "klarna", payments.CreateIntentRequest{Amount: money.New(5000, "SEK"), Reference: "o-r5-2"})
				if err != nil {
					t.Fatal(err)
				}

				done := make(chan struct{})
				var confErr error
				go func() {
					_, confErr = mgr1.Confirm(ctx, in.ID, payments.ConfirmRequest{AuthorizationToken: "tok"})
					close(done)
				}()
				<-orderStart
				if _, err := mgr2.Cancel(ctx, in.ID); err != nil {
					t.Fatalf("mgr2.Cancel: %v", err)
				}
				close(orderGo)
				<-done

				final, err := mgr1.GetIntent(ctx, in.ID)
				if err != nil {
					t.Fatal(err)
				}
				if final.Status != payments.StatusPending || final.ProviderID != "ord_r5_2" || final.ProviderReference != "ord_r5_2" {
					t.Fatalf("final = %+v (confErr=%v); want pending with ord_r5_2 recorded", final, confErr)
				}
				if !errors.Is(confErr, payments.ErrInvalidState) {
					t.Fatalf("Confirm err = %v, want ErrInvalidState", confErr)
				}
			})
		}
	})

	t.Run("R5_3_klarna_cross_process_cancel_cas_preserves_authorized_order", func(t *testing.T) {
		for _, eng := range testEngines(t) {
			t.Run(eng.name, func(t *testing.T) {
				var (
					mu          sync.Mutex
					placed      bool
					orderStart  = make(chan struct{})
					orderGo     = make(chan struct{})
					sessStarted = make(chan struct{})
					sessGo      = make(chan struct{})
				)
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					p := r.URL.Path
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodPost && p == "/payments/v1/sessions":
						_ = json.NewEncoder(w).Encode(map[string]any{"session_id": "sess_r5_3", "client_token": "ct"})
					case r.Method == http.MethodGet && p == "/payments/v1/sessions/sess_r5_3":
						mu.Lock()
						st := "incomplete"
						if placed {
							st = "complete"
						}
						mu.Unlock()
						close(sessStarted)
						<-sessGo
						_ = json.NewEncoder(w).Encode(map[string]any{"status": st})
					case r.Method == http.MethodPost && strings.HasSuffix(p, "/order"):
						close(orderStart)
						<-orderGo
						mu.Lock()
						placed = true
						mu.Unlock()
						_ = json.NewEncoder(w).Encode(map[string]any{"order_id": "ord_r5_3", "fraud_status": "ACCEPTED"})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer api.Close()

				d, err := payments.NewKlarnaDriver("u", "p", payments.WithKlarnaBaseURL(api.URL), payments.WithKlarnaHTTPClient(&http.Client{}))
				if err != nil {
					t.Fatal(err)
				}
				db := eng.open(t)
				mgr1, err := payments.NewManager(db, eng.dialect)
				if err != nil {
					t.Fatal(err)
				}
				if err := mgr1.Migrate(context.Background()); err != nil {
					t.Fatal(err)
				}
				if err := mgr1.RegisterDriver(d); err != nil {
					t.Fatal(err)
				}
				mgr2, err := payments.NewManager(db, eng.dialect)
				if err != nil {
					t.Fatal(err)
				}
				if err := mgr2.RegisterDriver(d); err != nil {
					t.Fatal(err)
				}

				ctx := context.Background()
				in, err := mgr1.CreateIntent(ctx, "klarna", payments.CreateIntentRequest{Amount: money.New(5000, "SEK"), Reference: "o-r5-3", CaptureMode: payments.CaptureManual})
				if err != nil {
					t.Fatal(err)
				}

				confDone := make(chan struct{})
				var confErr error
				go func() {
					_, confErr = mgr1.Confirm(ctx, in.ID, payments.ConfirmRequest{AuthorizationToken: "tok"})
					close(confDone)
				}()
				<-orderStart

				cancelDone := make(chan struct{})
				var cancelErr error
				go func() {
					_, cancelErr = mgr2.Cancel(ctx, in.ID)
					close(cancelDone)
				}()
				<-sessStarted
				close(orderGo)
				<-confDone
				close(sessGo)
				<-cancelDone

				final, err := mgr1.GetIntent(ctx, in.ID)
				if err != nil {
					t.Fatal(err)
				}
				if confErr != nil {
					t.Fatalf("Confirm err = %v", confErr)
				}
				if !errors.Is(cancelErr, payments.ErrInvalidState) {
					t.Fatalf("stale local Cancel err = %v, want ErrInvalidState", cancelErr)
				}
				if final.Status != payments.StatusAuthorized || final.ProviderID != "ord_r5_3" {
					t.Fatalf("final = %+v; want authorized with ord_r5_3 preserved", final)
				}
			})
		}
	})
}

func TestSwishRefundLateCallbackAndMultiGenRegression(t *testing.T) {
	t.Run("R4_1_verified_paid_callback_after_settle_release_counts_refund", func(t *testing.T) {
		for _, eng := range testEngines(t) {
			t.Run(eng.name, func(t *testing.T) {
				var (
					mu       sync.Mutex
					order    []string
					executed = map[string]bool{}
					consumed = map[string]bool{}
					visible  bool
					parentID string
				)
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					p := r.URL.Path
					id := p[strings.LastIndex(p, "/")+1:]
					switch {
					case r.Method == http.MethodPut && strings.HasPrefix(p, "/api/v2/paymentrequests/"):
						w.WriteHeader(http.StatusCreated)
					case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/paymentrequests/"):
						_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": "PAID", "paymentReference": "BANKREF1", "payeeAlias": "1231181189", "amount": 1000.00, "currency": "SEK"})
					case r.Method == http.MethodPut && strings.HasPrefix(p, "/api/v2/refunds/"):
						if consumed[id] {
							w.WriteHeader(http.StatusUnprocessableEntity)
							_, _ = io.WriteString(w, `[{"errorCode":"RP09","errorMessage":"used"}]`)
							return
						}
						consumed[id] = true
						order = append(order, id)
						if len(order) == 1 {
							executed[id] = true
							w.WriteHeader(http.StatusGatewayTimeout)
							return
						}
						w.WriteHeader(http.StatusInternalServerError)
					case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/refunds/"):
						if !executed[id] || !visible {
							w.WriteHeader(http.StatusNotFound)
							return
						}
						_, _ = io.WriteString(w, fmt.Sprintf(`{"id":%q,"originalPaymentReference":"BANKREF1","payerPaymentReference":%q,"amount":300.00,"currency":"SEK","status":"PAID"}`, id, parentID))
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer api.Close()

				d, err := payments.NewSwishDriver(payments.SwishConfig{
					PayeeAlias:  "1231181189",
					CallbackURL: "https://shop.example/cb",
					BaseURL:     api.URL,
				}, payments.WithSwishHTTPClient(fastSwishRetryClient()), payments.WithSwishCallbackToken("tok"))
				if err != nil {
					t.Fatal(err)
				}
				now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
				var clkMu sync.Mutex
				clk := func() time.Time {
					clkMu.Lock()
					defer clkMu.Unlock()
					return now
				}
				mgr := regManagerWithClock(t, eng, d, clk)
				ctx := context.Background()

				in, err := mgr.CreateIntent(ctx, "swish", payments.CreateIntentRequest{Amount: money.New(100000, "SEK"), Reference: "order1", IdempotencyKey: "k-r4-1"})
				if err != nil {
					t.Fatal(err)
				}
				mu.Lock()
				parentID = in.ProviderID
				mu.Unlock()
				cb := fmt.Sprintf(`{"id":%q,"status":"PAID","paymentReference":"BANKREF1"}`, in.ProviderID)
				if err := mgr.ApplyWebhook(ctx, "swish", &webhook.InboundEvent{Payload: []byte(cb)}); err != nil {
					t.Fatal(err)
				}

				amt := money.New(30000, "SEK")
				for i := 0; i < 3; i++ {
					_, _ = mgr.Refund(ctx, in.ID, payments.RefundRequest{Amount: &amt, IdempotencyKey: "ref-r4-1"})
					clkMu.Lock()
					now = now.Add(16 * time.Minute)
					clkMu.Unlock()
				}
				got, _ := mgr.GetIntent(ctx, in.ID)
				if got.RefundedAmount.Amount != 0 {
					t.Fatalf("after settle release, RefundedAmount = %d, want 0", got.RefundedAmount.Amount)
				}

				// Late verified PAID callback for gen0 must resurrect the settle-released row and count 30000.
				mu.Lock()
				visible = true
				g0 := order[0]
				g1 := order[1]
				mu.Unlock()
				refCB0 := fmt.Sprintf(`{"id":%q,"originalPaymentReference":"BANKREF1","payerPaymentReference":%q,"status":"PAID","amount":300.00,"currency":"SEK"}`, g0, in.ProviderID)
				if err := mgr.ApplyWebhook(ctx, "swish", &webhook.InboundEvent{Payload: []byte(refCB0)}); err != nil {
					t.Fatal(err)
				}
				got, _ = mgr.GetIntent(ctx, in.ID)
				if got.RefundedAmount.Amount != 30000 {
					t.Fatalf("after verified PAID callback for gen0, RefundedAmount = %d, want 30000", got.RefundedAmount.Amount)
				}

				// If gen1 ALSO executed at Swish, its verified PAID callback must insert a distinct succeeded row so both 30000 payouts are counted (60000 total).
				mu.Lock()
				executed[g1] = true
				mu.Unlock()
				refCB1 := fmt.Sprintf(`{"id":%q,"originalPaymentReference":"BANKREF1","payerPaymentReference":%q,"status":"PAID","amount":300.00,"currency":"SEK"}`, g1, in.ProviderID)
				if err := mgr.ApplyWebhook(ctx, "swish", &webhook.InboundEvent{Payload: []byte(refCB1)}); err != nil {
					t.Fatal(err)
				}
				got, _ = mgr.GetIntent(ctx, in.ID)
				list, _ := mgr.ListRefunds(ctx, in.ID)
				if got.RefundedAmount.Amount != 60000 || len(list) != 2 {
					t.Fatalf("after both gen0 and gen1 PAID callbacks: RefundedAmount = %d, rows = %d; want 60000 and 2", got.RefundedAmount.Amount, len(list))
				}
			})
		}
	})

	t.Run("R4_low_corrupt_provider_attempts_logged_and_fails_safe", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

		eng := testEngines(t)[0]
		db := eng.open(t)
		d := payments.NewFakeDriver()
		mgr, err := payments.NewManager(db, eng.dialect, payments.WithLogger(logger))
		if err != nil {
			t.Fatal(err)
		}
		if err := mgr.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := mgr.RegisterDriver(d); err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		in, err := mgr.CreateIntent(ctx, "fake", payments.CreateIntentRequest{Amount: money.New(1000, "SEK")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.Confirm(ctx, in.ID, payments.ConfirmRequest{}); err != nil {
			t.Fatal(err)
		}
		ref, err := mgr.Refund(ctx, in.ID, payments.RefundRequest{IdempotencyKey: "k-corrupt"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE tjo_payment_refunds SET provider_attempts = '{not-json' WHERE id = ?`, ref.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.ListRefunds(ctx, in.ID); err != nil {
			t.Fatalf("ListRefunds on corrupt provider_attempts: %v", err)
		}
		if !strings.Contains(logBuf.String(), "corrupt provider_attempts") {
			t.Fatalf("expected warning log for corrupt provider_attempts, got %q", logBuf.String())
		}
	})
}

// Regression (#230 review): Swish uses trackedRefundDriver with its own
// proof-of-absence and settle-window design. The non-tracked retry-release
// rule must not apply to Swish, and releaseFailedRefund must guard on
// provider_refund_id IS NULL so a concurrent CREATED callback is never
// overwritten to failed.
func TestSwishRefundRetryPreservesPendingOn403AndRF08AndCAS(t *testing.T) {
	t.Run("403_on_verification_get_holds_reservation", func(t *testing.T) {
		for _, eng := range testEngines(t) {
			t.Run(eng.name, func(t *testing.T) {
				var (
					mu       sync.Mutex
					order    []string
					getCalls int
					visible  bool
					parentID string
				)
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					p := r.URL.Path
					id := p[strings.LastIndex(p, "/")+1:]
					switch {
					case r.Method == http.MethodPut && strings.HasPrefix(p, "/api/v2/paymentrequests/"):
						w.WriteHeader(http.StatusCreated)
					case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/paymentrequests/"):
						_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": "PAID", "paymentReference": "BANKREF1", "payeeAlias": "1231181189", "amount": 1000.00, "currency": "SEK"})
					case r.Method == http.MethodPut && strings.HasPrefix(p, "/api/v2/refunds/"):
						order = append(order, id)
						w.WriteHeader(http.StatusGatewayTimeout)
					case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/refunds/"):
						if visible {
							_, _ = io.WriteString(w, fmt.Sprintf(`{"id":%q,"originalPaymentReference":"BANKREF1","payerPaymentReference":%q,"amount":300.00,"currency":"SEK","status":"PAID"}`, id, parentID))
							return
						}
						getCalls++
						// Call 1 (after PUT 504) and Call 2 (pre-retry Reconcile) get 404;
						// Call 3 (RefundTracked's verification GET) returns 403 (Permanent() == true).
						if getCalls <= 2 {
							w.WriteHeader(http.StatusNotFound)
							return
						}
						w.WriteHeader(http.StatusForbidden)
						_, _ = io.WriteString(w, `[{"errorCode":"ACMT03","errorMessage":"forbidden"}]`)
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer api.Close()

				d, err := payments.NewSwishDriver(payments.SwishConfig{
					PayeeAlias: "1231181189", CallbackURL: "https://shop.example/cb", BaseURL: api.URL,
				}, payments.WithSwishHTTPClient(fastSwishRetryClient()), payments.WithSwishCallbackToken("tok"))
				if err != nil {
					t.Fatal(err)
				}
				now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
				var clkMu sync.Mutex
				clk := func() time.Time { clkMu.Lock(); defer clkMu.Unlock(); return now }
				mgr := regManagerWithClock(t, eng, d, clk)
				ctx := context.Background()

				in, err := mgr.CreateIntent(ctx, "swish", payments.CreateIntentRequest{Amount: money.New(100000, "SEK"), Reference: "order1", IdempotencyKey: "k-sw403"})
				if err != nil {
					t.Fatal(err)
				}
				mu.Lock()
				parentID = in.ProviderID
				mu.Unlock()
				cb := fmt.Sprintf(`{"id":%q,"status":"PAID","paymentReference":"BANKREF1"}`, in.ProviderID)
				if err := mgr.ApplyWebhook(ctx, "swish", &webhook.InboundEvent{Payload: []byte(cb)}); err != nil {
					t.Fatal(err)
				}

				amt := money.New(30000, "SEK")
				_, _ = mgr.Refund(ctx, in.ID, payments.RefundRequest{Amount: &amt, IdempotencyKey: "ref-sw403"})
				clkMu.Lock()
				now = now.Add(1 * time.Minute)
				clkMu.Unlock()
				// Retry hits Reconcile (404) then RefundTracked GET (403): must NOT release!
				_, _ = mgr.Refund(ctx, in.ID, payments.RefundRequest{Amount: &amt, IdempotencyKey: "ref-sw403"})

				mu.Lock()
				visible = true
				g0 := order[0]
				mu.Unlock()
				paidCB := fmt.Sprintf(`{"id":%q,"originalPaymentReference":"BANKREF1","payerPaymentReference":%q,"amount":300.00,"currency":"SEK","status":"PAID"}`, g0, parentID)
				if err := mgr.ApplyWebhook(ctx, "swish", &webhook.InboundEvent{Payload: []byte(paidCB)}); err != nil {
					t.Fatal(err)
				}
				got, _ := mgr.GetIntent(ctx, in.ID)
				if got.RefundedAmount.Amount != 30000 {
					t.Fatalf("RefundedAmount = %d, want 30000 after 403 verification GET + PAID callback", got.RefundedAmount.Amount)
				}
			})
		}
	})

	t.Run("422_RF08_after_settle_window_preserves_late_paid_callback", func(t *testing.T) {
		for _, eng := range testEngines(t) {
			t.Run(eng.name, func(t *testing.T) {
				var (
					mu       sync.Mutex
					order    []string
					consumed = map[string]bool{}
					visible  bool
					parentID string
				)
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					p := r.URL.Path
					id := p[strings.LastIndex(p, "/")+1:]
					switch {
					case r.Method == http.MethodPut && strings.HasPrefix(p, "/api/v2/paymentrequests/"):
						w.WriteHeader(http.StatusCreated)
					case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/paymentrequests/"):
						_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": "PAID", "paymentReference": "BANKREF1", "payeeAlias": "1231181189", "amount": 1000.00, "currency": "SEK"})
					case r.Method == http.MethodPut && strings.HasPrefix(p, "/api/v2/refunds/"):
						if consumed[id] {
							writeSwishRP09(w)
							return
						}
						consumed[id] = true
						order = append(order, id)
						if len(order) == 1 {
							w.WriteHeader(http.StatusGatewayTimeout)
							return
						}
						// gen1 gets 422 RF08 precisely because gen0 refunded the payment!
						w.WriteHeader(http.StatusUnprocessableEntity)
						_, _ = io.WriteString(w, `[{"errorCode":"RF08","errorMessage":"Amount value is too large"}]`)
					case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/refunds/"):
						if visible && len(order) > 0 && id == order[0] {
							_, _ = io.WriteString(w, fmt.Sprintf(`{"id":%q,"originalPaymentReference":"BANKREF1","payerPaymentReference":%q,"amount":1000.00,"currency":"SEK","status":"PAID"}`, id, parentID))
							return
						}
						w.WriteHeader(http.StatusNotFound)
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer api.Close()

				d, err := payments.NewSwishDriver(payments.SwishConfig{
					PayeeAlias: "1231181189", CallbackURL: "https://shop.example/cb", BaseURL: api.URL,
				}, payments.WithSwishHTTPClient(fastSwishRetryClient()), payments.WithSwishCallbackToken("tok"))
				if err != nil {
					t.Fatal(err)
				}
				now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
				var clkMu sync.Mutex
				clk := func() time.Time { clkMu.Lock(); defer clkMu.Unlock(); return now }
				mgr := regManagerWithClock(t, eng, d, clk)
				ctx := context.Background()

				in, err := mgr.CreateIntent(ctx, "swish", payments.CreateIntentRequest{Amount: money.New(100000, "SEK"), Reference: "order1", IdempotencyKey: "k-rf08"})
				if err != nil {
					t.Fatal(err)
				}
				mu.Lock()
				parentID = in.ProviderID
				mu.Unlock()
				cb := fmt.Sprintf(`{"id":%q,"status":"PAID","paymentReference":"BANKREF1"}`, in.ProviderID)
				if err := mgr.ApplyWebhook(ctx, "swish", &webhook.InboundEvent{Payload: []byte(cb)}); err != nil {
					t.Fatal(err)
				}

				amt := money.New(100000, "SEK")
				_, _ = mgr.Refund(ctx, in.ID, payments.RefundRequest{Amount: &amt, IdempotencyKey: "ref-rf08"})
				clkMu.Lock()
				now = now.Add(16 * time.Minute)
				clkMu.Unlock()
				// gen1 gets 422 RF08 after settle window: must NOT mark row failed without settle prefix.
				_, _ = mgr.Refund(ctx, in.ID, payments.RefundRequest{Amount: &amt, IdempotencyKey: "ref-rf08"})

				mu.Lock()
				visible = true
				g0 := order[0]
				mu.Unlock()
				paidCB := fmt.Sprintf(`{"id":%q,"originalPaymentReference":"BANKREF1","payerPaymentReference":%q,"amount":1000.00,"currency":"SEK","status":"PAID"}`, g0, parentID)
				if err := mgr.ApplyWebhook(ctx, "swish", &webhook.InboundEvent{Payload: []byte(paidCB)}); err != nil {
					t.Fatal(err)
				}
				got, _ := mgr.GetIntent(ctx, in.ID)
				if got.RefundedAmount.Amount != 100000 {
					t.Fatalf("RefundedAmount = %d, want 100000 after RF08 + late PAID callback", got.RefundedAmount.Amount)
				}
			})
		}
	})
}
