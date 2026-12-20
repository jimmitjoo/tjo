package payments_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/httpclient"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/payments"
	"github.com/jimmitjoo/tjo/webhook"
)

type bookkeepingEnv struct {
	t         *testing.T
	eng       testEngine
	db        *sql.DB
	mgr       *payments.Manager
	piID      string
	intent    *payments.Intent
	posts     atomic.Int32
	mu        sync.Mutex
	confKeys  []string
	onRefund  func(w http.ResponseWriter, r *http.Request, n int32)
	onGet     func(w http.ResponseWriter, r *http.Request)
	onList    func(w http.ResponseWriter, r *http.Request)
	onCapture func(w http.ResponseWriter, r *http.Request)
	onConfirm func(w http.ResponseWriter, r *http.Request, n int)
	initial   string
	mgrOpts   []payments.ManagerOption
}

func bkWriteJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func bkRefundObj(id string, amt int64, status, pi string) map[string]any {
	return map[string]any{"id": id, "amount": amt, "currency": "sek", "status": status, "payment_intent": pi}
}

func newBookkeepingEnv(t *testing.T, eng testEngine, client *http.Client, setup func(e *bookkeepingEnv)) *bookkeepingEnv {
	t.Helper()
	e := &bookkeepingEnv{
		t:       t,
		eng:     eng,
		piID:    fmt.Sprintf("pi_bk_%d", time.Now().UnixNano()),
		initial: "succeeded",
	}
	if setup != nil {
		setup(e)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents":
			recv := int64(1000)
			if e.initial != "succeeded" {
				recv = 0
			}
			bkWriteJSON(w, 200, map[string]any{
				"id": e.piID, "status": e.initial, "amount": 1000,
				"amount_received": recv, "currency": "sek", "client_secret": "sec",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
			n := e.posts.Add(1)
			if e.onRefund != nil {
				e.onRefund(w, r, n)
				return
			}
			bkWriteJSON(w, 200, bkRefundObj(fmt.Sprintf("re_%d", n), 0, "succeeded", e.piID))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/payment_intents/"+e.piID:
			if e.onGet != nil {
				e.onGet(w, r)
				return
			}
			bkWriteJSON(w, 200, map[string]any{
				"id": e.piID, "status": e.initial, "amount": 1000,
				"amount_received": 1000, "currency": "sek",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/refunds" && e.onList != nil:
			e.onList(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents/"+e.piID+"/capture":
			e.onCapture(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents/"+e.piID+"/confirm":
			e.mu.Lock()
			e.confKeys = append(e.confKeys, r.Header.Get("Idempotency-Key"))
			n := len(e.confKeys)
			e.mu.Unlock()
			e.onConfirm(w, r, n)
		default:
			bkWriteJSON(w, 404, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "not found"}})
		}
	}))
	t.Cleanup(srv.Close)

	if client == nil {
		client = &http.Client{}
	}
	e.db = eng.open(t)
	mgr, err := payments.NewManager(e.db, eng.dialect, e.mgrOpts...)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	sd, err := payments.NewStripeDriver("sk_test_bk", payments.WithStripeBaseURL(srv.URL), payments.WithStripeHTTPClient(client))
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.RegisterDriver(sd); err != nil {
		t.Fatal(err)
	}
	e.mgr = mgr
	capMode := payments.CaptureAutomatic
	if e.initial == "requires_capture" {
		capMode = payments.CaptureManual
	}
	in, err := mgr.CreateIntent(context.Background(), "stripe", payments.CreateIntentRequest{
		Amount:      money.New(1000, "SEK"),
		CaptureMode: capMode,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.intent = in
	return e
}

func (e *bookkeepingEnv) hook(evType string, obj map[string]any) error {
	body, _ := json.Marshal(map[string]any{
		"id":   fmt.Sprintf("evt_%d", time.Now().UnixNano()),
		"type": evType,
		"data": map[string]any{"object": obj},
	})
	return e.mgr.ApplyWebhook(context.Background(), "stripe", &webhook.InboundEvent{EventType: evType, Payload: body})
}

func (e *bookkeepingEnv) mustHook(evType string, obj map[string]any) {
	e.t.Helper()
	if err := e.hook(evType, obj); err != nil {
		e.t.Fatalf("hook %s: %v", evType, err)
	}
}

func (e *bookkeepingEnv) refundObj(id string, amt int64, status, metaKey string) map[string]any {
	o := bkRefundObj(id, amt, status, e.piID)
	if metaKey != "" {
		o["metadata"] = map[string]string{"tjo_idempotency_key": "refund:" + e.intent.ID + ":" + metaKey}
	}
	return o
}

func (e *bookkeepingEnv) refunded() int64 {
	e.t.Helper()
	in, err := e.mgr.GetIntent(context.Background(), e.intent.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return in.RefundedAmount.Amount
}

func bkAmt(n int64) *money.Money { m := money.New(n, "SEK"); return &m }

func forAllEngines(t *testing.T, fn func(t *testing.T, eng testEngine)) {
	for _, eng := range testEngines(t) {
		t.Run(eng.name, func(t *testing.T) { fn(t, eng) })
	}
}

// Regression N1: a stale charge.refunded delivered after refund.failed must
// never resurrect refunded_amount or block legitimate subsequent refunds.
func TestBookkeeping_StaleChargeRefundedAfterFailure(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		e := newBookkeepingEnv(t, eng, nil, func(e *bookkeepingEnv) {
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				bkWriteJSON(w, 200, bkRefundObj(fmt.Sprintf("re_%d", n), 1000, "pending", e.piID))
			}
		})
		ctx := context.Background()
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{IdempotencyKey: "k1"}); err != nil {
			t.Fatal(err)
		}
		e.mustHook("refund.failed", e.refundObj("re_1", 1000, "failed", "k1"))
		if got := e.refunded(); got != 0 {
			t.Fatalf("after failure RefundedAmount = %d, want 0", got)
		}
		e.mustHook("charge.refunded", map[string]any{"payment_intent": e.piID, "amount_refunded": 1000, "currency": "sek"})
		if got := e.refunded(); got != 0 {
			t.Fatalf("stale charge.refunded: RefundedAmount = %d, want 0", got)
		}
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(1000), IdempotencyKey: "k2"}); err != nil {
			t.Fatalf("legit re-refund refused: %v", err)
		}
	})
}

