package payments_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/payments"
	"github.com/jimmitjoo/tjo/webhook"
	_ "modernc.org/sqlite"
)

type testEngine struct {
	name    string
	dialect jobs.Dialect
	open    func(t *testing.T) *sql.DB
}

func testEngines(t *testing.T) []testEngine {
	t.Helper()
	engines := []testEngine{
		{
			name:    "sqlite",
			dialect: jobs.DialectSQLite,
			open: func(t *testing.T) *sql.DB {
				t.Helper()
				path := filepath.Join(t.TempDir(), "payments.db")
				db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
				if err != nil {
					t.Fatal(err)
				}
				db.SetMaxOpenConns(1)
				t.Cleanup(func() { _ = db.Close() })
				return db
			},
		},
	}

	if dsn := os.Getenv("TJO_TEST_POSTGRES_DSN"); dsn != "" {
		engines = append(engines, testEngine{
			name:    "postgres",
			dialect: jobs.DialectPostgres,
			open: func(t *testing.T) *sql.DB {
				t.Helper()
				return openIsolatedPostgres(t, dsn, "tjo_payments_test")
			},
		})
	}
	if dsn := os.Getenv("TJO_TEST_MYSQL_DSN"); dsn != "" {
		engines = append(engines, testEngine{
			name:    "mysql",
			dialect: jobs.DialectMySQL,
			open: func(t *testing.T) *sql.DB {
				t.Helper()
				return openIsolatedMySQL(t, dsn, "tjo_payments_test")
			},
		})
	}
	if dsn := os.Getenv("TJO_TEST_MARIADB_DSN"); dsn != "" {
		engines = append(engines, testEngine{
			name:    "mariadb",
			dialect: jobs.DialectMySQL,
			open: func(t *testing.T) *sql.DB {
				t.Helper()
				return openIsolatedMySQL(t, dsn, "tjo_payments_test_maria")
			},
		})
	}
	return engines
}

