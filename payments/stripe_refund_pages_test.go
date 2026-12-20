package payments_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/payments"
)

// Issue #258: the refunds Stripe expands on a charge are one page, the ten
// newest, with has_more. FetchIntent read only that page, so Reconcile and the
// total-only webhook path missed every older refund.

// stripeRefundPager serves one PaymentIntent's refunds the way Stripe does:
// newest first, ten of them on GET /v1/payment_intents/{id} with
// latest_charge.refunds expanded, and pages of the requested limit on
// GET /v1/refunds?payment_intent=...&starting_after=....
type stripeRefundPager struct {
	mu      sync.Mutex
	piID    string
	refunds []map[string]any
	lists   []url.Values
}

// pagerCallLimit ends a runaway walk inside the mock, so a broken loop fails
// on the call count instead of eating the machine.
const pagerCallLimit = 1000

func (p *stripeRefundPager) set(refunds ...map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refunds = refunds
}

func (p *stripeRefundPager) listCalls() []url.Values {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]url.Values(nil), p.lists...)
}

func (p *stripeRefundPager) servePI(w http.ResponseWriter, _ *http.Request) {
	p.mu.Lock()
	refunds := append([]map[string]any(nil), p.refunds...)
	p.mu.Unlock()
	var total int64
	for _, r := range refunds {
		if st := r["status"]; st == "succeeded" || st == "pending" {
			total += r["amount"].(int64)
		}
	}
	first := refunds
	if len(first) > 10 {
		first = first[:10]
	}
	bkWriteJSON(w, 200, map[string]any{
		"id": p.piID, "status": "succeeded", "amount": 1000, "amount_received": 1000, "currency": "sek",
		"latest_charge": map[string]any{
			"payment_intent": p.piID, "currency": "sek", "amount_refunded": total,
			"refunds": map[string]any{"object": "list", "data": first, "has_more": len(refunds) > 10},
		},
	})
}

func (p *stripeRefundPager) serveList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p.mu.Lock()
	p.lists = append(p.lists, q)
	calls := len(p.lists)
	refunds := append([]map[string]any(nil), p.refunds...)
	p.mu.Unlock()
	if calls > pagerCallLimit {
		bkWriteJSON(w, 400, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "runaway refund walk"}})
		return
	}
	if q.Get("payment_intent") != p.piID {
		bkWriteJSON(w, 400, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "wrong payment_intent"}})
		return
	}
	limit, err := strconv.Atoi(q.Get("limit"))
	if err != nil || limit < 1 || limit > 100 {
		limit = 10
	}
	start := 0
	if sa := q.Get("starting_after"); sa != "" {
		start = -1
		for i, rf := range refunds {
			if rf["id"] == sa {
				start = i + 1
			}
		}
		if start < 0 {
			bkWriteJSON(w, 400, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "resource_missing", "message": "no such refund"}})
			return
		}
	}
	end := min(start+limit, len(refunds))
	bkWriteJSON(w, 200, map[string]any{
		"object": "list", "url": "/v1/refunds",
		"data": refunds[start:end], "has_more": end < len(refunds),
	})
}

func pagerRefund(id string, amt int64, status, pi string) map[string]any {
	return map[string]any{"id": id, "amount": amt, "currency": "sek", "status": status, "payment_intent": pi}
}

func dashboardRefunds(pi string, n int, amt int64) []map[string]any {
	out := make([]map[string]any, n)
	for i := range out {
		out[i] = pagerRefund(fmt.Sprintf("re_dash_%03d", i), amt, "succeeded", pi)
	}
	return out
}

// newPagerStripe returns a driver against a mock serving the PaymentIntent from
// p and the refund list from list.
func newPagerStripe(t *testing.T, p *stripeRefundPager, list http.HandlerFunc) *payments.StripeDriver {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/payment_intents/"+p.piID:
			p.servePI(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/refunds":
			list(w, r)
		default:
			bkWriteJSON(w, 404, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "not found"}})
		}
	}))
	t.Cleanup(srv.Close)
	d, err := payments.NewStripeDriver("sk_test_pages", payments.WithStripeBaseURL(srv.URL), payments.WithStripeHTTPClient(&http.Client{}))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestStripeFetchIntentReadsEveryRefundPage(t *testing.T) {
	p := &stripeRefundPager{piID: "pi_pages"}
	p.set(dashboardRefunds(p.piID, 225, 1)...)
	d := newPagerStripe(t, p, p.serveList)

	out, err := d.FetchIntent(context.Background(), p.piID)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Refunds) != 225 {
		t.Fatalf("FetchIntent reported %d refunds, Stripe has 225", len(out.Refunds))
	}
	for i, r := range out.Refunds {
		if want := fmt.Sprintf("re_dash_%03d", i); r.ProviderRefundID != want {
			t.Fatalf("refund %d = %s, want %s", i, r.ProviderRefundID, want)
		}
		if !r.MetadataTracked || r.Status != payments.RefundStatusSucceeded || r.Amount != 1 {
			t.Fatalf("refund %d mapped as %+v", i, r)
		}
	}
	calls := p.listCalls()
	wantAfter := []string{"", "re_dash_099", "re_dash_199"}
	if len(calls) != len(wantAfter) {
		t.Fatalf("list calls = %d, want %d: %v", len(calls), len(wantAfter), calls)
	}
	for i, q := range calls {
		if q.Get("payment_intent") != p.piID || q.Get("limit") != "100" || q.Get("starting_after") != wantAfter[i] {
			t.Errorf("list call %d = %v, want payment_intent=%s limit=100 starting_after=%q", i, q, p.piID, wantAfter[i])
		}
	}
}