// Regression N2: a Stripe dashboard refund without metadata must never adopt
// an orphan pending refund row created by Tjo.
func TestBookkeeping_DashboardRefundDoesNotAdoptStripeOrphan(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		e := newBookkeepingEnv(t, eng, nil, func(e *bookkeepingEnv) {
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				bkWriteJSON(w, 504, map[string]any{"error": map[string]any{"message": "timeout"}})
			}
			e.onGet = func(w http.ResponseWriter, r *http.Request) {
				bkWriteJSON(w, 200, map[string]any{
					"id": e.piID, "status": "succeeded", "amount": 1000, "amount_received": 1000, "currency": "sek",
					"latest_charge": map[string]any{
						"payment_intent": e.piID, "currency": "sek", "amount_refunded": 300,
						"refunds": map[string]any{"data": []any{bkRefundObj("re_dash", 300, "succeeded", e.piID)}},
					},
				})
			}
		})
		ctx := context.Background()
		_, _ = e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(300), IdempotencyKey: "k1"})
		e.mustHook("refund.created", e.refundObj("re_dash", 300, "succeeded", ""))
		r, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(300), IdempotencyKey: "k1"})
		if err == nil && r.ProviderRefundID == "re_dash" {
			t.Fatalf("tjo refund k1 wrongly adopted dashboard refund re_dash")
		}
		if got := e.refunded(); got != 600 {
			t.Fatalf("RefundedAmount = %d, want 600 (300 dashboard + 300 pending k1)", got)
		}
	})
}

// Regression N3: refund success path must not overwrite a refund.failed status
// applied by a webhook while the provider POST was in flight.
func TestBookkeeping_SuccessPathDoesNotOverwriteFailedWebhook(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		in := make(chan struct{})
		rel := make(chan struct{})
		e := newBookkeepingEnv(t, eng, nil, func(e *bookkeepingEnv) {
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				close(in)
				<-rel
				bkWriteJSON(w, 200, bkRefundObj("re_1", 1000, "pending", e.piID))
			}
		})
		done := make(chan error, 1)
		go func() {
			_, err := e.mgr.Refund(context.Background(), e.intent.ID, payments.RefundRequest{IdempotencyKey: "k1"})
			done <- err
		}()
		<-in
		e.mustHook("refund.failed", e.refundObj("re_1", 1000, "failed", "k1"))
		close(rel)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		rs, _ := e.mgr.ListRefunds(context.Background(), e.intent.ID)
		if got := e.refunded(); got != 0 || rs[0].Status != payments.RefundStatusFailed {
			t.Fatalf("RefundedAmount = %d, row status = %s; want 0 / failed", got, rs[0].Status)
		}
	})
}

// Regression N4: concurrent failure webhooks for the same refund must never
// double-reverse an untracked dashboard refund total.
func TestBookkeeping_ConcurrentFailureWebhooksNeverDoubleReverse(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		if eng.dialect == jobs.DialectSQLite {
			t.Skip("needs row locks")
		}
		e := newBookkeepingEnv(t, eng, nil, func(e *bookkeepingEnv) {
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				bkWriteJSON(w, 200, bkRefundObj("re_A", 400, "succeeded", e.piID))
			}
		})
		ctx := context.Background()
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(400), IdempotencyKey: "kA"}); err != nil {
			t.Fatal(err)
		}
		e.mustHook("charge.refunded", map[string]any{"payment_intent": e.piID, "amount_refunded": 1000, "currency": "sek"})
		if got := e.refunded(); got != 1000 {
			t.Fatalf("setup RefundedAmount = %d, want 1000", got)
		}

		q := "UPDATE tjo_payment_refunds SET reason = reason WHERE idempotency_key = ?"
		if eng.dialect == jobs.DialectPostgres {
			q = "UPDATE tjo_payment_refunds SET reason = reason WHERE idempotency_key = $1"
		}
		hold, err := e.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := hold.ExecContext(ctx, q, "kA"); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for _, ev := range []string{"refund.failed", "refund.updated"} {
			wg.Add(1)
			go func(ev string) {
				defer wg.Done()
				if err := e.hook(ev, e.refundObj("re_A", 400, "failed", "kA")); err != nil {
					t.Errorf("%s: %v", ev, err)
				}
			}(ev)
		}
		time.Sleep(250 * time.Millisecond)
		_ = hold.Rollback()
		wg.Wait()
		if got := e.refunded(); got != 600 {
			t.Fatalf("RefundedAmount = %d, want 600", got)
		}
	})
}

