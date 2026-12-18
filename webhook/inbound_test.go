package webhook_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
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
	mysqldriver "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/tjotest"
	"github.com/jimmitjoo/tjo/webhook"
	_ "modernc.org/sqlite"
)

type dbFixture struct {
	db      *sql.DB
	dialect jobs.Dialect
	queue   *jobs.SQLQueue
	jm      *jobs.JobManager
}

func eachDB(t *testing.T, fn func(t *testing.T, fx *dbFixture)) {
	t.Helper()

	run := func(t *testing.T, db *sql.DB, dialect jobs.Dialect) {
		ctx := context.Background()
		_, _ = db.Exec("DROP TABLE IF EXISTS tjo_inbound_webhooks")
		_, _ = db.Exec("DROP TABLE IF EXISTS tjo_jobs")
		t.Cleanup(func() {
			_, _ = db.Exec("DROP TABLE IF EXISTS tjo_inbound_webhooks")
			_, _ = db.Exec("DROP TABLE IF EXISTS tjo_jobs")
			_ = db.Close()
		})

		q := jobs.NewSQLQueue(db, "default", dialect)
		if err := q.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		cfg := jobs.DefaultManagerConfig()
		cfg.DefaultWorkers = 2
		cfg.MaxQueueSize = 0
		cfg.NewQueue = func(name string) jobs.Queue {
			if name == cfg.DefaultQueue {
				return q
			}
			return jobs.NewSQLQueue(db, name, dialect)
		}
		jm := jobs.NewJobManager(cfg)

		fn(t, &dbFixture{db: db, dialect: dialect, queue: q, jm: jm})
	}

	t.Run("sqlite", func(t *testing.T) {
		dsn := "file:" + filepath.Join(t.TempDir(), "wh.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		run(t, db, jobs.DialectSQLite)
	})

	if dsn := os.Getenv("TJO_TEST_POSTGRES_DSN"); dsn != "" {
		t.Run("postgres", func(t *testing.T) {
			db, err := sql.Open("pgx", ownPostgres(t, dsn))
			if err != nil {
				t.Fatal(err)
			}
			run(t, db, jobs.DialectPostgres)
		})
	}

	if dsn := os.Getenv("TJO_TEST_MYSQL_DSN"); dsn != "" {
		t.Run("mysql", func(t *testing.T) {
			db, err := sql.Open("mysql", ownMySQL(t, dsn))
			if err != nil {
				t.Fatal(err)
			}
			run(t, db, jobs.DialectMySQL)
		})
	}

	if dsn := os.Getenv("TJO_TEST_MARIADB_DSN"); dsn != "" {
		t.Run("mariadb", func(t *testing.T) {
			db, err := sql.Open("mysql", ownMySQL(t, dsn))
			if err != nil {
				t.Fatal(err)
			}
			run(t, db, jobs.DialectMySQL)
		})
	}
}

// These tests create and drop tjo_jobs, and so do the jobs package's. Go runs
// packages in parallel against the same CI databases, so each one dropped the
// other's table mid-test ("tjo_jobs doesn't exist"). This package works in a
// schema (Postgres) or database (MySQL, MariaDB) of its own.
const ownName = "tjo_webhook_test"

func ownPostgres(t *testing.T, dsn string) string {
	t.Helper()
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec("CREATE SCHEMA IF NOT EXISTS " + ownName); err != nil {
		t.Fatal(err)
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + "search_path=" + ownName
}

func ownMySQL(t *testing.T, dsn string) string {
	t.Helper()
	cfg, err := mysqldriver.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec("CREATE DATABASE IF NOT EXISTS " + ownName); err != nil {
		t.Fatal(err)
	}
	cfg.DBName = ownName
	return cfg.FormatDSN()
}

func waitUntil(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

// Through chi: a valid signed event is accepted (202), stored, and processed
// once; replayed deliveries (sequential and concurrent) return 200 and are
// NEVER processed a second time; swapping X-Tjo-Webhook-Id invalidates the
// signature; bad signatures and stale timestamps are rejected with 400 and logged.
func TestInboundWebhookVerifyDeduplicateAndProcessThroughRouter(t *testing.T) {
	eachDB(t, func(t *testing.T, fx *dbFixture) {
		ctx := context.Background()
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

		in, err := webhook.NewInbound(fx.db, fx.dialect, fx.jm,
			webhook.WithClock(func() time.Time { return now }),
			webhook.WithLogger(logger),
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := in.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		var (
			mu        sync.Mutex
			processed []string
		)
		h, err := in.Handler("billing", webhook.HMACVerifier("whsec_old", "whsec_new"), func(_ context.Context, ev *webhook.InboundEvent) error {
			mu.Lock()
			processed = append(processed, ev.ProviderEventID+":"+ev.EventType+":"+string(ev.Payload))
			mu.Unlock()
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		r := chi.NewRouter()
		r.Post("/webhooks/billing", h.ServeHTTP)

		if err := fx.jm.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = fx.jm.Shutdown(stopCtx)
		}()

		const eventID = "evt_100"
		body := []byte(`{"id":"evt_100","type":"invoice.paid","amount":4900}`)

		// 1. Bad signature -> 400 and logged, nothing stored or enqueued.
		badReq := httptest.NewRequest(http.MethodPost, "/webhooks/billing", bytes.NewReader(body))
		badReq.Header.Set(webhook.EventIDHeader, eventID)
		badReq.Header.Set(webhook.SignatureHeader, webhook.Sign(eventID, body, "wrong_secret", now))
		badRec := httptest.NewRecorder()
		r.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("bad signature status = %d, want 400 (%s)", badRec.Code, badRec.Body.String())
		}
		if !strings.Contains(logBuf.String(), "rejected inbound webhook") {
			t.Fatalf("bad signature was not logged: %s", logBuf.String())
		}

		// 2. Captured signature replayed with a swapped X-Tjo-Webhook-Id header -> 400.
		swapReq := httptest.NewRequest(http.MethodPost, "/webhooks/billing", bytes.NewReader(body))
		swapReq.Header.Set(webhook.EventIDHeader, "evt_forged_replay")
		swapReq.Header.Set(webhook.SignatureHeader, webhook.Sign(eventID, body, "whsec_new", now))
		swapRec := httptest.NewRecorder()
		r.ServeHTTP(swapRec, swapReq)
		if swapRec.Code != http.StatusBadRequest {
			t.Fatalf("swapped event ID header status = %d, want 400 (%s)", swapRec.Code, swapRec.Body.String())
		}

		// 3. Old timestamp (10 minutes old, beyond 5m tolerance) -> 400 and logged.
		logBuf.Reset()
		oldReq := httptest.NewRequest(http.MethodPost, "/webhooks/billing", bytes.NewReader(body))
		oldReq.Header.Set(webhook.EventIDHeader, eventID)
		oldReq.Header.Set(webhook.SignatureHeader, webhook.Sign(eventID, body, "whsec_new", now.Add(-10*time.Minute)))
		oldRec := httptest.NewRecorder()
		r.ServeHTTP(oldRec, oldReq)
		if oldRec.Code != http.StatusBadRequest {
			t.Fatalf("old timestamp status = %d, want 400 (%s)", oldRec.Code, oldRec.Body.String())
		}
		if !strings.Contains(logBuf.String(), "timestamp outside tolerance") {
			t.Fatalf("old timestamp rejection was not logged: %s", logBuf.String())
		}

		// 4. Far-future timestamp -> 400.
		futReq := httptest.NewRequest(http.MethodPost, "/webhooks/billing", bytes.NewReader(body))
		futReq.Header.Set(webhook.EventIDHeader, eventID)
		futReq.Header.Set(webhook.SignatureHeader, webhook.Sign(eventID, body, "whsec_new", now.Add(10*time.Minute)))
		futRec := httptest.NewRecorder()
		r.ServeHTTP(futRec, futReq)
		if futRec.Code != http.StatusBadRequest {
			t.Fatalf("future timestamp status = %d, want 400", futRec.Code)
		}

		// 5. Valid signed delivery + 6 concurrent replays (using both rotated secrets).
		const deliveries = 6
		start := make(chan struct{})
		codes := make([]int, deliveries)
		var wg sync.WaitGroup
		wg.Add(deliveries)
		for i := 0; i < deliveries; i++ {
			go func(idx int) {
				defer wg.Done()
				<-start
				secret := "whsec_new"
				if idx%2 == 0 {
					secret = "whsec_old"
				}
				req := httptest.NewRequest(http.MethodPost, "/webhooks/billing", bytes.NewReader(body))
				req.Header.Set(webhook.EventIDHeader, eventID)
				req.Header.Set(webhook.SignatureHeader, webhook.Sign(eventID, body, secret, now))
				req.Header.Set("Authorization", "Bearer should-be-redacted")
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)
				codes[idx] = rec.Code
			}(i)
		}
		close(start)
		wg.Wait()

		accepted, duplicates := 0, 0
		for _, c := range codes {
			switch c {
			case http.StatusAccepted:
				accepted++
			case http.StatusOK:
				duplicates++
			default:
				t.Fatalf("unexpected delivery status %d (all=%v)", c, codes)
			}
		}
		if accepted != 1 || duplicates != deliveries-1 {
			t.Fatalf("statuses = %v, want 1 accepted (202) and %d duplicates (200)", codes, deliveries-1)
		}

		waitUntil(t, "event processed once", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(processed) == 1
		})

		// One more sequential replay after completion still returns 200 and does not re-run.
		replayReq := httptest.NewRequest(http.MethodPost, "/webhooks/billing", bytes.NewReader(body))
		replayReq.Header.Set(webhook.EventIDHeader, eventID)
		replayReq.Header.Set(webhook.SignatureHeader, webhook.Sign(eventID, body, "whsec_new", now))
		replayRec := httptest.NewRecorder()
		r.ServeHTTP(replayRec, replayReq)
		if replayRec.Code != http.StatusOK {
			t.Fatalf("sequential replay status = %d, want 200", replayRec.Code)
		}

		recent, err := in.Recent(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(recent) != 1 {
			t.Fatalf("stored events = %d, want 1", len(recent))
		}
		ev := recent[0]
		if ev.Status != webhook.InboundStatusProcessed || ev.ProcessedAt == nil || ev.Attempts != 1 {
			t.Fatalf("stored event state = %+v", ev)
		}
		if ev.Headers.Get("Authorization") != "" {
			t.Fatalf("sensitive Authorization header was stored in DB: %v", ev.Headers)
		}
	})
}

// Provider adapters: StripeVerifier (ignoring spoofed unsigned ID headers)
// and GitHubVerifier (deduplicating on sha256(body) so swapping unsigned
// X-GitHub-Delivery cannot replay a captured delivery).
func TestProviderAdaptersStripeAndGitHub(t *testing.T) {
	eachDB(t, func(t *testing.T, fx *dbFixture) {
		ctx := context.Background()
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

		in, err := webhook.NewInbound(fx.db, fx.dialect, fx.jm, webhook.WithClock(func() time.Time { return now }))
		if err != nil {
			t.Fatal(err)
		}
		if err := in.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		var gotStripe, gotGitHub atomic.Int32
		stripeH, err := in.Handler("stripe", webhook.StripeVerifier("whsec_stripe"), func(_ context.Context, ev *webhook.InboundEvent) error {
			if ev.ProviderEventID != "evt_stripe_1" || ev.EventType != "payment_intent.succeeded" {
				t.Errorf("unexpected stripe event: %+v", ev)
			}
			gotStripe.Add(1)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		ghH, err := in.Handler("github", webhook.GitHubVerifier("gh_secret"), func(_ context.Context, ev *webhook.InboundEvent) error {
			if !strings.HasPrefix(ev.ProviderEventID, "sha256:") || ev.EventType != "push" {
				t.Errorf("unexpected github event: %+v", ev)
			}
			gotGitHub.Add(1)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		r := chi.NewRouter()
		r.Post("/webhooks/stripe", stripeH.ServeHTTP)
		r.Post("/webhooks/github", ghH.ServeHTTP)

		if err := fx.jm.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = fx.jm.Shutdown(stopCtx)
		}()

		// Stripe delivery + replay with spoofed X-Tjo-Webhook-Id must still dedup on signed JSON "id".
		stripeBody := []byte(`{"id":"evt_stripe_1","type":"payment_intent.succeeded"}`)
		for i, spoof := range []string{"", "spoofed-id"} {
			req := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", bytes.NewReader(stripeBody))
			req.Header.Set("Stripe-Signature", webhook.SignStripe(stripeBody, "whsec_stripe", now))
			if spoof != "" {
				req.Header.Set(webhook.EventIDHeader, spoof)
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			wantCode := http.StatusAccepted
			if i == 1 {
				wantCode = http.StatusOK
			}
			if rec.Code != wantCode {
				t.Fatalf("stripe delivery %d status = %d, want %d", i, rec.Code, wantCode)
			}
		}

		// GitHub delivery + captured replay with a forged X-GitHub-Delivery header
		// must deduplicate on sha256(body) and only execute once.
		ghBody := []byte(`{"ref":"refs/heads/main","after":"abc123"}`)
		mac := hmac.New(sha256.New, []byte("gh_secret"))
		mac.Write(ghBody)
		ghSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

		for i, delivID := range []string{"deliv-123", "deliv-forged-replay"} {
			ghReq := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(ghBody))
			ghReq.Header.Set("X-Hub-Signature-256", ghSig)
			ghReq.Header.Set("X-GitHub-Delivery", delivID)
			ghReq.Header.Set("X-GitHub-Event", "push")
			ghRec := httptest.NewRecorder()
			r.ServeHTTP(ghRec, ghReq)
			wantCode := http.StatusAccepted
			if i == 1 {
				wantCode = http.StatusOK
			}
			if ghRec.Code != wantCode {
				t.Fatalf("github delivery %d status = %d, want %d (%s)", i, ghRec.Code, wantCode, ghRec.Body.String())
			}
		}

		waitUntil(t, "both provider webhooks processed once", func() bool {
			return gotStripe.Load() == 1 && gotGitHub.Load() == 1
		})
	})
}

// Failed webhook processing transitions to failed in both tjo_jobs (visible in
// ops) and tjo_inbound_webhooks, and retrying from ops completes processing.
func TestInboundWebhookFailureVisibleInOpsAndRetryable(t *testing.T) {
	eachDB(t, func(t *testing.T, fx *dbFixture) {
		ctx := context.Background()
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

		in, err := webhook.NewInbound(fx.db, fx.dialect, fx.jm, webhook.WithClock(func() time.Time { return now }))
		if err != nil {
			t.Fatal(err)
		}
		if err := in.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		var attempt atomic.Int32
		h, err := in.Handler("shipping", webhook.HMACVerifier("sec"), func(_ context.Context, _ *webhook.InboundEvent) error {
			if attempt.Add(1) == 1 {
				return errors.New("downstream ERP 503")
			}
			return nil
		}, webhook.WithProviderMaxAttempts(1))
		if err != nil {
			t.Fatal(err)
		}

		r := chi.NewRouter()
		r.Post("/webhooks/shipping", h.ServeHTTP)

		if err := fx.jm.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = fx.jm.Shutdown(stopCtx)
		}()

		body := []byte(`{"id":"ship_1","type":"parcel.delivered"}`)
		req := httptest.NewRequest(http.MethodPost, "/webhooks/shipping", bytes.NewReader(body))
		req.Header.Set(webhook.EventIDHeader, "ship_1")
		req.Header.Set(webhook.SignatureHeader, webhook.Sign("ship_1", body, "sec", now))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202", rec.Code)
		}

		waitUntil(t, "failed job visible in ops", func() bool {
			return fx.queue.CountByStatus(jobs.JobStatusFailed) == 1
		})

		failedJobs, err := fx.queue.Recent(ctx, jobs.JobStatusFailed, 10)
		if err != nil || len(failedJobs) != 1 {
			t.Fatalf("failed jobs = %+v, err=%v", failedJobs, err)
		}
		if !strings.Contains(failedJobs[0].LastError, "downstream ERP 503") {
			t.Fatalf("job LastError = %q", failedJobs[0].LastError)
		}

		recent, err := in.Recent(ctx, 10)
		if err != nil || len(recent) != 1 {
			t.Fatalf("recent = %+v, err=%v", recent, err)
		}
		if recent[0].Status != webhook.InboundStatusFailed || !strings.Contains(recent[0].LastError, "downstream ERP 503") {
			t.Fatalf("stored webhook after failure = %+v", recent[0])
		}

		if err := fx.queue.Retry(ctx, failedJobs[0].ID); err != nil {
			t.Fatalf("ops Retry: %v", err)
		}

		waitUntil(t, "retried webhook processed", func() bool {
			ev, err := in.Find(ctx, recent[0].ID)
			return err == nil && ev.Status == webhook.InboundStatusProcessed
		})
	})
}

// Body limit (413), missing event ID (400), empty signing secrets rejected at
// registration time, case-sensitive dedup (evt_AbC vs evt_abc on MySQL/MariaDB),
// binary payloads containing NUL/invalid UTF-8 bytes, long event IDs (> 191 bytes),
// and Prune retention.
func TestInboundWebhookValidationBinaryCaseSensitivityAndPrune(t *testing.T) {
	eachDB(t, func(t *testing.T, fx *dbFixture) {
		ctx := context.Background()
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		var clockMu sync.Mutex

		in, err := webhook.NewInbound(fx.db, fx.dialect, fx.jm,
			webhook.WithClock(func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }),
			webhook.WithMaxBodyBytes(64),
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := in.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		// Empty secrets must fail closed at registration time.
		for name, v := range map[string]webhook.Verifier{
			"hmac":   webhook.HMACVerifier(""),
			"stripe": webhook.StripeVerifier(""),
			"github": webhook.GitHubVerifier(""),
		} {
			if _, err := in.Handler("empty-"+name, v, func(context.Context, *webhook.InboundEvent) error { return nil }); !errors.Is(err, webhook.ErrNoSigningSecret) {
				t.Errorf("%s empty secret Handler = %v, want ErrNoSigningSecret", name, err)
			}
		}

		h, err := in.Handler("p1", webhook.HMACVerifier("sec"), func(context.Context, *webhook.InboundEvent) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		if _, err := in.Handler("p1", webhook.HMACVerifier("sec"), func(context.Context, *webhook.InboundEvent) error { return nil }); err == nil {
			t.Fatal("duplicate provider registration succeeded, want error")
		}

		// Oversized body -> 413.
		big := bytes.Repeat([]byte("a"), 100)
		reqBig := httptest.NewRequest(http.MethodPost, "/webhooks/p1", bytes.NewReader(big))
		reqBig.Header.Set(webhook.EventIDHeader, "big-1")
		reqBig.Header.Set(webhook.SignatureHeader, webhook.Sign("big-1", big, "sec", now))
		recBig := httptest.NewRecorder()
		h.ServeHTTP(recBig, reqBig)
		if recBig.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized status = %d, want 413", recBig.Code)
		}

		// Missing event ID -> 400.
		noID := []byte(`{"type":"ping"}`)
		reqNoID := httptest.NewRequest(http.MethodPost, "/webhooks/p1", bytes.NewReader(noID))
		reqNoID.Header.Set(webhook.SignatureHeader, webhook.Sign("ignored", noID, "sec", now))
		recNoID := httptest.NewRecorder()
		h.ServeHTTP(recNoID, reqNoID)
		if recNoID.Code != http.StatusBadRequest {
			t.Fatalf("missing event id status = %d, want 400", recNoID.Code)
		}

		// Case-sensitive dedup: evt_AbC and evt_abc MUST both be accepted (even on MySQL/MariaDB).
		for _, id := range []string{"evt_AbC", "evt_abc"} {
			body := []byte(`{"type":"case"}`)
			req := httptest.NewRequest(http.MethodPost, "/webhooks/p1", bytes.NewReader(body))
			req.Header.Set(webhook.EventIDHeader, id)
			req.Header.Set(webhook.SignatureHeader, webhook.Sign(id, body, "sec", now))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("case-sensitive id %q status = %d, want 202 (case collision?)", id, rec.Code)
			}
		}

		// Binary payload containing NUL byte and invalid UTF-8 must store and round-trip intact.
		binPayload := []byte{0x7b, 0x00, 0xff, 0xfe, 0x01, 0x7d}
		reqBin := httptest.NewRequest(http.MethodPost, "/webhooks/p1", bytes.NewReader(binPayload))
		reqBin.Header.Set(webhook.EventIDHeader, "evt_bin")
		reqBin.Header.Set(webhook.EventTypeHeader, "binary.raw")
		reqBin.Header.Set(webhook.SignatureHeader, webhook.Sign("evt_bin", binPayload, "sec", now))
		recBin := httptest.NewRecorder()
		h.ServeHTTP(recBin, reqBin)
		if recBin.Code != http.StatusAccepted {
			t.Fatalf("binary payload status = %d, want 202 (%s)", recBin.Code, recBin.Body.String())
		}
		recent, err := in.Recent(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		foundBin := false
		for _, ev := range recent {
			if ev.ProviderEventID == "evt_bin" {
				foundBin = true
				if !bytes.Equal(ev.Payload, binPayload) {
					t.Fatalf("stored binary payload = %x, want %x", ev.Payload, binPayload)
				}
			}
		}
		if !foundBin {
			t.Fatal("binary payload event not found in Recent")
		}

		// Long event IDs (> 191 chars) sharing prefix must NOT collide.
		inBig, err := webhook.NewInbound(fx.db, fx.dialect, fx.jm,
			webhook.WithClock(func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }),
		)
		if err != nil {
			t.Fatal(err)
		}
		h2, err := inBig.Handler("p2", webhook.HMACVerifier("sec"), func(context.Context, *webhook.InboundEvent) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		prefix := strings.Repeat("x", 200)
		for _, suffix := range []string{"-1", "-2"} {
			id := prefix + suffix
			body := []byte(`{"type":"ping"}`)
			req := httptest.NewRequest(http.MethodPost, "/webhooks/p2", bytes.NewReader(body))
			req.Header.Set(webhook.EventIDHeader, id)
			req.Header.Set(webhook.SignatureHeader, webhook.Sign(id, body, "sec", now))
			rec := httptest.NewRecorder()
			h2.ServeHTTP(rec, req)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("long id %s status = %d, want 202 (falsely deduplicated?)", suffix, rec.Code)
			}
		}

		// Prune deletes only old processed rows, keeping pending/failed rows intact.
		if _, err := fx.db.Exec(
			`UPDATE tjo_inbound_webhooks SET status = 'processed' WHERE provider_event_id = 'evt_AbC'`); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.db.Exec(
			`UPDATE tjo_inbound_webhooks SET status = 'failed' WHERE provider_event_id = 'evt_abc'`); err != nil {
			t.Fatal(err)
		}
		clockMu.Lock()
		now = now.Add(48 * time.Hour)
		clockMu.Unlock()

		pruned, err := in.Prune(ctx, 24*time.Hour)
		if err != nil {
			t.Fatalf("Prune: %v", err)
		}
		if pruned != 1 {
			t.Fatalf("Prune pruned %d rows, want 1 (only processed evt_AbC)", pruned)
		}
		// Second Prune is a no-op (idempotent).
		if pruned2, err := in.Prune(ctx, 24*time.Hour); err != nil || pruned2 != 0 {
			t.Fatalf("second Prune = (%d, %v), want (0, nil)", pruned2, err)
		}
		// Verify evt_AbC's payload/headers were stripped while its dedup row remained.
		afterPrune, err := in.Recent(ctx, 20)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range afterPrune {
			if ev.ProviderEventID == "evt_AbC" && (len(ev.Payload) != 0 || len(ev.Headers) != 0) {
				t.Fatalf("pruned row still had payload=%d headers=%v", len(ev.Payload), ev.Headers)
			}
		}
		// Replaying evt_AbC AFTER Prune must STILL be deduplicated (slim dedup row
		// kept intact so timestamp-less providers like GitHub stay replay-safe).
		replayAfterPruneBody := []byte(`{"type":"case"}`)
		replayAfterPruneReq := httptest.NewRequest(http.MethodPost, "/webhooks/p1", bytes.NewReader(replayAfterPruneBody))
		replayAfterPruneReq.Header.Set(webhook.EventIDHeader, "evt_AbC")
		replayAfterPruneReq.Header.Set(webhook.SignatureHeader, webhook.Sign("evt_AbC", replayAfterPruneBody, "sec", now))
		replayAfterPruneRec := httptest.NewRecorder()
		h.ServeHTTP(replayAfterPruneRec, replayAfterPruneReq)
		if replayAfterPruneRec.Code != http.StatusOK {
			t.Fatalf("replay of pruned event = %d, want 200 duplicate (Prune deleted dedup row!)", replayAfterPruneRec.Code)
		}
	})
}

// MySQL with clientFoundRows=true must still deduplicate on error 1062 and
// enqueue 0 jobs for duplicate deliveries.
func TestInboundMySQLDedupWithClientFoundRows(t *testing.T) {
	dsn := os.Getenv("TJO_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("TJO_TEST_MYSQL_DSN is not set")
	}
	dsn = ownMySQL(t, dsn)
	if strings.Contains(dsn, "?") {
		dsn += "&clientFoundRows=true"
	} else {
		dsn += "?clientFoundRows=true"
	}

	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, _ = db.Exec("DROP TABLE IF EXISTS tjo_inbound_webhooks")
	_, _ = db.Exec("DROP TABLE IF EXISTS tjo_jobs")
	t.Cleanup(func() {
		_, _ = db.Exec("DROP TABLE IF EXISTS tjo_inbound_webhooks")
		_, _ = db.Exec("DROP TABLE IF EXISTS tjo_jobs")
		_ = db.Close()
	})

	q := jobs.NewSQLQueue(db, "default", jobs.DialectMySQL)
	if err := q.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := jobs.DefaultManagerConfig()
	cfg.NewQueue = func(string) jobs.Queue { return q }
	jm := jobs.NewJobManager(cfg)

	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	in, err := webhook.NewInbound(db, jobs.DialectMySQL, jm, webhook.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	h, err := in.Handler("stripe", webhook.StripeVerifier("sec"), func(context.Context, *webhook.InboundEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}

	body := []byte(`{"id":"evt_cfr","type":"ping"}`)
	for i, want := range []int{http.StatusAccepted, http.StatusOK} {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", bytes.NewReader(body))
		req.Header.Set("Stripe-Signature", webhook.SignStripe(body, "sec", now))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("delivery %d with clientFoundRows=true: status = %d, want %d", i, rec.Code, want)
		}
	}
	if got := q.Size(); got != 1 {
		t.Fatalf("queued jobs = %d, want 1 (duplicate enqueued under clientFoundRows=true)", got)
	}
}

// Migrate must succeed for a rows-only Postgres role once the table exists.
func TestInboundMigrateWithRowsOnlyRoleOnPostgres(t *testing.T) {
	dsn := os.Getenv("TJO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TJO_TEST_POSTGRES_DSN is not set")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	ctx := context.Background()
	_, _ = admin.Exec("DROP TABLE IF EXISTS tjo_inbound_webhooks")
	defer admin.Exec("DROP TABLE IF EXISTS tjo_inbound_webhooks")

	jm := jobs.NewJobManager(jobs.DefaultManagerConfig())
	inAdmin, err := webhook.NewInbound(admin, jobs.DialectPostgres, jm)
	if err != nil {
		t.Fatal(err)
	}
	if err := inAdmin.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	_, _ = admin.Exec("DROP ROLE IF EXISTS tjo_wh_rows_only")
	if _, err := admin.Exec("CREATE ROLE tjo_wh_rows_only LOGIN PASSWORD 'rows'"); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec("DROP ROLE IF EXISTS tjo_wh_rows_only")
	defer admin.Exec("REVOKE ALL ON tjo_inbound_webhooks FROM tjo_wh_rows_only")
	_, _ = admin.Exec("REVOKE CREATE ON SCHEMA public FROM PUBLIC")
	if _, err := admin.Exec("GRANT SELECT, INSERT, UPDATE ON tjo_inbound_webhooks TO tjo_wh_rows_only"); err != nil {
		t.Fatal(err)
	}

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("tjo_wh_rows_only", "rows")
	rowsDB, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rowsDB.Close()

	inRows, err := webhook.NewInbound(rowsDB, jobs.DialectPostgres, jm)
	if err != nil {
		t.Fatal(err)
	}
	if err := inRows.Migrate(ctx); err != nil {
		t.Fatalf("Migrate as rows-only role failed: %v", err)
	}
}

// Regression test: mounting a webhook on the real tjo app router (with CSRF
// and CrossOriginProtection active) must deliver POST /webhooks/* without a
// CSRF token, while other POST routes still require CSRF.
func TestInboundWebhookThroughRealAppRouterBypassesCSRF(t *testing.T) {
	app := tjotest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	in, err := webhook.NewInbound(app.Data.DB.Pool, jobs.DialectSQLite, app.Background.Jobs,
		webhook.WithClock(func() time.Time { return now }),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	h, err := in.Handler("stripe", webhook.StripeVerifier("whsec_real"), func(context.Context, *webhook.InboundEvent) error {
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	app.ExemptCSRF("/webhooks/stripe")
	app.HTTP.Router.Post("/webhooks/stripe", h.ServeHTTP)
	app.HTTP.Router.Post("/webhooks/endpoints", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	app.HTTP.Router.Post("/form", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	body := []byte(`{"id":"evt_real_1","type":"charge.succeeded"}`)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", bytes.NewReader(body))
	req.Header.Set("Stripe-Signature", webhook.SignStripe(body, "whsec_real", now))
	rec := httptest.NewRecorder()
	app.HTTP.Router.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /webhooks/stripe through app router = %d (%s), want 202 (blocked by CSRF?)", rec.Code, rec.Body.String())
	}

	// Unexempted sibling route under /webhooks/ (e.g. a future session UI) must
	// still be protected by CSRF.
	siblingRec := httptest.NewRecorder()
	app.HTTP.Router.ServeHTTP(siblingRec, httptest.NewRequest(http.MethodPost, "/webhooks/endpoints", strings.NewReader("a=1")))
	if siblingRec.Code != http.StatusForbidden {
		t.Fatalf("POST /webhooks/endpoints without CSRF = %d, want 403", siblingRec.Code)
	}

	// Non-webhook POST without CSRF token must still be rejected with 403.
	formRec := httptest.NewRecorder()
	app.HTTP.Router.ServeHTTP(formRec, httptest.NewRequest(http.MethodPost, "/form", strings.NewReader("a=1")))
	if formRec.Code != http.StatusForbidden {
		t.Fatalf("POST /form without CSRF = %d, want 403", formRec.Code)
	}
}