// A list that has fewer than eleven refunds is complete on the charge, so it
// costs no extra request.
func TestStripeFetchIntentShortRefundListMakesNoListCall(t *testing.T) {
	p := &stripeRefundPager{piID: "pi_short"}
	p.set(dashboardRefunds(p.piID, 10, 1)...)
	d := newPagerStripe(t, p, p.serveList)
	out, err := d.FetchIntent(context.Background(), p.piID)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Refunds) != 10 || len(p.listCalls()) != 0 {
		t.Fatalf("refunds = %d, list calls = %d; want 10 and 0", len(out.Refunds), len(p.listCalls()))
	}
}

// A walk that cannot prove it reached the end is an error, never a complete
// list: a short list would let Reconcile conclude a refund is absent.
func TestStripeFetchIntentRefundWalkThatDoesNotEndIsAnError(t *testing.T) {
	page := func(prefix string, n int) []map[string]any {
		out := make([]map[string]any, n)
		for i := range out {
			out[i] = pagerRefund(fmt.Sprintf("%s_%03d", prefix, i), 1, "succeeded", "pi_loop")
		}
		return out
	}
	cases := map[string]func(n int, q url.Values) ([]map[string]any, bool){
		// Stripe ignores starting_after and serves the first page again.
		"page does not advance": func(int, url.Values) ([]map[string]any, bool) {
			return page("re_a", 100), true
		},
		"empty page with has_more": func(int, url.Values) ([]map[string]any, bool) {
			return nil, true
		},
		"pages cycle": func(n int, _ url.Values) ([]map[string]any, bool) {
			if n%2 == 1 {
				return page("re_a", 100), true
			}
			return page("re_b", 100), true
		},
		"never ends": func(n int, _ url.Values) ([]map[string]any, bool) {
			return page(fmt.Sprintf("re_p%04d", n), 100), true
		},
		"refund without id": func(int, url.Values) ([]map[string]any, bool) {
			return []map[string]any{pagerRefund("", 1, "succeeded", "pi_loop")}, true
		},
	}
	for name, serve := range cases {
		t.Run(name, func(t *testing.T) {
			p := &stripeRefundPager{piID: "pi_loop"}
			p.set(dashboardRefunds(p.piID, 11, 1)...)
			var (
				mu    sync.Mutex
				calls int
			)
			d := newPagerStripe(t, p, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				calls++
				n := calls
				mu.Unlock()
				if n > pagerCallLimit {
					bkWriteJSON(w, 400, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "runaway refund walk"}})
					return
				}
				data, more := serve(n, r.URL.Query())
				bkWriteJSON(w, 200, map[string]any{"object": "list", "data": data, "has_more": more})
			})
			out, err := d.FetchIntent(context.Background(), p.piID)
			mu.Lock()
			n := calls
			mu.Unlock()
			if err == nil {
				t.Fatalf("FetchIntent = %d refunds after %d list calls and no error, want an error", len(out.Refunds), n)
			}
			if n > 100 {
				t.Fatalf("walk made %d list calls before stopping, want a bounded walk", n)
			}
			var se *payments.StripeError
			if errors.As(err, &se) {
				t.Fatalf("err = %v, want an incomplete-list error rather than a Stripe API error", err)
			}
		})
	}
}

func newPagerEnv(t *testing.T, eng testEngine, p *stripeRefundPager, setup func(e *bookkeepingEnv)) *bookkeepingEnv {
	return newBookkeepingEnv(t, eng, nil, func(e *bookkeepingEnv) {
		p.piID = e.piID
		e.onGet = p.servePI
		e.onList = p.serveList
		if setup != nil {
			setup(e)
		}
	})
}

func TestStripeReconcileFindsRefundsPastTheFirstPage(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		p := &stripeRefundPager{}
		e := newPagerEnv(t, eng, p, nil)
		ctx := context.Background()
		p.set(dashboardRefunds(e.piID, 150, 5)...)

		if _, err := e.mgr.Reconcile(ctx, e.intent.ID); err != nil {
			t.Fatal(err)
		}
		if got := e.refunded(); got != 750 {
			t.Errorf("RefundedAmount = %d, want 750 (150 refunds of 5)", got)
		}
		rows, err := e.mgr.ListRefunds(ctx, e.intent.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 150 {
			t.Errorf("refund rows = %d, want 150", len(rows))
		}
		if n := len(p.listCalls()); n != 2 {
			t.Errorf("list calls = %d, want 2 pages of 100", n)
		}
	})
}