// Regression N5: locking the parent intent row prevents recompute from losing
// a concurrent Refund reservation under PostgreSQL READ COMMITTED.
func TestBookkeeping_RecomputeDoesNotLoseConcurrentReservation(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		if eng.dialect == jobs.DialectSQLite {
			t.Skip("needs row locks")
		}
		e := newBookkeepingEnv(t, eng, nil, nil)
		ctx := context.Background()
		ph := func(s string) string {
			if eng.dialect != jobs.DialectPostgres {
				return s
			}
			n := 0
			var out []rune
			for _, r := range s {
				if r == '?' {
					n++
					out = append(out, []rune(fmt.Sprintf("$%d", n))...)
					continue
				}
				out = append(out, r)
			}
			return string(out)
		}

		tx, err := e.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		if _, err := tx.ExecContext(ctx, ph(`UPDATE tjo_payment_intents SET refunded_amount = refunded_amount + ?, updated_at = ? WHERE id = ? AND status = ? AND refunded_amount + ? <= captured_amount`),
			400, now, e.intent.ID, "succeeded", 400); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, ph(`INSERT INTO tjo_payment_refunds (id, intent_id, provider, provider_refund_id, idempotency_key, amount, currency, reason, status, failure_message, created_at, updated_at) VALUES (?, ?, ?, NULL, ?, ?, ?, ?, ?, '', ?, ?)`),
			"re_local_n5", e.intent.ID, "stripe", "kR", 400, "SEK", "", "pending", now, now); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- e.hook("refund.created", e.refundObj("re_dash_n5", 100, "succeeded", "")) }()
		time.Sleep(250 * time.Millisecond)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if got := e.refunded(); got != 500 {
			t.Fatalf("RefundedAmount = %d, want 500 (400 reserved + 100 dashboard)", got)
		}
	})
}

// Regression N6: Confirm without a caller IdempotencyKey uses a distinct key
// per attempt so retrying with a different card is never rejected by Stripe.
func TestBookkeeping_ConfirmUsesFreshKeyWithoutCallerKey(t *testing.T) {
	e := newBookkeepingEnv(t, testEngines(t)[0], nil, func(e *bookkeepingEnv) {
		e.initial = "requires_payment_method"
		e.onConfirm = func(w http.ResponseWriter, r *http.Request, n int) {
			bkWriteJSON(w, 402, map[string]any{"error": map[string]any{"type": "card_error", "code": "card_declined", "message": "declined"}})
		}
	})
	ctx := context.Background()
	_, _ = e.mgr.Confirm(ctx, e.intent.ID, payments.ConfirmRequest{MethodID: "pm_declined"})
	_, _ = e.mgr.Confirm(ctx, e.intent.ID, payments.ConfirmRequest{MethodID: "pm_good"})
	if len(e.confKeys) != 2 || e.confKeys[0] == e.confKeys[1] {
		t.Fatalf("confirm attempts reused Idempotency-Key: %v", e.confKeys)
	}
}

// Regression N7: if pre-retry Reconcile fails, Refund returns the error
// instead of blindly POSTing a potentially duplicate refund.
func TestBookkeeping_FailedReconcileStopsRetryPost(t *testing.T) {
	e := newBookkeepingEnv(t, testEngines(t)[0], nil, func(e *bookkeepingEnv) {
		e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
			if n == 1 {
				bkWriteJSON(w, 504, map[string]any{"error": map[string]any{"message": "timeout"}})
				return
			}
			bkWriteJSON(w, 200, bkRefundObj("re_dup", 500, "succeeded", e.piID))
		}
		e.onGet = func(w http.ResponseWriter, r *http.Request) {
			bkWriteJSON(w, 504, map[string]any{"error": map[string]any{"message": "timeout"}})
		}
	})
	ctx := context.Background()
	_, _ = e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(500), IdempotencyKey: "k1"})
	_, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(500), IdempotencyKey: "k1"})
	if err == nil {
		t.Fatal("expected error when Reconcile fails before retry")
	}
	if e.posts.Load() != 1 {
		t.Fatalf("POST /v1/refunds = %d, want 1", e.posts.Load())
	}
}

// Regression N8: untracked dashboard refunds from charge.refunded add to local
// refund rows instead of max(rows, reported) undercounting.
func TestBookkeeping_UntrackedDashboardRefundAddsToLocalRefund(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		e := newBookkeepingEnv(t, eng, nil, func(e *bookkeepingEnv) {
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				bkWriteJSON(w, 200, bkRefundObj(fmt.Sprintf("re_%d", n), 500, "succeeded", e.piID))
			}
		})
		ctx := context.Background()
		e.mustHook("charge.refunded", map[string]any{"payment_intent": e.piID, "amount_refunded": 500, "currency": "sek"})
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(500), IdempotencyKey: "k1"}); err != nil {
			t.Fatal(err)
		}
		if got := e.refunded(); got != 1000 {
			t.Fatalf("RefundedAmount = %d, want 1000", got)
		}
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(500), IdempotencyKey: "k2"}); !errors.Is(err, payments.ErrRefundExceedsCaptured) {
			t.Fatalf("third 500 on 1000 captured: err=%v, want ErrRefundExceedsCaptured", err)
		}
	})
}

