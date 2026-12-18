package webhook

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/jobs"
	_ "modernc.org/sqlite"
)

func openOutboundSQLiteForUnitTest(t *testing.T) (*sql.DB, *jobs.JobManager) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	q := jobs.NewSQLQueue(db, "default", jobs.DialectSQLite)
	if err := q.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	cfg := jobs.DefaultManagerConfig()
	cfg.DefaultWorkers = 1
	cfg.MaxQueueSize = 0
	cfg.NewQueue = func(string) jobs.Queue { return q }
	jm := jobs.NewJobManager(cfg)
	return db, jm
}

// Dial-time DNS resolution to private, loopback, metadata, reserved, or NAT64
// addresses must be blocked, and HTTPS_PROXY must never bypass the dial check.
func TestOutboundDialTimeSSRFAndProxyBypass(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer proxySrv.Close()
	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	t.Setenv("HTTP_PROXY", proxySrv.URL)

	blockedIPs := []string{
		"127.0.0.1",
		"169.254.169.254",
		"10.0.0.5",
		"100.64.0.1",
		"0.0.0.1",
		"240.0.0.1",
		"64:ff9b::169.254.169.254",
		"::ffff:169.254.169.254",
	}

	for _, ipStr := range blockedIPs {
		t.Run(ipStr, func(t *testing.T) {
			db, jm := openOutboundSQLiteForUnitTest(t)
			resolved := net.ParseIP(ipStr)
			if resolved == nil {
				t.Fatalf("failed to parse test IP %q", ipStr)
			}

			out, err := NewOutbound(db, jobs.DialectSQLite, jm,
				withOutboundResolver(func(ctx context.Context, host string) ([]net.IPAddr, error) {
					return []net.IPAddr{{IP: resolved}}, nil
				}),
			)
			if err != nil {
				t.Fatal(err)
			}

			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://evil.partner.example/hook?token=secret-tok", nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = out.client.Do(req)
			if !errors.Is(err, ErrInvalidEndpointURL) {
				t.Fatalf("dial to %s = %v, want ErrInvalidEndpointURL", ipStr, err)
			}
			if strings.Contains(sanitizeTransportError(err, req.URL.String()), "secret-tok") {
				t.Fatalf("sanitized error leaked query token: %s", sanitizeTransportError(err, req.URL.String()))
			}
		})
	}

	if proxyHits.Load() != 0 {
		t.Fatalf("HTTPS_PROXY was contacted %d times, want 0 (SSRF bypass)", proxyHits.Load())
	}

	// Passing WithOutboundHTTPClient with an *http.Transport must still strip
	// ProxyFromEnvironment and install the safe dialer when private URLs are disallowed.
	db, jm := openOutboundSQLiteForUnitTest(t)
	custom := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyFromEnvironment},
		Timeout:   5 * time.Second,
	}
	out, err := NewOutbound(db, jobs.DialectSQLite, jm,
		WithOutboundHTTPClient(custom),
		withOutboundResolver(func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}, nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://evil.partner.example/hook", nil)
	if _, err := out.client.Do(req); !errors.Is(err, ErrInvalidEndpointURL) {
		t.Fatalf("WithOutboundHTTPClient(*http.Transport) = %v, want ErrInvalidEndpointURL", err)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("WithOutboundHTTPClient bypassed proxy clearing (%d hits)", proxyHits.Load())
	}
}

