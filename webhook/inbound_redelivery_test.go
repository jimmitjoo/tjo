package webhook_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/webhook"
)

// settleWatch is the default queue with a seam where the worker settles a
// job. The worker settles after the handler has returned, so after
// processJob's deferred write has already set the stored event's status. A
// test that holds Fail here is in the window where the event is failed but
// its job still holds the unique key.
type settleWatch struct {
	*jobs.SQLQueue

	// settled gets the job's ID after each Complete or Fail has been written.
	settled chan string

	// failReached and failRelease, when set before Start, hold every Fail
	// before it is written: the job's ID goes to failReached, and Fail goes
	// on when failRelease is closed.
	failReached chan string
	failRelease chan struct{}
}

func (q *settleWatch) Complete(ctx context.Context, job *jobs.Job) error {
	err := q.SQLQueue.Complete(ctx, job)
	q.settled <- job.ID
	return err
}

func (q *settleWatch) Fail(ctx context.Context, job *jobs.Job, cause error) error {
	if q.failReached != nil {
		q.failReached <- job.ID
		<-q.failRelease
	}
	err := q.SQLQueue.Fail(ctx, job, cause)
	q.settled <- job.ID
	return err
}

const redeliveryProvider = "erp"

// redeliveryRig is one provider whose handler does what the test says, one
// run at a time: each run reports on started, then waits for its outcome.
type redeliveryRig struct {
	fx       *dbFixture
	in       *webhook.Inbound
	jm       *jobs.JobManager
	q        *settleWatch
	router   chi.Router
	now      time.Time
	calls    atomic.Int32
	started  chan string
	outcomes chan error
}

func newRedeliveryRig(t *testing.T, fx *dbFixture, holdFail bool) *redeliveryRig {
	t.Helper()
	ctx := context.Background()
	rig := &redeliveryRig{
		fx:       fx,
		now:      time.Now().UTC(),
		started:  make(chan string),
		outcomes: make(chan error),
		q:        &settleWatch{SQLQueue: fx.queue, settled: make(chan string, 16)},
	}
	if holdFail {
		rig.q.failReached = make(chan string)
		rig.q.failRelease = make(chan struct{})
	}

	cfg := jobs.DefaultManagerConfig()
	cfg.DefaultWorkers = 2
	cfg.MaxQueueSize = 0
	cfg.NewQueue = func(string) jobs.Queue { return rig.q }
	rig.jm = jobs.NewJobManager(cfg)
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rig.jm.Shutdown(stopCtx)
	})

	in, err := webhook.NewInbound(fx.db, fx.dialect, rig.jm, webhook.WithClock(func() time.Time { return rig.now }))
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	rig.in = in

	h, err := in.Handler(redeliveryProvider, webhook.HMACVerifier("sec"), func(ctx context.Context, ev *webhook.InboundEvent) error {
		rig.calls.Add(1)
		select {
		case rig.started <- ev.ID:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case err := <-rig.outcomes:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}, webhook.WithProviderMaxAttempts(1))
	if err != nil {
		t.Fatal(err)
	}
	rig.router = chi.NewRouter()
	rig.router.Post("/webhooks/erp", h.ServeHTTP)
	return rig
}

func (rig *redeliveryRig) start(t *testing.T) {
	t.Helper()
	if err := rig.jm.Start(); err != nil {
		t.Fatal(err)
	}
}

func (rig *redeliveryRig) stop(t *testing.T) {
	t.Helper()
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rig.jm.Shutdown(stopCtx); err != nil {
		t.Fatal(err)
	}
}

// send delivers evt_1, signed, through the router.
func (rig *redeliveryRig) send() *httptest.ResponseRecorder {
	body := []byte(`{"id":"evt_1","type":"order.paid"}`)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/erp", bytes.NewReader(body))
	req.Header.Set(webhook.EventIDHeader, "evt_1")
	req.Header.Set(webhook.SignatureHeader, webhook.Sign("evt_1", body, "sec", rig.now))
	rec := httptest.NewRecorder()
	rig.router.ServeHTTP(rec, req)
	return rec
}