type cancelAfterPostTransport struct {
	rt     http.RoundTripper
	cancel func()
}
type cancelCloseReader struct {
	io.ReadCloser
	fn func()
}

func (c cancelCloseReader) Close() error { err := c.ReadCloser.Close(); c.fn(); return err }
func (c cancelAfterPostTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := c.rt.RoundTrip(r)
	if err == nil && r.Method == http.MethodPost && r.URL.Path == "/v1/refunds" {
		res.Body = cancelCloseReader{ReadCloser: res.Body, fn: c.cancel}
	}
	return res, err
}

// Regression N9: if the caller's context is canceled immediately after Stripe
// executes the refund, bookkeeping runs with context.WithoutCancel so the
// refund succeeds cleanly and returns the refund (and its key).
func TestBookkeeping_CtxCanceledAfterProviderSuccessStillCommits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cl := &http.Client{Transport: cancelAfterPostTransport{http.DefaultTransport, cancel}}
	e := newBookkeepingEnv(t, testEngines(t)[0], cl, func(e *bookkeepingEnv) {
		e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
			bkWriteJSON(w, 200, bkRefundObj(fmt.Sprintf("re_%d", n), 300, "succeeded", e.piID))
		}
	})
	ref, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(300)})
	if err != nil || ref == nil || ref.ProviderRefundID != "re_1" || ref.Status != payments.RefundStatusSucceeded {
		t.Fatalf("Refund after ctx cancel = (%+v, %v), want succeeded re_1", ref, err)
	}
	if got := e.refunded(); got != 300 {
		t.Fatalf("RefundedAmount = %d, want 300", got)
	}
}

// Regression: dedicated tests for the release guard (status='pending') and the
// success-path recompute call, plus httpclient 503->409 retry and FakeDriver idempotency.
func TestBookkeeping_ReleaseGuardSuccessRecomputeAndFakeIdempotency(t *testing.T) {
	// 1. Release guard: if a webhook already marked the refund succeeded while
	// the initial POST was returning a permanent error, releaseFailedRefund must
	// not downgrade status='succeeded' to 'failed' or release refunded_amount.
	{
		in := make(chan struct{})
		rel := make(chan struct{})
		e := newBookkeepingEnv(t, testEngines(t)[0], nil, func(e *bookkeepingEnv) {
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				close(in)
				<-rel
				bkWriteJSON(w, 400, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "already refunded"}})
			}
		})
		done := make(chan error, 1)
		go func() {
			_, err := e.mgr.Refund(context.Background(), e.intent.ID, payments.RefundRequest{Amount: bkAmt(600), IdempotencyKey: "k-relguard"})
			done <- err
		}()
		<-in
		e.mustHook("refund.created", e.refundObj("re_rg", 600, "succeeded", "k-relguard"))
		close(rel)
		<-done
		rs, _ := e.mgr.ListRefunds(context.Background(), e.intent.ID)
		if got := e.refunded(); got != 600 || len(rs) != 1 || rs[0].Status != payments.RefundStatusSucceeded {
			t.Fatalf("release guard failed: RefundedAmount=%d, refunds=%+v, want 600/succeeded", got, rs)
		}
	}

	// 2. Success-path recompute: if refunded_amount drifted before commit, the
	// success path's recomputeRefundedTx restores refunded_amount from rows.
	{
		in := make(chan struct{})
		rel := make(chan struct{})
		e := newBookkeepingEnv(t, testEngines(t)[0], nil, func(e *bookkeepingEnv) {
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				close(in)
				<-rel
				bkWriteJSON(w, 200, bkRefundObj("re_recomp", 600, "succeeded", e.piID))
			}
		})
		done := make(chan error, 1)
		go func() {
			_, err := e.mgr.Refund(context.Background(), e.intent.ID, payments.RefundRequest{Amount: bkAmt(600), IdempotencyKey: "k-recomp"})
			done <- err
		}()
		<-in
		if _, err := e.db.ExecContext(context.Background(), `UPDATE tjo_payment_intents SET refunded_amount = 0 WHERE id = ?`, e.intent.ID); err != nil {
			t.Fatal(err)
		}
		close(rel)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if got := e.refunded(); got != 600 {
			t.Fatalf("success-path recompute failed: RefundedAmount = %d, want 600", got)
		}
	}

	// 3. Single-click httpclient 503 -> 409 retry stays pending (ambiguous).
	{
		cl := httpclient.New(httpclient.WithBackoff(time.Millisecond, 2*time.Millisecond))
		e := newBookkeepingEnv(t, testEngines(t)[0], cl, func(e *bookkeepingEnv) {
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				if n == 1 {
					bkWriteJSON(w, 503, map[string]any{"error": map[string]any{"message": "lb"}})
					return
				}
				bkWriteJSON(w, 409, map[string]any{"error": map[string]any{"type": "idempotency_error", "code": "idempotency_key_in_use", "message": "in progress"}})
			}
		})
		ref, err := e.mgr.Refund(context.Background(), e.intent.ID, payments.RefundRequest{Amount: bkAmt(600), IdempotencyKey: "k-hc"})
		if err == nil || ref == nil || ref.Status != payments.RefundStatusPending {
			t.Fatalf("503->409 retry = (%+v, %v), want pending + error", ref, err)
		}
	}

	// 4. FakeDriver.Refund honors idempotencyKey without double-refunding.
	{
		fake := payments.NewFakeDriver(payments.WithFakeAutoSucceed(true))
		pi, err := fake.CreateIntent(context.Background(), payments.CreateIntentRequest{Amount: money.New(1000, "SEK")}, "")
		if err != nil {
			t.Fatal(err)
		}
		r1, err := fake.Refund(context.Background(), pi.ProviderID, money.New(400, "SEK"), "", "same-key")
		if err != nil {
			t.Fatal(err)
		}
		r2, err := fake.Refund(context.Background(), pi.ProviderID, money.New(400, "SEK"), "", "same-key")
		if err != nil {
			t.Fatal(err)
		}
		if r1.ProviderRefundID != r2.ProviderRefundID {
			t.Fatalf("FakeDriver.Refund ignored idempotencyKey: %q vs %q", r1.ProviderRefundID, r2.ProviderRefundID)
		}
		fetched, err := fake.FetchIntent(context.Background(), pi.ProviderID)
		if err != nil || fetched.RefundedAmount == nil || *fetched.RefundedAmount != 400 {
			t.Fatalf("FakeDriver refunded = %+v, want 400", fetched.RefundedAmount)
		}
	}
}