// The total-only path: a charge.refunded without refunds.data, for an intent
// with a failed provider refund, is resolved through FetchIntent's list.
// Before #258 that list was the ten newest refunds and replaced the total.
func TestStripeTotalOnlyWebhookFindsRefundsPastTheFirstPage(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		p := &stripeRefundPager{}
		e := newPagerEnv(t, eng, p, func(e *bookkeepingEnv) {
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				bkWriteJSON(w, 200, bkRefundObj("re_ours", 400, "succeeded", e.piID))
			}
		})
		ctx := context.Background()
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(400), IdempotencyKey: "k1"}); err != nil {
			t.Fatal(err)
		}
		ours := e.refundObj("re_ours", 400, "failed", "k1")
		p.set(ours)
		e.mustHook("refund.failed", ours)
		if got := e.refunded(); got != 0 {
			t.Fatalf("after refund.failed: RefundedAmount = %d, want 0", got)
		}

		// 150 dashboard refunds follow ours, so it and most of them are past
		// the charge's first page.
		p.set(append(dashboardRefunds(e.piID, 150, 5), ours)...)
		e.mustHook("charge.refunded", map[string]any{"payment_intent": e.piID, "amount_refunded": 750, "currency": "sek"})
		if got := e.refunded(); got != 750 {
			t.Errorf("RefundedAmount = %d, want 750 (Stripe amount_refunded=750)", got)
		}
		rows, err := e.mgr.ListRefunds(ctx, e.intent.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 151 {
			t.Errorf("refund rows = %d, want 151 (ours and 150 dashboard refunds)", len(rows))
		}
	})
}

// Port of R6 from the review of #248: dashboard refund D is counted in the
// reported bucket, then falls off the charge's first page. The fetched list
// replaced the total and D's share drained the bucket for E: an under-count.
func TestStripeTruncatedRefundPageKeepsBucketedDashboardRefund(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		p := &stripeRefundPager{}
		e := newPagerEnv(t, eng, p, func(e *bookkeepingEnv) {
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				bkWriteJSON(w, 200, bkRefundObj("re_1", 400, "succeeded", e.piID))
			}
		})
		ctx := context.Background()
		e.mustHook("charge.refunded", map[string]any{"payment_intent": e.piID, "amount_refunded": 300, "currency": "sek"})
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(400), IdempotencyKey: "k1"}); err != nil {
			t.Fatal(err)
		}
		// As in R6, the fetch that refund.failed triggers sees no refunds.
		e.mustHook("refund.failed", e.refundObj("re_1", 400, "failed", "k1"))

		// Newest first: E, nine more dashboard refunds, re_1, then D on the
		// second page.
		refunds := []map[string]any{pagerRefund("re_E", 200, "succeeded", e.piID)}
		refunds = append(refunds, dashboardRefunds(e.piID, 9, 10)...)
		refunds = append(refunds, e.refundObj("re_1", 400, "failed", "k1"), pagerRefund("re_D", 300, "succeeded", e.piID))
		p.set(refunds...)
		e.mustHook("charge.refunded", map[string]any{"payment_intent": e.piID, "amount_refunded": 590, "currency": "sek"})
		if got := e.refunded(); got != 590 {
			t.Errorf("RefundedAmount = %d, want 590 (Stripe amount_refunded=590)", got)
		}
	})
}

// Port of E from the review of #244: our refund executed at Stripe but its
// response was lost, and it is not on the charge's first page. Reconcile
// "succeeded" without seeing it, the retry got a 400 and the reservation was
// released.
func TestStripeRefundRetryAdoptsRefundPastTheFirstPage(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		p := &stripeRefundPager{}
		e := newPagerEnv(t, eng, p, func(e *bookkeepingEnv) {
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				if n == 1 {
					bkWriteJSON(w, 504, map[string]any{"error": map[string]any{"message": "timeout"}})
					return
				}
				bkWriteJSON(w, 400, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "charge_already_refunded", "message": "already refunded"}})
			}
		})
		ctx := context.Background()
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(500), IdempotencyKey: "k-e"}); err == nil {
			t.Fatal("want ambiguous error")
		}
		p.set(append(dashboardRefunds(e.piID, 10, 50), e.refundObj("re_ours", 500, "succeeded", "k-e"))...)

		r, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(500), IdempotencyKey: "k-e"})
		if err != nil {
			t.Fatalf("retry: %v", err)
		}
		if r.Status != payments.RefundStatusSucceeded || r.ProviderRefundID != "re_ours" {
			t.Errorf("retry = %s %q, want succeeded re_ours", r.Status, r.ProviderRefundID)
		}
		if got := e.refunded(); got != 1000 {
			t.Errorf("Stripe amount_refunded=1000, RefundedAmount = %d, want 1000", got)
		}
		if n := e.posts.Load(); n != 1 {
			t.Errorf("refund POSTs = %d, want 1 (the retry must adopt, not post again)", n)
		}
	})
}