func openIsolatedPostgres(t *testing.T, dsn, schema string) *sql.DB {
	t.Helper()
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec(fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s", schema)); err != nil {
		t.Fatalf("create postgres schema %s: %v", schema, err)
	}

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()

	db, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"tjo_payment_refunds", "tjo_payment_intents", "tjo_payment_methods", "tjo_inbound_webhooks", "tjo_jobs"} {
		_, _ = db.Exec("DROP TABLE IF EXISTS " + tbl)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func openIsolatedMySQL(t *testing.T, dsn, dbName string) *sql.DB {
	t.Helper()
	admin, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec("CREATE DATABASE IF NOT EXISTS " + dbName); err != nil {
		t.Fatalf("create mysql database %s: %v", dbName, err)
	}

	// Replace database name in DSN (e.g. ...)/tjotest?parseTime=true -> ...)/dbName?parseTime=true)
	slash := strings.LastIndex(dsn, "/")
	if slash < 0 {
		t.Fatalf("unexpected mysql DSN format")
	}
	rest := dsn[slash+1:]
	query := ""
	if qIdx := strings.Index(rest, "?"); qIdx >= 0 {
		query = rest[qIdx:]
	}
	isoDSN := dsn[:slash+1] + dbName + query

	db, err := sql.Open("mysql", isoDSN)
	if err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"tjo_payment_refunds", "tjo_payment_intents", "tjo_payment_methods", "tjo_inbound_webhooks", "tjo_jobs"} {
		_, _ = db.Exec("DROP TABLE IF EXISTS " + tbl)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func startTestJobsAndInbound(t *testing.T, db *sql.DB, dialect jobs.Dialect) (*jobs.JobManager, *webhook.Inbound) {
	t.Helper()
	ctx := context.Background()
	q := jobs.NewSQLQueue(db, "default", dialect)
	if err := q.Migrate(ctx); err != nil {
		t.Fatalf("jobs migrate: %v", err)
	}
	cfg := jobs.DefaultManagerConfig()
	cfg.DefaultWorkers = 1
	cfg.MaxQueueSize = 0
	cfg.NewQueue = func(string) jobs.Queue { return q }
	jm := jobs.NewJobManager(cfg)

	in, err := webhook.NewInbound(db, dialect, jm)
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Migrate(ctx); err != nil {
		t.Fatalf("inbound migrate: %v", err)
	}
	return jm, in
}

func waitForCondition(t *testing.T, timeout time.Duration, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for condition", timeout)
}

func TestFullPaymentFlowAcrossAllEngines(t *testing.T) {
	for _, eng := range testEngines(t) {
		t.Run(eng.name, func(t *testing.T) {
			ctx := context.Background()
			db := eng.open(t)
			jm, inbound := startTestJobsAndInbound(t, db, eng.dialect)

			var (
				evMu   sync.Mutex
				events []payments.Event
			)
			mgr, err := payments.NewManager(db, eng.dialect, payments.WithOnEvent(func(_ context.Context, ev payments.Event) {
				evMu.Lock()
				events = append(events, ev)
				evMu.Unlock()
			}))
			if err != nil {
				t.Fatal(err)
			}
			if err := mgr.Migrate(ctx); err != nil {
				t.Fatalf("Migrate: %v", err)
			}
			// Idempotent second Migrate call must succeed cleanly.
			if err := mgr.Migrate(ctx); err != nil {
				t.Fatalf("second Migrate: %v", err)
			}

			fake := payments.NewFakeDriver()
			if err := mgr.RegisterDriver(fake); err != nil {
				t.Fatal(err)
			}

			whHandler, err := mgr.WebhookHandler("fake", inbound)
			if err != nil {
				t.Fatal(err)
			}
			r := chi.NewRouter()
			r.Handle("/webhooks/fake", whHandler)
			srv := httptest.NewServer(r)
			defer srv.Close()

			if err := jm.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = jm.Shutdown(stopCtx)
			}()

			// 1. Create intent with idempotency key.
			intent, err := mgr.CreateIntent(ctx, "fake", payments.CreateIntentRequest{
				Amount:         money.New(10000, "SEK"),
				CustomerID:     "cus_1",
				Reference:      "ord_42",
				Description:    "Order #42",
				IdempotencyKey: "order-42-attempt-1",
				Metadata:       map[string]string{"plan": "pro"},
			})
			if err != nil {
				t.Fatalf("CreateIntent: %v", err)
			}
			if intent.Status != payments.StatusPending || intent.ClientSecret == "" {
				t.Fatalf("unexpected intent: %+v", intent)
			}

			// Reusing the same idempotency key with identical params returns the same intent.
			same, err := mgr.CreateIntent(ctx, "fake", payments.CreateIntentRequest{
				Amount:         money.New(10000, "SEK"),
				CustomerID:     "cus_1",
				Reference:      "ord_42",
				IdempotencyKey: "order-42-attempt-1",
			})
			if err != nil || same.ID != intent.ID {
				t.Fatalf("idempotent retry = %+v, %v; want %s", same, err, intent.ID)
			}

			// Reusing the same idempotency key with a different amount is rejected.
			if _, err := mgr.CreateIntent(ctx, "fake", payments.CreateIntentRequest{
				Amount:         money.New(20000, "SEK"),
				CustomerID:     "cus_1",
				Reference:      "ord_42",
				IdempotencyKey: "order-42-attempt-1",
			}); !errors.Is(err, payments.ErrIdempotencyConflict) {
				t.Fatalf("idempotency conflict err = %v, want ErrIdempotencyConflict", err)
			}

			// 2. Reject tampered webhook signature through the real chi router.
			badReq, err := fake.NewWebhookRequest(srv.URL+"/webhooks/fake", "evt_bad", "payment.succeeded", payments.FakeWebhookPayload{
				ProviderIntentID: intent.ProviderID,
				Status:           payments.StatusSucceeded,
			}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			badReq.Header.Set(webhook.SignatureHeader, fmt.Sprintf("t=%d,v1=deadbeef", time.Now().Unix()))
			badResp, err := http.DefaultClient.Do(badReq)
			if err != nil {
				t.Fatal(err)
			}
			_ = badResp.Body.Close()
			if badResp.StatusCode != http.StatusBadRequest {
				t.Fatalf("tampered webhook status = %d, want 400", badResp.StatusCode)
			}

			// 3. Deliver verified webhook confirming payment, plus a duplicate delivery.
			capAmt := int64(10000)
			okPayload := payments.FakeWebhookPayload{
				ProviderIntentID: intent.ProviderID,
				Status:           payments.StatusSucceeded,
				CapturedAmount:   &capAmt,
			}
			for i := 0; i < 2; i++ {
				req, err := fake.NewWebhookRequest(srv.URL+"/webhooks/fake", "evt_paid_1", "payment.succeeded", okPayload, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
					t.Fatalf("webhook delivery #%d status = %d, want 202 or 200", i+1, resp.StatusCode)
				}
			}

			waitForCondition(t, 5*time.Second, func() bool {
				cur, err := mgr.GetIntent(ctx, intent.ID)
				return err == nil && cur.Status == payments.StatusSucceeded && cur.CapturedAmount.Amount == 10000
			})

			// 4. Out-of-order earlier webhook ("failed" / "pending") must NOT downgrade succeeded intent.
			lateReq, err := fake.NewWebhookRequest(srv.URL+"/webhooks/fake", "evt_late_fail", "payment.failed", payments.FakeWebhookPayload{
				ProviderIntentID: intent.ProviderID,
				Status:           payments.StatusFailed,
				FailureCode:      "late",
			}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			lateResp, err := http.DefaultClient.Do(lateReq)
			if err != nil {
				t.Fatal(err)
			}
			_ = lateResp.Body.Close()
			time.Sleep(150 * time.Millisecond)

			afterLate, err := mgr.GetIntent(ctx, intent.ID)
			if err != nil || afterLate.Status != payments.StatusSucceeded {
				t.Fatalf("late webhook downgraded intent: %+v, err=%v", afterLate, err)
			}

			// 5. Partial refunds + permanent provider failure rollback + over-refund guard.
			fake.SetNextRefundError(&payments.FakePermanentError{Msg: "charge cannot be refunded"})
			part1 := money.New(4000, "SEK")
			if _, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{
				Amount:         &part1,
				Reason:         "damaged",
				IdempotencyKey: "ref-fail-1",
			}); err == nil {
				t.Fatal("expected provider refund error")
			}
			// Permanent failure must roll back the reservation and reject same-key retries with ErrRefundFailed.
			cur, _ := mgr.GetIntent(ctx, intent.ID)
			if cur.RefundedAmount.Amount != 0 {
				t.Fatalf("failed refund did not roll back refunded_amount: got %d, want 0", cur.RefundedAmount.Amount)
			}
			if _, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{
				Amount:         &part1,
				IdempotencyKey: "ref-fail-1",
			}); !errors.Is(err, payments.ErrRefundFailed) {
				t.Fatalf("retry of permanently failed refund err = %v, want ErrRefundFailed", err)
			}

			ref1, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{
				Amount:         &part1,
				Reason:         "requested_by_customer",
				IdempotencyKey: "ref-1",
			})
			if err != nil || ref1.Amount.Amount != 4000 || ref1.Status != payments.RefundStatusSucceeded {
				t.Fatalf("partial refund 1 = %+v, %v", ref1, err)
			}

			// Duplicate refund with same idempotency key returns ref1 without double-refunding.
			ref1Dup, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{
				Amount:         &part1,
				IdempotencyKey: "ref-1",
			})
			if err != nil || ref1Dup.ID != ref1.ID {
				t.Fatalf("idempotent refund retry = %+v, %v; want %s", ref1Dup, err, ref1.ID)
			}

			// Refunding more than remaining 6000 SEK fails with ErrRefundExceedsCaptured.
			tooMuch := money.New(6001, "SEK")
			if _, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{Amount: &tooMuch}); !errors.Is(err, payments.ErrRefundExceedsCaptured) {
				t.Fatalf("over-refund err = %v, want ErrRefundExceedsCaptured", err)
			}

			// Nil amount refunds the remaining 6000 SEK cleanly.
			ref2, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{IdempotencyKey: "ref-2"})
			if err != nil || ref2.Amount.Amount != 6000 {
				t.Fatalf("remaining refund = %+v, %v", ref2, err)
			}

			finalIntent, _ := mgr.GetIntent(ctx, intent.ID)
			if finalIntent.RefundedAmount.Amount != 10000 {
				t.Fatalf("final RefundedAmount = %v, want 10000 SEK", finalIntent.RefundedAmount)
			}

			refunds, err := mgr.ListRefunds(ctx, intent.ID)
			if err != nil || len(refunds) != 3 { // 1 failed + 2 succeeded
				t.Fatalf("ListRefunds = %d items, err=%v", len(refunds), err)
			}

			// 6. Verify listing by customer & reference.
			byCust, err := mgr.ListIntentsByCustomer(ctx, "cus_1", 10)
			if err != nil || len(byCust) != 1 || byCust[0].ID != intent.ID {
				t.Fatalf("ListIntentsByCustomer = %+v, %v", byCust, err)
			}
			byRef, err := mgr.ListIntentsByReference(ctx, "ord_42")
			if err != nil || len(byRef) != 1 || byRef[0].ID != intent.ID {
				t.Fatalf("ListIntentsByReference = %+v, %v", byRef, err)
			}

			// 7. Manual capture & partial capture.
			manIntent, err := mgr.CreateIntent(ctx, "fake", payments.CreateIntentRequest{
				Amount:      money.New(10000, "SEK"),
				CaptureMode: payments.CaptureManual,
				CustomerID:  "cus_2",
				Reference:   "ord_manual",
			})
			if err != nil {
				t.Fatal(err)
			}
			authReq, _ := fake.NewWebhookRequest(srv.URL+"/webhooks/fake", "evt_auth_1", "payment.authorized", payments.FakeWebhookPayload{
				ProviderIntentID: manIntent.ProviderID,
				Status:           payments.StatusAuthorized,
			}, time.Now())
			resp, err := http.DefaultClient.Do(authReq)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()

			waitForCondition(t, 5*time.Second, func() bool {
				cur, err := mgr.GetIntent(ctx, manIntent.ID)
				return err == nil && cur.Status == payments.StatusAuthorized
			})

			capPartial := money.New(7500, "SEK")
			captured, err := mgr.Capture(ctx, manIntent.ID, &capPartial)
			if err != nil || captured.Status != payments.StatusSucceeded || captured.CapturedAmount.Amount != 7500 {
				t.Fatalf("partial Capture = %+v, %v", captured, err)
			}

			// 8. Cancel uncaptured intent.
			canIntent, err := mgr.CreateIntent(ctx, "fake", payments.CreateIntentRequest{
				Amount:     money.New(5000, "SEK"),
				CustomerID: "cus_3",
			})
			if err != nil {
				t.Fatal(err)
			}
			canceled, err := mgr.Cancel(ctx, canIntent.ID)
			if err != nil || canceled.Status != payments.StatusCanceled {
				t.Fatalf("Cancel = %+v, %v", canceled, err)
			}

			// 9. Saved payment methods (Save, List, use in CreateIntent, Delete).
			pm, err := mgr.SaveMethod(ctx, "fake", payments.SaveMethodRequest{
				CustomerID:       "cus_1",
				ProviderMethodID: "pm_test_card",
			})
			if err != nil || pm.Last4 != "4242" {
				t.Fatalf("SaveMethod = %+v, %v", pm, err)
			}
			methods, err := mgr.ListMethods(ctx, "cus_1")
			if err != nil || len(methods) != 1 || methods[0].ID != pm.ID {
				t.Fatalf("ListMethods = %+v, %v", methods, err)
			}
			if _, err := mgr.CreateIntent(ctx, "fake", payments.CreateIntentRequest{
				Amount:     money.New(2500, "SEK"),
				CustomerID: "cus_1",
				MethodID:   pm.ID,
			}); err != nil {
				t.Fatalf("CreateIntent with saved method: %v", err)
			}
			if err := mgr.DeleteMethod(ctx, pm.ID); err != nil {
				t.Fatalf("DeleteMethod: %v", err)
			}
			methodsAfter, err := mgr.ListMethods(ctx, "cus_1")
			if err != nil || len(methodsAfter) != 0 {
				t.Fatalf("ListMethods after delete = %+v, %v", methodsAfter, err)
			}

			evMu.Lock()
			evCount := len(events)
			evMu.Unlock()
			if evCount == 0 {
				t.Fatal("expected OnEvent callback to receive payment events")
			}
		})
	}
}