// Regression (#230): our full refund of 1000 times out before reaching Stripe
// (staying pending with provider_refund_id NULL). The operator refunds 1000 in
// the Stripe dashboard (no Tjo metadata). On same-key retry, Reconcile succeeds
// and records the dashboard refund without adopting our row, and the retry POST
// returns permanent 400 (already fully refunded). Manager must release our
// orphan reservation so refunded_amount equals 1000 (not 2000) and our row is
// marked failed instead of staying pending forever.
func TestBookkeeping_RetryPermanent4xxAfterReconcileReleasesReservation(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		var dashRefunded atomic.Bool
		e := newBookkeepingEnv(t, eng, nil, func(e *bookkeepingEnv) {
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				if n == 1 {
					// First attempt times out before reaching Stripe.
					bkWriteJSON(w, 504, map[string]any{"error": map[string]any{"message": "timeout"}})
					return
				}
				// Retry POST sees the charge is already fully refunded via dashboard.
				bkWriteJSON(w, 400, map[string]any{"error": map[string]any{
					"type":    "invalid_request_error",
					"code":    "charge_already_refunded",
					"message": "Charge has already been refunded.",
				}})
			}
			e.onGet = func(w http.ResponseWriter, r *http.Request) {
				var refunds []any
				var amtRef int64
				if dashRefunded.Load() {
					amtRef = 1000
					refunds = []any{bkRefundObj("re_dash_230", 1000, "succeeded", e.piID)}
				}
				bkWriteJSON(w, 200, map[string]any{
					"id": e.piID, "status": "succeeded", "amount": 1000, "amount_received": 1000, "currency": "sek",
					"latest_charge": map[string]any{
						"payment_intent": e.piID, "currency": "sek", "amount_refunded": amtRef,
						"refunds": map[string]any{"data": refunds},
					},
				})
			}
		})
		ctx := context.Background()

		// 1. Initial full refund times out -> row stays pending, 1000 reserved.
		r1, err1 := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(1000), IdempotencyKey: "k-230"})
		if err1 == nil || r1 == nil || r1.Status != payments.RefundStatusPending {
			t.Fatalf("first Refund = (%+v, %v), want pending + error", r1, err1)
		}

		// 2. Operator refunds 1000 in the Stripe dashboard (no Tjo metadata).
		dashRefunded.Store(true)

		// 3. Same-key retry: Reconcile succeeds (records re_dash_230, does not
		// adopt k-230), retry POST gets permanent 400 -> reservation MUST be released.
		r2, err2 := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(1000), IdempotencyKey: "k-230"})
		if err2 == nil {
			t.Fatalf("retry Refund succeeded unexpectedly: %+v", r2)
		}

		if got := e.refunded(); got != 1000 {
			t.Fatalf("RefundedAmount = %d, want 1000 (not 2000 from leaked pending reservation)", got)
		}
		rs, err := e.mgr.ListRefunds(ctx, e.intent.ID)
		if err != nil {
			t.Fatal(err)
		}
		var sawLocalFailed, sawDashSucceeded bool
		for _, r := range rs {
			if r.IdempotencyKey == "k-230" {
				if r.Status != payments.RefundStatusFailed {
					t.Fatalf("local refund k-230 status = %s, want failed", r.Status)
				}
				sawLocalFailed = true
			}
			if r.ProviderRefundID == "re_dash_230" && r.Status == payments.RefundStatusSucceeded {
				sawDashSucceeded = true
			}
		}
		if !sawLocalFailed || !sawDashSucceeded {
			t.Fatalf("refund rows = %+v; want failed k-230 and succeeded re_dash_230", rs)
		}
	})
}