// A refund list that never ends must fail Reconcile and the refund retry
// rather than pass for a complete list that lacks our refund.
func TestStripeEndlessRefundListFailsClosed(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		p := &stripeRefundPager{}
		var (
			mu    sync.Mutex
			calls int
		)
		e := newPagerEnv(t, eng, p, func(e *bookkeepingEnv) {
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				if n == 1 {
					bkWriteJSON(w, 504, map[string]any{"error": map[string]any{"message": "timeout"}})
					return
				}
				bkWriteJSON(w, 400, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "charge_already_refunded", "message": "already refunded"}})
			}
			e.onList = func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				calls++
				n := calls
				mu.Unlock()
				if n > pagerCallLimit {
					bkWriteJSON(w, 400, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "runaway refund walk"}})
					return
				}
				// Every page is new and says there is more.
				bkWriteJSON(w, 200, map[string]any{"object": "list", "data": []map[string]any{
					pagerRefund(fmt.Sprintf("re_end_%05d", n), 1, "succeeded", e.piID),
				}, "has_more": true})
			}
		})
		ctx := context.Background()
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(500), IdempotencyKey: "k-x"}); err == nil {
			t.Fatal("want ambiguous error")
		}
		p.set(dashboardRefunds(e.piID, 11, 10)...)

		if _, err := e.mgr.Reconcile(ctx, e.intent.ID); err == nil {
			t.Error("Reconcile succeeded on a refund list that never ends")
		}
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(500), IdempotencyKey: "k-x"}); err == nil {
			t.Error("refund retry succeeded on a refund list that never ends")
		}
		if n := e.posts.Load(); n != 1 {
			t.Errorf("refund POSTs = %d, want 1 (no retry POST without a complete list)", n)
		}
		if got := e.refunded(); got != 500 {
			t.Errorf("RefundedAmount = %d, want 500 (the reservation is held)", got)
		}
		mu.Lock()
		defer mu.Unlock()
		if calls > 200 {
			t.Errorf("list calls = %d, want a bounded walk", calls)
		}
	})
}

// listFault makes one page of the refund walk answer with an HTTP error, as
// Stripe does during an outage or under rate limiting.
type listFault struct {
	p     *stripeRefundPager
	page  atomic.Int32 // the 1-based call that fails; 0 = none
	code  int
	retry string
	calls atomic.Int32
}

func (f *listFault) serve(w http.ResponseWriter, r *http.Request) {
	n := f.calls.Add(1)
	if page := f.page.Load(); page != 0 && n == page {
		if f.retry != "" {
			w.Header().Set("Retry-After", f.retry)
		}
		bkWriteJSON(w, f.code, map[string]any{"error": map[string]any{"type": "api_error", "message": "stub fault"}})
		return
	}
	f.p.serveList(w, r)
}

func isPermanent(err error) bool {
	var pe interface{ Permanent() bool }
	return errors.As(err, &pe) && pe.Permanent()
}

// A 500 or a 429 on page 2 of the walk is transient end to end: Reconcile
// fails without a permanent error, the total-only webhook fails so Stripe
// redelivers it, and both complete once the list answers. A permanent error
// here would make the webhook fall back to the local total for good.
func TestStripeRefundListOutageIsTransientOnEachPath(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  int
		retry string
	}{{"500", 500, ""}, {"429", 429, "2"}} {
		t.Run(tc.name, func(t *testing.T) {
			forAllEngines(t, func(t *testing.T, eng testEngine) {
				p := &stripeRefundPager{}
				f := &listFault{p: p, code: tc.code, retry: tc.retry}
				e := newPagerEnv(t, eng, p, func(e *bookkeepingEnv) {
					e.onList = f.serve
					e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
						bkWriteJSON(w, 200, bkRefundObj("re_ours", 250, "succeeded", e.piID))
					}
				})
				ctx := context.Background()
				p.set(dashboardRefunds(e.piID, 150, 5)...)
				f.page.Store(2)
				if _, err := e.mgr.Reconcile(ctx, e.intent.ID); err == nil || isPermanent(err) {
					t.Fatalf("Reconcile with page 2 failing: err = %v (permanent %v), want a non-permanent error", err, isPermanent(err))
				}
				if got := e.refunded(); got != 0 {
					t.Errorf("after the failed Reconcile: RefundedAmount = %d, want 0", got)
				}
				f.page.Store(0)
				if _, err := e.mgr.Reconcile(ctx, e.intent.ID); err != nil {
					t.Fatal(err)
				}
				if got := e.refunded(); got != 750 {
					t.Errorf("after recovery: RefundedAmount = %d, want 750", got)
				}

				// Our refund fails, then a dashboard refund and a total-only
				// charge.refunded that is resolved through the walk.
				if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(250), IdempotencyKey: "k1"}); err != nil {
					t.Fatal(err)
				}
				ours := e.refundObj("re_ours", 250, "failed", "k1")
				p.set(append(dashboardRefunds(e.piID, 150, 5), ours)...)
				e.mustHook("refund.failed", ours)
				p.set(append(append([]map[string]any{pagerRefund("re_late", 100, "succeeded", e.piID)}, dashboardRefunds(e.piID, 150, 5)...), ours)...)
				f.calls.Store(0)
				f.page.Store(2)
				hook := map[string]any{"payment_intent": e.piID, "amount_refunded": 850, "currency": "sek"}
				if err := e.hook("charge.refunded", hook); err == nil {
					t.Errorf("webhook with page 2 failing: no error, want one so it is redelivered")
				}
				f.page.Store(0)
				if err := e.hook("charge.refunded", hook); err != nil {
					t.Fatalf("redelivery: %v", err)
				}
				if got := e.refunded(); got != 850 {
					t.Errorf("after redelivery: RefundedAmount = %d, want 850", got)
				}
			})
		})
	}
}