// Concurrent partial refunds on the same intent must never exceed CapturedAmount.
func TestConcurrentPartialRefundsNeverOverRefund(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "race.db")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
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
	fake := payments.NewFakeDriver(payments.WithFakeAutoSucceed(true))
	if err := mgr.RegisterDriver(fake); err != nil {
		t.Fatal(err)
	}

	intent, err := mgr.CreateIntent(ctx, "fake", payments.CreateIntentRequest{
		Amount: money.New(10000, "SEK"),
	})
	if err != nil {
		t.Fatal(err)
	}

	const workers = 5
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		exceeded  atomic.Int32
	)
	amt := money.New(4000, "SEK")
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, rErr := mgr.Refund(ctx, intent.ID, payments.RefundRequest{
				Amount:         &amt,
				IdempotencyKey: fmt.Sprintf("conc-%d", idx),
			})
			if rErr == nil {
				succeeded.Add(1)
			} else if errors.Is(rErr, payments.ErrRefundExceedsCaptured) {
				exceeded.Add(1)
			} else {
				t.Errorf("unexpected refund error: %v", rErr)
			}
		}(i)
	}
	wg.Wait()

	if succeeded.Load() != 2 || exceeded.Load() != 3 {
		t.Fatalf("succeeded=%d exceeded=%d, want 2 and 3", succeeded.Load(), exceeded.Load())
	}
	final, err := mgr.GetIntent(ctx, intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if final.RefundedAmount.Amount != 8000 {
		t.Fatalf("RefundedAmount = %d, want 8000", final.RefundedAmount.Amount)
	}
}