// Regression (#230 review): when FetchIntent reports only a total (no
// per-refund list, e.g. Stripe without expanded refunds.data / Klarna / Fake),
// pre-retry Reconcile counts our pending row as tracked and records 0 untracked.
// After the retry POST fails with permanent 4xx and our pending row is
// released, a best-effort post-release Reconcile must recompute the untracked
// total so RefundedAmount stays 1000 (not 0) and a fresh 1000 refund is refused.
func TestBookkeeping_RetryReleaseReconcilesTotalOnlyOutOfBandRefund(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		var dashRefunded atomic.Bool
		e := newBookkeepingEnv(t, eng, nil, func(e *bookkeepingEnv) {
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				if n == 1 {
					bkWriteJSON(w, 504, map[string]any{"error": map[string]any{"message": "timeout"}})
					return
				}
				bkWriteJSON(w, 400, map[string]any{"error": map[string]any{
					"type":    "invalid_request_error",
					"code":    "charge_already_refunded",
					"message": "Charge has already been refunded.",
				}})
			}
			e.onGet = func(w http.ResponseWriter, r *http.Request) {
				var amtRef int64
				if dashRefunded.Load() {
					amtRef = 1000
				}
				// Total-only FetchIntent response (no refunds.data array).
				bkWriteJSON(w, 200, map[string]any{
					"id": e.piID, "status": "succeeded", "amount": 1000, "amount_received": 1000, "currency": "sek",
					"latest_charge": map[string]any{
						"payment_intent": e.piID, "currency": "sek", "amount_refunded": amtRef,
					},
				})
			}
		})
		ctx := context.Background()

		r1, err1 := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(1000), IdempotencyKey: "k-230-tot"})
		if err1 == nil || r1 == nil || r1.Status != payments.RefundStatusPending {
			t.Fatalf("first Refund = (%+v, %v), want pending + error", r1, err1)
		}

		dashRefunded.Store(true)
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(1000), IdempotencyKey: "k-230-tot"}); err == nil {
			t.Fatal("retry Refund succeeded unexpectedly")
		}

		if got := e.refunded(); got != 1000 {
			t.Fatalf("RefundedAmount = %d, want 1000 after releasing pending row with total-only Reconcile", got)
		}
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(1000), IdempotencyKey: "k-230-fresh"}); !errors.Is(err, payments.ErrRefundExceedsCaptured) {
			t.Fatalf("fresh 1000 refund after total-only release: err=%v, want ErrRefundExceedsCaptured", err)
		}
	})
}

// Regression (#230 review): releaseFailedRefund must guard on
// provider_refund_id IS NULL so a concurrent webhook attaching a real
// provider_refund_id (while status is still pending) is never overwritten to
// failed when the in-flight retry POST returns 4xx.
func TestBookkeeping_ReleaseFailedRefundCASPreservesAttachedProviderID(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		var envRef *bookkeepingEnv
		e := newBookkeepingEnv(t, eng, nil, func(e *bookkeepingEnv) {
			envRef = e
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				if n == 1 {
					bkWriteJSON(w, 504, map[string]any{"error": map[string]any{"message": "timeout"}})
					return
				}
				// Concurrent pending webhook attaches provider_refund_id before the 400 returns.
				envRef.mustHook("refund.created", envRef.refundObj("re_live_cas", 1000, "pending", "k-230-cas"))
				bkWriteJSON(w, 400, map[string]any{"error": map[string]any{
					"type":    "invalid_request_error",
					"code":    "charge_already_refunded",
					"message": "Charge has already been refunded.",
				}})
			}
			e.onGet = func(w http.ResponseWriter, r *http.Request) {
				bkWriteJSON(w, 200, map[string]any{
					"id": e.piID, "status": "succeeded", "amount": 1000, "amount_received": 1000, "currency": "sek",
					"latest_charge": map[string]any{
						"payment_intent": e.piID, "currency": "sek", "amount_refunded": 0,
						"refunds": map[string]any{"data": []any{}},
					},
				})
			}
		})
		ctx := context.Background()

		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(1000), IdempotencyKey: "k-230-cas"}); err == nil {
			t.Fatal("first Refund succeeded unexpectedly")
		}
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(1000), IdempotencyKey: "k-230-cas"}); err == nil {
			t.Fatal("retry Refund succeeded unexpectedly")
		}

		if got := e.refunded(); got != 1000 {
			t.Fatalf("RefundedAmount = %d, want 1000 (attached pending refund must not be overwritten to failed)", got)
		}
		rs, err := e.mgr.ListRefunds(ctx, e.intent.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(rs) != 1 || rs[0].Status != payments.RefundStatusPending || rs[0].ProviderRefundID != "re_live_cas" {
			t.Fatalf("refund row = %+v, want pending with provider_refund_id=re_live_cas", rs)
		}
	})
}