func (rig *redeliveryRig) mustSend(t *testing.T, want int) *httptest.ResponseRecorder {
	t.Helper()
	rec := rig.send()
	if rec.Code != want {
		t.Fatalf("delivery answered %d %s, want %d", rec.Code, rec.Body.String(), want)
	}
	return rec
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(15 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

// run lets the next handler run start, end with outcome, and be settled.
func (rig *redeliveryRig) run(t *testing.T, outcome error) {
	t.Helper()
	receive(t, rig.started, "a handler run to start")
	rig.finish(t, outcome)
}

// finish ends the handler run that has started, and waits for its settle.
func (rig *redeliveryRig) finish(t *testing.T, outcome error) {
	t.Helper()
	select {
	case rig.outcomes <- outcome:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out handing a handler run its outcome")
	}
	receive(t, rig.q.settled, "the job to be settled")
}

func (rig *redeliveryRig) status(t *testing.T) webhook.InboundStatus {
	t.Helper()
	ev, err := rig.in.Recent(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(ev) != 1 {
		t.Fatalf("stored events = %d, want 1", len(ev))
	}
	return ev[0].Status
}

func (rig *redeliveryRig) wantStatus(t *testing.T, want webhook.InboundStatus) {
	t.Helper()
	if got := rig.status(t); got != want {
		t.Fatalf("stored event is %s, want %s", got, want)
	}
}

// jobs returns the unique_key_orig of every processing job, oldest first.
// unique_key_orig, not unique_key: the queue clears unique_key when a job
// ends, and keeps the original for Retry.
func (rig *redeliveryRig) jobs(t *testing.T) []string {
	t.Helper()
	rows, err := rig.fx.db.Query(`SELECT COALESCE(unique_key_orig, '') FROM tjo_jobs WHERE type = 'webhook.inbound.` + redeliveryProvider + `' ORDER BY created_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return keys
}

func (rig *redeliveryRig) wantJobs(t *testing.T, want int) {
	t.Helper()
	if got := len(rig.jobs(t)); got != want {
		t.Fatalf("processing jobs = %d, want %d", got, want)
	}
}

// failFirst delivers evt_1 and lets its only attempt fail and be settled.
func (rig *redeliveryRig) failFirst(t *testing.T) {
	t.Helper()
	rig.mustSend(t, http.StatusAccepted)
	rig.run(t, errors.New("downstream ERP 503"))
	rig.wantStatus(t, webhook.InboundStatusFailed)
}

func (rig *redeliveryRig) failedJobID(t *testing.T) string {
	t.Helper()
	failed, err := rig.q.Recent(context.Background(), jobs.JobStatusFailed, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(failed) != 1 {
		t.Fatalf("failed jobs = %d, want 1", len(failed))
	}
	return failed[0].ID
}

func want503(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("redelivery while a run is live answered %d %s, want 503", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("503 without Retry-After")
	}
}

// #337: a provider redelivers an event it never got a definitive answer for.
// Once the event's job had given up, the redelivery was answered 200
// duplicate and the handler never ran again: the event was lost unless
// someone pressed Retry in ops.
func TestInboundRedeliveryOfFailedEventRunsHandlerAgain(t *testing.T) {
	eachDB(t, func(t *testing.T, fx *dbFixture) {
		rig := newRedeliveryRig(t, fx, false)
		rig.start(t)
		rig.failFirst(t)

		rig.mustSend(t, http.StatusAccepted)
		rig.run(t, nil)

		rig.wantStatus(t, webhook.InboundStatusProcessed)
		if got := rig.calls.Load(); got != 2 {
			t.Fatalf("handler runs = %d, want 2", got)
		}
		rig.wantJobs(t, 2)
	})
}

// Two redeliveries of one failed event at once start one more run, not two:
// one wins the row back from failed, the other finds it pending.
func TestInboundConcurrentRedeliveriesOfFailedEventRunOnce(t *testing.T) {
	eachDB(t, func(t *testing.T, fx *dbFixture) {
		rig := newRedeliveryRig(t, fx, false)
		rig.start(t)
		rig.failFirst(t)

		codes := make([]int, 2)
		begin := make(chan struct{})
		var wg sync.WaitGroup
		for i := range codes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-begin
				codes[i] = rig.send().Code
			}()
		}
		close(begin)
		wg.Wait()
		slices.Sort(codes)
		if !slices.Equal(codes, []int{http.StatusOK, http.StatusAccepted}) {
			t.Fatalf("concurrent redeliveries answered %v, want one 200 and one 202", codes)
		}

		rig.run(t, nil)
		rig.wantStatus(t, webhook.InboundStatusProcessed)
		rig.wantJobs(t, 2)
		if got := rig.calls.Load(); got != 2 {
			t.Fatalf("handler runs = %d, want 2", got)
		}
	})
}

// An ops Retry has put the old job back while the event is still failed. A
// redelivery then wins the row but cannot enqueue: the retried job holds the
// event's unique key. It must not answer 202, or the event is lost if that
// job fails for good; it answers 503 and leaves the row failed, and the next
// redelivery after the job has ended re-arms the event.
func TestInboundRedeliveryDuringOpsRetry(t *testing.T) {
	t.Run("pending", func(t *testing.T) {
		eachDB(t, func(t *testing.T, fx *dbFixture) {
			rig := newRedeliveryRig(t, fx, false)
			rig.start(t)
			rig.failFirst(t)

			rig.stop(t)
			if err := rig.q.Retry(context.Background(), rig.failedJobID(t)); err != nil {
				t.Fatalf("ops Retry: %v", err)
			}
			want503(t, rig.send())
			rig.wantStatus(t, webhook.InboundStatusFailed)
			rig.wantJobs(t, 1)

			rig.start(t)
			rig.run(t, errors.New("still down"))
			rig.wantStatus(t, webhook.InboundStatusFailed)

			rig.mustSend(t, http.StatusAccepted)
			rig.run(t, nil)
			rig.wantStatus(t, webhook.InboundStatusProcessed)
			rig.wantJobs(t, 2)
			if got := rig.calls.Load(); got != 3 {
				t.Fatalf("handler runs = %d, want 3", got)
			}
		})
	})

	t.Run("running", func(t *testing.T) {
		eachDB(t, func(t *testing.T, fx *dbFixture) {
			rig := newRedeliveryRig(t, fx, false)
			rig.start(t)
			rig.failFirst(t)

			if err := rig.q.Retry(context.Background(), rig.failedJobID(t)); err != nil {
				t.Fatalf("ops Retry: %v", err)
			}
			receive(t, rig.started, "the retried job to start")
			want503(t, rig.send())
			rig.wantStatus(t, webhook.InboundStatusFailed)
			rig.wantJobs(t, 1)

			rig.finish(t, errors.New("still down"))
			rig.wantStatus(t, webhook.InboundStatusFailed)

			rig.mustSend(t, http.StatusAccepted)
			rig.run(t, nil)
			rig.wantStatus(t, webhook.InboundStatusProcessed)
			rig.wantJobs(t, 2)
			if got := rig.calls.Load(); got != 3 {
				t.Fatalf("handler runs = %d, want 3", got)
			}
		})
	})
}

// The round-2 window: processJob's defer marks the event failed before the
// worker settles the job and the queue releases its unique key. A redelivery
// in between wins the row but its enqueue is deduplicated by the dying job;
// answering 202 there left the event pending with no job once the dying job
// settled, and the provider stopped redelivering.
func TestInboundRedeliveryBetweenFailedRowAndJobSettle(t *testing.T) {
	eachDB(t, func(t *testing.T, fx *dbFixture) {
		rig := newRedeliveryRig(t, fx, true)
		rig.start(t)
		// Registered after the rig's own cleanup, so it runs before the
		// worker is shut down: a test that fails before the release below
		// does not leave Shutdown waiting out its timeout on the held Fail.
		var once sync.Once
		release := func() { once.Do(func() { close(rig.q.failRelease) }) }
		t.Cleanup(release)

		rig.mustSend(t, http.StatusAccepted)
		receive(t, rig.started, "the first run to start")
		select {
		case rig.outcomes <- errors.New("downstream ERP 503"):
		case <-time.After(15 * time.Second):
			t.Fatal("timed out failing the first run")
		}
		receive(t, rig.q.failReached, "the worker to settle the failure")

		rig.wantStatus(t, webhook.InboundStatusFailed)
		want503(t, rig.send())
		rig.wantStatus(t, webhook.InboundStatusFailed)
		rig.wantJobs(t, 1)

		release()
		receive(t, rig.q.settled, "the failure to be settled")

		rig.mustSend(t, http.StatusAccepted)
		rig.run(t, nil)
		rig.wantStatus(t, webhook.InboundStatusProcessed)
		rig.wantJobs(t, 2)
		if got := rig.calls.Load(); got != 2 {
			t.Fatalf("handler runs = %d, want 2", got)
		}
	})
}

// An ops Retry of the old job after a redelivery has re-armed the event is
// refused by the unique index: the new job holds the key. The event is queued
// already, and nothing runs twice.
func TestInboundOpsRetryAfterRedeliveryIsRefused(t *testing.T) {
	eachDB(t, func(t *testing.T, fx *dbFixture) {
		rig := newRedeliveryRig(t, fx, false)
		rig.start(t)
		rig.failFirst(t)
		oldJob := rig.failedJobID(t)

		rig.mustSend(t, http.StatusAccepted)
		receive(t, rig.started, "the re-armed run to start")
		if err := rig.q.Retry(context.Background(), oldJob); err == nil {
			t.Fatal("ops Retry of the old job succeeded while the re-armed job holds the key")
		}

		rig.finish(t, nil)
		rig.wantStatus(t, webhook.InboundStatusProcessed)
		rig.wantJobs(t, 2)
		if got := rig.calls.Load(); got != 2 {
			t.Fatalf("handler runs = %d, want 2", got)
		}
	})
}

// A processed or pending event is not run again by a redelivery: 200
// duplicate, and no job.
func TestInboundRedeliveryOfProcessedOrPendingEventIsDuplicate(t *testing.T) {
	t.Run("processed", func(t *testing.T) {
		eachDB(t, func(t *testing.T, fx *dbFixture) {
			rig := newRedeliveryRig(t, fx, false)
			rig.start(t)
			rig.mustSend(t, http.StatusAccepted)
			rig.run(t, nil)

			rig.mustSend(t, http.StatusOK)
			rig.wantStatus(t, webhook.InboundStatusProcessed)
			rig.wantJobs(t, 1)
		})
	})

	t.Run("pending", func(t *testing.T) {
		eachDB(t, func(t *testing.T, fx *dbFixture) {
			rig := newRedeliveryRig(t, fx, false)
			rig.mustSend(t, http.StatusAccepted)

			rig.mustSend(t, http.StatusOK)
			rig.wantStatus(t, webhook.InboundStatusPending)
			rig.wantJobs(t, 1)
		})
	})
}

// A worker that lost its lease finishes after another worker has processed
// the event. Its failure must not turn the processed row back to failed:
// with #337 the next redelivery would then run an event that was handled.
// The other worker's success is written here by hand, while the first run
// is still in its handler.
func TestInboundLateFailureDoesNotUndoProcessed(t *testing.T) {
	eachDB(t, func(t *testing.T, fx *dbFixture) {
		rig := newRedeliveryRig(t, fx, false)
		rig.start(t)

		rig.mustSend(t, http.StatusAccepted)
		receive(t, rig.started, "the run to start")
		if _, err := fx.db.Exec(`UPDATE tjo_inbound_webhooks SET status = 'processed'`); err != nil {
			t.Fatal(err)
		}
		rig.finish(t, errors.New("lease lost: context canceled"))

		rig.wantStatus(t, webhook.InboundStatusProcessed)
		rig.mustSend(t, http.StatusOK)
		rig.wantJobs(t, 1)
	})
}

// Every processing job, from a new delivery or a re-arm, carries the event's
// unique key: that is what keeps a redelivery and an ops Retry from running
// the event twice at once.
func TestInboundProcessingJobsCarryTheEventsUniqueKey(t *testing.T) {
	eachDB(t, func(t *testing.T, fx *dbFixture) {
		rig := newRedeliveryRig(t, fx, false)
		rig.start(t)

		var accepted struct{ ID string }
		if err := json.Unmarshal(rig.mustSend(t, http.StatusAccepted).Body.Bytes(), &accepted); err != nil {
			t.Fatal(err)
		}
		rig.run(t, errors.New("downstream ERP 503"))
		var rearmed struct{ ID string }
		if err := json.Unmarshal(rig.mustSend(t, http.StatusAccepted).Body.Bytes(), &rearmed); err != nil {
			t.Fatal(err)
		}
		if rearmed.ID != accepted.ID {
			t.Fatalf("re-armed 202 id = %q, want the stored event's %q", rearmed.ID, accepted.ID)
		}
		rig.run(t, nil)

		want := "webhook-inbound:" + accepted.ID
		if got := rig.jobs(t); !slices.Equal(got, []string{want, want}) {
			t.Fatalf("job unique keys = %q, want two of %q", got, want)
		}
	})
}