// The refund retry with the list down fails closed: no second POST and no
// release. Once the list answers, it adopts the refund Stripe made.
func TestStripeRefundRetryFailsClosedOnListOutage(t *testing.T) {
	forAllEngines(t, func(t *testing.T, eng testEngine) {
		p := &stripeRefundPager{}
		f := &listFault{p: p, code: 503}
		e := newPagerEnv(t, eng, p, func(e *bookkeepingEnv) {
			e.onList = f.serve
			e.onRefund = func(w http.ResponseWriter, r *http.Request, n int32) {
				if n == 1 {
					bkWriteJSON(w, 504, map[string]any{"error": map[string]any{"message": "timeout"}})
					return
				}
				bkWriteJSON(w, 400, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "charge_already_refunded", "message": "already refunded"}})
			}
		})
		ctx := context.Background()
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(500), IdempotencyKey: "k-e"}); err == nil {
			t.Fatal("want ambiguous error")
		}
		p.set(append(dashboardRefunds(e.piID, 10, 50), e.refundObj("re_ours", 500, "succeeded", "k-e"))...)
		f.page.Store(1)
		if _, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(500), IdempotencyKey: "k-e"}); err == nil {
			t.Error("retry with the list down: no error")
		}
		if n := e.posts.Load(); n != 1 {
			t.Errorf("refund POSTs = %d, want 1 (no retry POST while the list is down)", n)
		}
		if got := e.refunded(); got != 500 {
			t.Errorf("RefundedAmount = %d, want 500 (the reservation is held)", got)
		}
		f.page.Store(0)
		r, err := e.mgr.Refund(ctx, e.intent.ID, payments.RefundRequest{Amount: bkAmt(500), IdempotencyKey: "k-e"})
		if err != nil || r.ProviderRefundID != "re_ours" || r.Status != payments.RefundStatusSucceeded {
			t.Fatalf("after recovery: %v %+v, want succeeded re_ours", err, r)
		}
		if got := e.refunded(); got != 1000 {
			t.Errorf("RefundedAmount = %d, want 1000", got)
		}
		if n := e.posts.Load(); n != 1 {
			t.Errorf("refund POSTs = %d, want 1", n)
		}
	})
}

// A final page (has_more false) can still be wrong: a repeated refund or one
// without an id. Only the per-refund checks catch these; the page cap and the
// has_more checks never come into play.
func TestStripeFetchIntentRejectsABadFinalPage(t *testing.T) {
	cases := map[string]func(all []map[string]any) []map[string]any{
		"refund repeated from page 1": func(all []map[string]any) []map[string]any {
			return append([]map[string]any{all[99]}, all[100:]...)
		},
		"refund without an id in the middle": func(all []map[string]any) []map[string]any {
			page := append([]map[string]any(nil), all[100:110]...)
			page = append(page, pagerRefund("", 1, "succeeded", "pi_final"))
			return append(page, all[110:]...)
		},
	}
	for name, lastPage := range cases {
		t.Run(name, func(t *testing.T) {
			p := &stripeRefundPager{piID: "pi_final"}
			all := dashboardRefunds(p.piID, 120, 1)
			p.set(all...)
			d := newPagerStripe(t, p, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("starting_after") == "" {
					p.serveList(w, r)
					return
				}
				bkWriteJSON(w, 200, map[string]any{"object": "list", "data": lastPage(all), "has_more": false})
			})
			if out, err := d.FetchIntent(context.Background(), p.piID); err == nil {
				t.Errorf("a bad final page passed as %d refunds, want an error", len(out.Refunds))
			}
		})
	}
}