// Regression (#231): our 400 refund succeeds, then fails (lowering Stripe's
// charge.amount_refunded). A 600 dashboard refund follows and delivers a
// total-only charge.refunded(600) (Stripe removed charge.refunds from the
// charge object in API version 2022-11-15). Because this intent has a failed
// provider refund, Manager must disambiguate via FetchIntent's per-refund list
// so RefundedAmount becomes 600 (not 200) and a subsequent 500 refund fails
// closed locally, while a stale total-only charge.refunded still never
// resurrects a failed refund (N1).
func TestBookkeeping_TotalOnlyChargeRefundedAfterFailedRefund(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		var hasDash atomic.Bool
		e := newBookkeepingEnv(t, eng, nil, func(e *bookkeepingEnv) {
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				bkWriteJSON(w, 200, bkRefundObj(fmt.Sprintf("re_%d", n), 400, "succeeded", e.piID))
			}
			e.onGet = func(w http.ResponseWriter, r *http.Request) {
				refunds := []any{e.refundObj("re_1", 400, "failed", "k1")}
				var amtRef int64
				if hasDash.Load() {
					amtRef = 600
					refunds = append(refunds, bkRefundObj("re_dash_231", 600, "succeeded", e.piID))
				}
				bkWriteJSON(w, 200, map[string]any{
					"id": e.piID, "status": "succeeded", "amount": 1000, "amount_received": 1000, "currency": "sek",
					"latest_charge": map[string]any{
						"payment_intent": e.piID, "currency": "sek", "amount_refunded": amtRef,
						"refunds": map[string]any{"data": refunds},
					},
				})
			}
		})
		ctx := context.Background()

		// 1. Our 400 refund succeeds, then fails.
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(400), IdempotencyKey: "k1"}); err != nil {
			t.Fatal(err)
		}
		e.mustHook("refund.failed", e.refundObj("re_1", 400, "failed", "k1"))
		if got := e.refunded(); got != 0 {
			t.Fatalf("after refund.failed RefundedAmount = %d, want 0", got)
		}

		// 2. Stale total-only charge.refunded(400) before any dashboard refund
		// must NOT resurrect the failed refund (N1 invariant).
		e.mustHook("charge.refunded", map[string]any{"payment_intent": e.piID, "amount_refunded": 400, "currency": "sek"})
		if got := e.refunded(); got != 0 {
			t.Fatalf("stale charge.refunded after failure: RefundedAmount = %d, want 0", got)
		}

		// 3. Dashboard refund of 600 happens and delivers total-only charge.refunded(600).
		hasDash.Store(true)
		e.mustHook("charge.refunded", map[string]any{"payment_intent": e.piID, "amount_refunded": 600, "currency": "sek"})
		if got := e.refunded(); got != 600 {
			t.Fatalf("fresh total-only charge.refunded(600) after failed 400 refund: RefundedAmount = %d, want 600", got)
		}

		// 4. Local over-refund guard must reject 500 (only 400 remains) and allow 400.
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(500), IdempotencyKey: "k-over"}); !errors.Is(err, payments.ErrRefundExceedsCaptured) {
			t.Fatalf("500 refund with 600 already refunded: err=%v, want ErrRefundExceedsCaptured", err)
		}
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(400), IdempotencyKey: "k-rem"}); err != nil {
			t.Fatalf("remaining 400 refund failed: %v", err)
		}
		if got := e.refunded(); got != 1000 {
			t.Fatalf("final RefundedAmount = %d, want 1000", got)
		}
	})
}

// Regression (#231 reverse delivery order): total-only charge.refunded arrives
// BEFORE refund.failed for our 400 refund. Covers both dash=600 (where the
// earlier total-only webhook populated reported_refunded_amount=200) and
// dash=300 (where the earlier total-only webhook was absorbed by trackedSum=400
// so reported_refunded_amount stayed 0).
func TestBookkeeping_OutOfOrderFailureAfterTotalOnlyChargeRefunded(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dashAmt int64
		overAmt int64
	}{
		{name: "dash_exceeds_failed_refund", dashAmt: 600, overAmt: 500},
		{name: "dash_below_failed_refund", dashAmt: 300, overAmt: 800},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forAllEngines(t, func(t *testing.T, eng testEngine) {
				e := newBookkeepingEnv(t, eng, nil, func(e *bookkeepingEnv) {
					e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
						bkWriteJSON(w, 200, bkRefundObj(fmt.Sprintf("re_%d", n), 400, "succeeded", e.piID))
					}
					e.onGet = func(w http.ResponseWriter, r *http.Request) {
						bkWriteJSON(w, 200, map[string]any{
							"id": e.piID, "status": "succeeded", "amount": 1000, "amount_received": 1000, "currency": "sek",
							"latest_charge": map[string]any{
								"payment_intent": e.piID, "currency": "sek", "amount_refunded": tc.dashAmt,
								"refunds": map[string]any{"data": []any{
									e.refundObj("re_1", 400, "failed", "k1"),
									bkRefundObj("re_dash_rev", tc.dashAmt, "succeeded", e.piID),
								}},
							},
						})
					}
				})
				ctx := context.Background()

				if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(400), IdempotencyKey: "k1"}); err != nil {
					t.Fatal(err)
				}
				// Reverse order: total-only charge.refunded arrives while re_1 is still succeeded locally.
				e.mustHook("charge.refunded", map[string]any{"payment_intent": e.piID, "amount_refunded": tc.dashAmt, "currency": "sek"})
				e.mustHook("charge.refund.updated", e.refundObj("re_1", 400, "failed", "k1"))

				if got := e.refunded(); got != tc.dashAmt {
					t.Fatalf("RefundedAmount = %d, want %d", got, tc.dashAmt)
				}
				if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(tc.overAmt), IdempotencyKey: "k-over"}); !errors.Is(err, payments.ErrRefundExceedsCaptured) {
					t.Fatalf("%d refund with %d already refunded: err=%v, want ErrRefundExceedsCaptured", tc.overAmt, tc.dashAmt, err)
				}
			})
		})
	}
}