// Canceling the handler context mid-request (worker shutdown or lease loss)
// must NOT count as an endpoint failure or advance FailingSince. When the
// final infrastructure attempt is canceled, the delivery is marked failed so
// it is not stranded in pending.
func TestOutboundContextCancelDoesNotCountAsEndpointFailure(t *testing.T) {
	ctx := context.Background()
	db, jm := openOutboundSQLiteForUnitTest(t)

	shutdownCtx, cancel := context.WithCancel(ctx)
	var roundTripReached atomic.Int32
	canceledClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			roundTripReached.Add(1)
			cancel()
			<-r.Context().Done()
			return nil, r.Context().Err()
		}),
	}
	out, err := NewOutbound(db, jobs.DialectSQLite, jm,
		WithOutboundHTTPClient(canceledClient),
		WithDisableAfter(time.Second),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	ep, err := out.CreateEndpoint(ctx, EndpointInput{
		SubscriberID: "sub-cancel",
		URL:          "https://healthy.partner.example/hook",
		Secret:       "whsec_ok",
	})
	if err != nil {
		t.Fatal(err)
	}
	deliveries, err := out.Dispatch(ctx, "sub-cancel", "order.paid", nil)
	if err != nil {
		t.Fatal(err)
	}

	// Non-final attempt: returns context.Canceled, delivery stays pending, endpoint untouched.
	job := out.newDeliveryJob(deliveries[0].ID, ep.ID, "order.paid", 0)
	job.Attempts = 1
	err = out.deliverJob(shutdownCtx, job)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("deliverJob with mid-flight cancel = %v, want context.Canceled", err)
	}
	if roundTripReached.Load() != 1 {
		t.Fatalf("RoundTrip was reached %d times, want 1 (cancel must happen during client.Do)", roundTripReached.Load())
	}

	epAfter, err := out.FindEndpoint(ctx, ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if epAfter.FailingSince != nil || epAfter.Disabled {
		t.Fatalf("shutdown cancellation blamed endpoint: %+v", epAfter)
	}
	delivAfter, err := out.FindDelivery(ctx, deliveries[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if delivAfter.Status != DeliveryStatusPending || delivAfter.Attempts != 0 {
		t.Fatalf("non-final shutdown cancellation modified delivery: %+v", delivAfter)
	}

	// Final infrastructure attempt: delivery marked failed so it is never stranded
	// in pending, while endpoint still is not blamed.
	shutdownCtx2, cancel2 := context.WithCancel(ctx)
	out.client = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			cancel2()
			return nil, r.Context().Err()
		}),
	}
	job.Attempts = job.MaxAttempts
	if err := out.deliverJob(shutdownCtx2, job); !errors.Is(err, context.Canceled) {
		t.Fatalf("final attempt cancel = %v, want context.Canceled", err)
	}
	delivFinal, err := out.FindDelivery(ctx, deliveries[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if delivFinal.Status != DeliveryStatusFailed {
		t.Fatalf("final canceled attempt left delivery %q, want failed", delivFinal.Status)
	}
	epFinal, err := out.FindEndpoint(ctx, ep.ID)
	if err != nil || epFinal.FailingSince != nil || epFinal.Disabled {
		t.Fatalf("final canceled attempt blamed endpoint: %+v, err=%v", epFinal, err)
	}
}

// Redeliver must refuse to start a second retry chain for an already-pending delivery.
func TestOutboundRedeliverGuardsPendingStatus(t *testing.T) {
	ctx := context.Background()
	db, jm := openOutboundSQLiteForUnitTest(t)

	out, err := NewOutbound(db, jobs.DialectSQLite, jm)
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := out.CreateEndpoint(ctx, EndpointInput{
		SubscriberID: "sub-guard",
		URL:          "https://guard.partner.example/hook",
		Secret:       "whsec_ok",
	}); err != nil {
		t.Fatal(err)
	}
	ds, err := out.Dispatch(ctx, "sub-guard", "order.paid", nil)
	if err != nil {
		t.Fatal(err)
	}

	countJobs := func() int {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tjo_jobs`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := countJobs()
	if err := out.Redeliver(ctx, ds[0].ID); err != nil {
		t.Fatalf("Redeliver(pending) = %v, want nil no-op", err)
	}
	if after := countJobs(); after != before {
		t.Fatalf("Redeliver on pending delivery enqueued duplicate job (%d -> %d)", before, after)
	}
}

// When recording a 2xx delivery outcome fails because the database is closed,
// deliverJob must return an error instead of silently completing the job.
func TestOutboundRecordSuccessErrorIsNotSwallowed(t *testing.T) {
	ctx := context.Background()
	db, jm := openOutboundSQLiteForUnitTest(t)

	var postCount atomic.Int32
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			postCount.Add(1)
			// Close DB mid-request to force the post-2xx UPDATE to fail.
			_ = db.Close()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       http.NoBody,
			}, nil
		}),
	}

	out, err := NewOutbound(db, jobs.DialectSQLite, jm, WithOutboundHTTPClient(client))
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	ep, err := out.CreateEndpoint(ctx, EndpointInput{
		SubscriberID: "sub-db-err",
		URL:          "https://ok.partner.example/hook",
		Secret:       "whsec_ok",
	})
	if err != nil {
		t.Fatal(err)
	}
	deliveries, err := out.Dispatch(ctx, "sub-db-err", "order.paid", nil)
	if err != nil {
		t.Fatal(err)
	}

	err = out.deliverJob(ctx, out.newDeliveryJob(deliveries[0].ID, ep.ID, "order.paid", 0))
	if err == nil {
		t.Fatalf("deliverJob returned nil when 2xx bookkeeping UPDATE failed; want error")
	}
	if postCount.Load() != 1 {
		t.Fatalf("expected 1 POST before bookkeeping retries, got %d", postCount.Load())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