func forAllTestDBEngines(t *testing.T, fn func(t *testing.T, eng testEngine)) {
	t.Helper()
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		var dialect jobs.Dialect
		switch e.Kind {
		case testdb.KindPostgres:
			dialect = jobs.DialectPostgres
		case testdb.KindMySQL:
			dialect = jobs.DialectMySQL
		default:
			dialect = jobs.DialectSQLite
		}
		fn(t, testEngine{
			name:    e.Name,
			dialect: dialect,
			open:    func(t *testing.T) *sql.DB { return e.Open(t) },
		})
	})
}

// Issue #386: on older Stripe API versions, a charge.refunded webhook can
// embed only the 10 newest refunds with has_more: true. Manager must fetch
// the full refund list via FetchIntent rather than treating the embedded page
// as the entire list and under-counting older refunds whose events were lost.
func TestStripeTruncatedChargeRefundedWebhookFetchesAllRefunds(t *testing.T) {
	forAllTestDBEngines(t, func(t *testing.T, eng testEngine) {
		p := &stripeRefundPager{}
		e := newPagerEnv(t, eng, p, nil)
		ctx := context.Background()

		// 10 newest refunds of 10 (sum 100) + 5 older refunds of 60 (sum 300) = 400 total.
		newest := make([]map[string]any, 10)
		for i := range newest {
			newest[i] = pagerRefund(fmt.Sprintf("re_new_%02d", i), 10, "succeeded", e.piID)
		}
		older := make([]map[string]any, 5)
		for i := range older {
			older[i] = pagerRefund(fmt.Sprintf("re_old_%02d", i), 60, "succeeded", e.piID)
		}
		all := append(append([]map[string]any(nil), newest...), older...)
		p.set(all...)

		chargeObj := map[string]any{
			"payment_intent":  e.piID,
			"currency":        "sek",
			"amount_refunded": 400,
			"refunds": map[string]any{
				"object":   "list",
				"data":     newest,
				"has_more": true,
			},
		}
		e.mustHook("charge.refunded", chargeObj)

		if got := e.refunded(); got != 400 {
			t.Fatalf("RefundedAmount = %d, want 400 (10 newest = 100 + 5 older = 300)", got)
		}
		rows, err := e.mgr.ListRefunds(ctx, e.intent.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 15 {
			t.Fatalf("refund rows = %d, want 15", len(rows))
		}
		if n := len(p.listCalls()); n != 1 {
			t.Errorf("list calls = %d, want 1", n)
		}

		// Duplicate delivery of the same webhook stays idempotent with no double-counting.
		e.mustHook("charge.refunded", chargeObj)
		if got := e.refunded(); got != 400 {
			t.Errorf("after replay: RefundedAmount = %d, want 400", got)
		}
		rows, err = e.mgr.ListRefunds(ctx, e.intent.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 15 {
			t.Errorf("after replay: refund rows = %d, want 15", len(rows))
		}
	})
}

// Non-truncated embedded refund page (has_more: false) applies directly
// without calling FetchIntent or GET /v1/refunds (#386).
func TestStripeNonTruncatedChargeRefundedWebhookMakesNoFetchCall(t *testing.T) {
	forAllTestDBEngines(t, func(t *testing.T, eng testEngine) {
		p := &stripeRefundPager{}
		var getCalls atomic.Int32
		e := newPagerEnv(t, eng, p, func(e *bookkeepingEnv) {
			origGet := e.onGet
			e.onGet = func(w http.ResponseWriter, r *http.Request) {
				getCalls.Add(1)
				origGet(w, r)
			}
		})
		ctx := context.Background()

		refunds := dashboardRefunds(e.piID, 10, 10)
		p.set(refunds...)
		e.mustHook("charge.refunded", map[string]any{
			"payment_intent":  e.piID,
			"currency":        "sek",
			"amount_refunded": 100,
			"refunds": map[string]any{
				"object":   "list",
				"data":     refunds,
				"has_more": false,
			},
		})
		if got := e.refunded(); got != 100 {
			t.Fatalf("RefundedAmount = %d, want 100", got)
		}
		rows, err := e.mgr.ListRefunds(ctx, e.intent.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 10 {
			t.Fatalf("refund rows = %d, want 10", len(rows))
		}
		if got := getCalls.Load(); got != 0 {
			t.Errorf("GET /v1/payment_intents calls = %d, want 0", got)
		}
		if got := len(p.listCalls()); got != 0 {
			t.Errorf("GET /v1/refunds calls = %d, want 0", got)
		}
	})
}

// Issue #386 review: merging FetchIntent with the embedded webhook page must
// deduplicate by ProviderRefundID with the fetched status winning (a stale
// webhook pending/succeeded entry must never overwrite or run after the
// fresher fetched entry), while still preserving an embedded refund absent
// from FetchIntent due to eventual-consistency lag.
func TestStripeTruncatedChargeRefundedWebhookDeduplicatesFetchedOverStaleWebhook(t *testing.T) {
	forAllTestDBEngines(t, func(t *testing.T, eng testEngine) {
		p := &stripeRefundPager{}
		e := newPagerEnv(t, eng, p, nil)
		ctx := context.Background()

		// Pre-create re_existing as pending locally.
		e.mustHook("refund.created", pagerRefund("re_existing", 50, "pending", e.piID))

		// Authoritative state on Stripe: 12 refunds total (so FetchIntent walks /v1/refunds).
		// - re_new_pending is succeeded on Stripe (webhook carries stale pending)
		// - re_existing is succeeded on Stripe (webhook carries stale pending)
		// - re_failed is failed on Stripe (webhook carries stale succeeded)
		// - 9 other succeeded refunds of 10 each = 90
		fetched := []map[string]any{
			pagerRefund("re_new_pending", 40, "succeeded", e.piID),
			pagerRefund("re_existing", 50, "succeeded", e.piID),
			pagerRefund("re_failed", 70, "failed", e.piID),
		}
		for i := range 9 {
			fetched = append(fetched, pagerRefund(fmt.Sprintf("re_other_%02d", i), 10, "succeeded", e.piID))
		}
		p.set(fetched...)

		// Stale embedded page in charge.refunded:
		// re_new_pending=pending, re_existing=pending, re_failed=succeeded,
		// re_webhook_only=succeeded (not yet returned by FetchIntent), plus 6 of re_other_*.
		embedded := []map[string]any{
			pagerRefund("re_new_pending", 40, "pending", e.piID),
			pagerRefund("re_existing", 50, "pending", e.piID),
			pagerRefund("re_failed", 70, "succeeded", e.piID),
			pagerRefund("re_webhook_only", 30, "succeeded", e.piID),
		}
		for i := range 6 {
			embedded = append(embedded, pagerRefund(fmt.Sprintf("re_other_%02d", i), 10, "succeeded", e.piID))
		}

		e.mustHook("charge.refunded", map[string]any{
			"payment_intent":  e.piID,
			"currency":        "sek",
			"amount_refunded": 210,
			"refunds": map[string]any{
				"object":   "list",
				"data":     embedded,
				"has_more": true,
			},
		})

		// Expected active sum: 40 + 50 + 9*10 + 30 = 210 (re_failed=70 excluded).
		if got := e.refunded(); got != 210 {
			t.Fatalf("RefundedAmount = %d, want 210", got)
		}
		rows, err := e.mgr.ListRefunds(ctx, e.intent.ID)
		if err != nil {
			t.Fatal(err)
		}
		byProv := make(map[string]payments.Refund, len(rows))
		for _, r := range rows {
			byProv[r.ProviderRefundID] = r
		}
		if len(byProv) != 13 {
			t.Fatalf("refund rows = %d, want 13", len(byProv))
		}
		if got := byProv["re_new_pending"].Status; got != payments.RefundStatusSucceeded {
			t.Errorf("re_new_pending status = %q, want succeeded", got)
		}
		if got := byProv["re_existing"].Status; got != payments.RefundStatusSucceeded {
			t.Errorf("re_existing status = %q, want succeeded", got)
		}
		if got := byProv["re_failed"].Status; got != payments.RefundStatusFailed {
			t.Errorf("re_failed status = %q, want failed", got)
		}
		if got := byProv["re_webhook_only"].Status; got != payments.RefundStatusSucceeded {
			t.Errorf("re_webhook_only status = %q, want succeeded", got)
		}
	})
}

// Transient FetchIntent errors (500, 429, and non-cap incomplete pagination)
// fail closed on a truncated charge.refunded webhook so Stripe retries instead
// of accepting the partial embedded page and under-counting (#386).
func TestStripeTruncatedChargeRefundedWebhookFailsClosedOnTransientFetchError(t *testing.T) {
	cases := []struct {
		name  string
		serve func(p *stripeRefundPager, fail *atomic.Bool) http.HandlerFunc
	}{
		{
			name: "500",
			serve: func(p *stripeRefundPager, fail *atomic.Bool) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if fail.Load() {
						bkWriteJSON(w, 500, map[string]any{"error": map[string]any{"type": "api_error", "message": "temporary outage"}})
						return
					}
					p.serveList(w, r)
				}
			},
		},
		{
			name: "429",
			serve: func(p *stripeRefundPager, fail *atomic.Bool) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if fail.Load() {
						w.Header().Set("Retry-After", "2")
						bkWriteJSON(w, 429, map[string]any{"error": map[string]any{"type": "rate_limit_error", "message": "too many requests"}})
						return
					}
					p.serveList(w, r)
				}
			},
		},
		{
			name: "empty page with has_more",
			serve: func(p *stripeRefundPager, fail *atomic.Bool) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if fail.Load() {
						bkWriteJSON(w, 200, map[string]any{"object": "list", "data": []any{}, "has_more": true})
						return
					}
					p.serveList(w, r)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forAllTestDBEngines(t, func(t *testing.T, eng testEngine) {
				p := &stripeRefundPager{}
				var fail atomic.Bool
				fail.Store(true)
				e := newPagerEnv(t, eng, p, func(e *bookkeepingEnv) {
					e.onList = tc.serve(p, &fail)
				})
				ctx := context.Background()

				newest := make([]map[string]any, 10)
				for i := range newest {
					newest[i] = pagerRefund(fmt.Sprintf("re_new_%02d", i), 10, "succeeded", e.piID)
				}
				older := make([]map[string]any, 5)
				for i := range older {
					older[i] = pagerRefund(fmt.Sprintf("re_old_%02d", i), 60, "succeeded", e.piID)
				}
				p.set(append(append([]map[string]any(nil), newest...), older...)...)

				chargeObj := map[string]any{
					"payment_intent":  e.piID,
					"currency":        "sek",
					"amount_refunded": 400,
					"refunds": map[string]any{
						"object":   "list",
						"data":     newest,
						"has_more": true,
					},
				}

				if err := e.hook("charge.refunded", chargeObj); err == nil {
					t.Fatal("truncated webhook succeeded while FetchIntent failed, want error for retry")
				}
				if got := e.refunded(); got != 0 {
					t.Fatalf("after failed webhook: RefundedAmount = %d, want 0", got)
				}
				rows, err := e.mgr.ListRefunds(ctx, e.intent.ID)
				if err != nil {
					t.Fatal(err)
				}
				if len(rows) != 0 {
					t.Fatalf("after failed webhook: refund rows = %d, want 0", len(rows))
				}

				// Once the provider recovers, redelivery records all 15 refunds.
				fail.Store(false)
				e.mustHook("charge.refunded", chargeObj)
				if got := e.refunded(); got != 400 {
					t.Fatalf("after recovery: RefundedAmount = %d, want 400", got)
				}
				rows, err = e.mgr.ListRefunds(ctx, e.intent.ID)
				if err != nil {
					t.Fatal(err)
				}
				if len(rows) != 15 {
					t.Fatalf("after recovery: refund rows = %d, want 15", len(rows))
				}
			})
		})
	}
}