// Regression (#231 FetchIntent error handling): transient FetchIntent errors
// (503) return an error so webhook.Inbound retries, while permanent errors
// (404 / restricted key 403) fall back to the local path instead of dropping
// the webhook after max retries.
func TestBookkeeping_FetchIntentErrorHandling(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		var getCode atomic.Int32
		e := newBookkeepingEnv(t, eng, nil, func(e *bookkeepingEnv) {
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				bkWriteJSON(w, 200, bkRefundObj(fmt.Sprintf("re_%d", n), 400, "succeeded", e.piID))
			}
			e.onGet = func(w http.ResponseWriter, r *http.Request) {
				code := int(getCode.Load())
				if code != 0 {
					bkWriteJSON(w, code, map[string]any{"error": map[string]any{"type": "api_error", "code": "resource_missing", "message": "stub"}})
					return
				}
				bkWriteJSON(w, 200, map[string]any{
					"id": e.piID, "status": "succeeded", "amount": 1000, "amount_received": 1000, "currency": "sek",
					"latest_charge": map[string]any{
						"payment_intent": e.piID, "currency": "sek", "amount_refunded": 600,
						"refunds": map[string]any{"data": []any{
							e.refundObj("re_1", 400, "failed", "k1"),
							bkRefundObj("re_dash_err", 600, "succeeded", e.piID),
						}},
					},
				})
			}
		})
		ctx := context.Background()

		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(400), IdempotencyKey: "k1"}); err != nil {
			t.Fatal(err)
		}
		getCode.Store(404)
		// Permanent 404 on FetchIntent during refund.failed must not drop the failure webhook.
		e.mustHook("refund.failed", e.refundObj("re_1", 400, "failed", "k1"))
		if got := e.refunded(); got != 0 {
			t.Fatalf("after refund.failed with 404 FetchIntent: RefundedAmount = %d, want 0", got)
		}

		// Transient 503 on FetchIntent during total-only charge.refunded must return error for retry.
		getCode.Store(503)
		ev := map[string]any{"payment_intent": e.piID, "amount_refunded": 600, "currency": "sek"}
		if err := e.hook("charge.refunded", ev); err == nil {
			t.Fatal("503 FetchIntent acked webhook instead of returning retryable error")
		}
		if got := e.refunded(); got != 0 {
			t.Fatalf("after 503 FetchIntent: RefundedAmount = %d, want 0", got)
		}

		// Permanent 403/404 falls back to the conservative total path (600 - 400 = 200)
		// instead of failing all retry attempts and dropping the event.
		getCode.Store(403)
		e.mustHook("charge.refunded", ev)
		if got := e.refunded(); got != 200 {
			t.Fatalf("after 403 permanent FetchIntent fallback: RefundedAmount = %d, want 200", got)
		}

		// Once read access / API recovers, a subsequent delivery disambiguates to 600.
		getCode.Store(0)
		e.mustHook("charge.refunded", ev)
		if got := e.refunded(); got != 600 {
			t.Fatalf("after FetchIntent recovery: RefundedAmount = %d, want 600", got)
		}
	})
}

// Regression (#231 R9): a dashboard refund first counted in
// reported_refunded_amount via a total-only charge.refunded(300) and later
// seen as failed via charge.refund.updated(failed) must still drain its 300
// out of reported_refunded_amount so RefundedAmount returns to 0 and a
// legitimate full 1000 refund is allowed.
func TestBookkeeping_DashboardRefundCountedInBucketThenFailsDrainsBucket(t *testing.T) {
	for _, code := range []int{0, 404} {
		t.Run(fmt.Sprintf("get_%d", code), func(t *testing.T) {
			forAllEngines(t, func(t *testing.T, eng testEngine) {
				var getCode atomic.Int32
				getCode.Store(int32(code))
				e := newBookkeepingEnv(t, eng, nil, func(e *bookkeepingEnv) {
					e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
						bkWriteJSON(w, 200, bkRefundObj(fmt.Sprintf("re_%d", n), 1000, "succeeded", e.piID))
					}
					e.onGet = func(w http.ResponseWriter, r *http.Request) {
						if c := int(getCode.Load()); c != 0 {
							bkWriteJSON(w, c, map[string]any{"error": map[string]any{"type": "api_error", "code": "resource_missing", "message": "stub"}})
							return
						}
						bkWriteJSON(w, 200, map[string]any{
							"id": e.piID, "status": "succeeded", "amount": 1000, "amount_received": 1000, "currency": "sek",
							"latest_charge": map[string]any{
								"payment_intent": e.piID, "currency": "sek", "amount_refunded": 0,
								"refunds": map[string]any{"data": []any{bkRefundObj("re_D", 300, "failed", e.piID)}},
							},
						})
					}
				})
				ctx := context.Background()

				e.mustHook("charge.refunded", map[string]any{"payment_intent": e.piID, "amount_refunded": 300, "currency": "sek"})
				if got := e.refunded(); got != 300 {
					t.Fatalf("after dashboard total-only: RefundedAmount = %d, want 300", got)
				}
				e.mustHook("charge.refund.updated", bkRefundObj("re_D", 300, "failed", e.piID))
				if got := e.refunded(); got != 0 {
					t.Fatalf("RefundedAmount = %d, want 0 after dashboard refund failed", got)
				}
				if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(1000), IdempotencyKey: "k-full-r9"}); err != nil {
					t.Fatalf("legitimate full refund refused: %v", err)
				}
			})
		})
	}
}