// Issue #386 review: hitting the 50-page cap in listStripeRefunds is
// deterministic and must fall back to the embedded webhook page with a warning
// instead of failing every Stripe retry forever, while Reconcile still fails
// closed on the same endless list.
func TestStripeTruncatedChargeRefundedWebhookFallsBackOnPageCap(t *testing.T) {
	forAllTestDBEngines(t, func(t *testing.T, eng testEngine) {
		p := &stripeRefundPager{}
		var (
			logMu  sync.Mutex
			logBuf bytes.Buffer
			calls  atomic.Int32
		)
		logger := slog.New(slog.NewTextHandler(&syncBuffer{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelWarn}))

		e := newPagerEnv(t, eng, p, func(e *bookkeepingEnv) {
			e.mgrOpts = []payments.ManagerOption{payments.WithLogger(logger)}
			e.onList = func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if n > pagerCallLimit {
					bkWriteJSON(w, 400, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "runaway refund walk"}})
					return
				}
				bkWriteJSON(w, 200, map[string]any{
					"object":   "list",
					"data":     []map[string]any{pagerRefund(fmt.Sprintf("re_cap_%05d", n), 1, "succeeded", e.piID)},
					"has_more": true,
				})
			}
		})
		ctx := context.Background()

		newest := make([]map[string]any, 10)
		for i := range newest {
			newest[i] = pagerRefund(fmt.Sprintf("re_emb_%02d", i), 10, "succeeded", e.piID)
		}
		// Seed 11 refunds on the pager so servePI reports has_more: true and triggers listStripeRefunds.
		p.set(append(append([]map[string]any(nil), newest...), pagerRefund("re_extra", 50, "succeeded", e.piID))...)

		chargeObj := map[string]any{
			"payment_intent":  e.piID,
			"currency":        "sek",
			"amount_refunded": 150,
			"refunds": map[string]any{
				"object":   "list",
				"data":     newest,
				"has_more": true,
			},
		}

		if err := e.hook("charge.refunded", chargeObj); err != nil {
			t.Fatalf("webhook on deterministic page cap failed: %v, want fallback with warning", err)
		}
		if got := calls.Load(); got != 50 {
			t.Errorf("list calls = %d, want 50 (maxStripeRefundPages)", got)
		}
		if got := e.refunded(); got != 100 {
			t.Errorf("after page-cap fallback: RefundedAmount = %d, want 100 (embedded page)", got)
		}
		rows, err := e.mgr.ListRefunds(ctx, e.intent.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 10 {
			t.Errorf("after page-cap fallback: refund rows = %d, want 10", len(rows))
		}
		logMu.Lock()
		logged := logBuf.String()
		logMu.Unlock()
		if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "page cap") {
			t.Errorf("expected WARN log mentioning page cap, got: %q", logged)
		}

		// Reconcile must still fail closed on the exact same endless list.
		if _, err := e.mgr.Reconcile(ctx, e.intent.ID); err == nil {
			t.Error("Reconcile succeeded past the page cap, want fail-closed error")
		}
	})
}

type syncBuffer struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}
