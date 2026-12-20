package gdpr_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/filesystems/memfs"
	"github.com/jimmitjoo/tjo/gdpr"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
)

// queue records what was enqueued, and handlers what was registered.
type queue struct {
	mu       sync.Mutex
	enqueued []*jobs.Job
	handlers map[string]jobs.JobHandlerFunc
}

func (q *queue) Enqueue(j *jobs.Job) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.enqueued = append(q.enqueued, j)
	return nil
}

func (q *queue) RegisterHandlerFunc(jobType string, h jobs.JobHandlerFunc) {
	if q.handlers == nil {
		q.handlers = map[string]jobs.JobHandlerFunc{}
	}
	q.handlers[jobType] = h
}

// run delivers the last enqueued job to its handler, as a worker would.
func (q *queue) run(t *testing.T) error {
	t.Helper()
	q.mu.Lock()
	j := q.enqueued[len(q.enqueued)-1]
	q.mu.Unlock()
	h := q.handlers[j.Type]
	if h == nil {
		t.Fatalf("no handler for %s", j.Type)
	}
	return h(context.Background(), j)
}

// counting is a source that counts its calls and can be made to fail.
// Export call n announces itself on started and, if hold[n] is set, waits
// for it to be closed.
type counting struct {
	exports, erasures atomic.Int32
	fail              atomic.Bool
	seen              atomic.Value // the last Subject
	pseudonym         atomic.Value // what Pseudonym said in the last Erase
	hold              map[int32]chan struct{}
	started           chan int32
}

func (c *counting) Name() string { return "notes" }

func (c *counting) Export(_ context.Context, s gdpr.Subject) (any, error) {
	n := c.exports.Add(1)
	c.seen.Store(s)
	if c.started != nil {
		c.started <- n
	}
	if h := c.hold[n]; h != nil {
		<-h
	}
	if c.fail.Load() {
		return nil, errors.New("source down")
	}
	return []string{"note of " + s.ID}, nil
}

func (c *counting) Erase(ctx context.Context, s gdpr.Subject) error {
	c.erasures.Add(1)
	c.seen.Store(s)
	c.pseudonym.Store(gdpr.Pseudonym(ctx))
	if c.fail.Load() {
		return errors.New("source down")
	}
	return nil
}

type setup struct {
	dialect jobs.Dialect
	db      *sql.DB
	req     *gdpr.Requests
	src     *counting
	storage *memfs.FS
	q       *queue
	jobs    *gdpr.Jobs
	now     *atomic.Int64 // unix ms
}

func eachJobs(t *testing.T, fn func(t *testing.T, s setup)) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		req, err := gdpr.NewRequests(db, dialects[e.Kind])
		if err != nil {
			t.Fatal(err)
		}
		now := &atomic.Int64{}
		now.Store(time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC).UnixMilli())
		req.SetClock(func() time.Time { return time.UnixMilli(now.Load()) })
		if err := req.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		src := &counting{}
		reg := gdpr.NewRegistry()
		if err := reg.Register(src); err != nil {
			t.Fatal(err)
		}
		storage := memfs.New()
		j := &gdpr.Jobs{
			Registry: reg, Requests: req, Storage: storage,
			Resolve: func(_ context.Context, id string) (gdpr.Subject, error) {
				return gdpr.Subject{ID: id, Email: "user-" + id + "@example.com"}, nil
			},
		}
		q := &queue{}
		j.Register(q)
		fn(t, setup{dialect: dialects[e.Kind], db: db, req: req, src: src, storage: storage, q: q, jobs: j, now: now})
	})
}

// An export request is a row and a job whose payload is the request's ID
// only. Run, it writes the ZIP to storage under a key made from that ID,
// and the row says done and where.
func TestAnExportRequestRunsAsAJob(t *testing.T) {
	eachJobs(t, func(t *testing.T, s setup) {
		ctx := context.Background()
		id, err := s.jobs.Request(ctx, s.q, gdpr.KindExport, "42")
		if err != nil {
			t.Fatal(err)
		}
		if len(s.q.enqueued) != 1 || s.q.enqueued[0].Type != gdpr.JobExport {
			t.Fatalf("enqueued %+v", s.q.enqueued)
		}
		if p := s.q.enqueued[0].Payload; len(p) != 1 || p["request_id"] != id {
			t.Errorf("payload %v, want only the request ID", p)
		}
		if r, err := s.req.Get(ctx, id); err != nil || r.Status != gdpr.StatusRequested || r.SubjectID != "42" {
			t.Fatalf("request before the job ran: %+v %v", r, err)
		}

		if err := s.q.run(t); err != nil {
			t.Fatal(err)
		}
		r, err := s.req.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if r.Status != gdpr.StatusDone || r.ExportKey != "gdpr-exports/"+id+".zip" || r.CompletedAt.IsZero() {
			t.Errorf("request after the job ran: %+v", r)
		}
		zipped := s.storage.File(r.ExportKey)
		if files := readZip(t, zipped); !strings.Contains(string(files["notes.json"]), "note of 42") {
			t.Errorf("the stored export: %v", files)
		}
		if got := s.src.seen.Load().(gdpr.Subject); got.Email != "user-42@example.com" {
			t.Errorf("the source saw %+v; Resolve gives the email when the job runs", got)
		}
		if len(id) != 32 {
			t.Errorf("request ID %q is not 128 random bits in hex", id)
		}
	})
}

// A job delivered again after it is done does nothing more.
func TestADoneRequestDeliveredAgainIsANoOp(t *testing.T) {
	eachJobs(t, func(t *testing.T, s setup) {
		if _, err := s.jobs.Request(context.Background(), s.q, gdpr.KindErase, "42"); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := s.q.run(t); err != nil {
				t.Fatal(err)
			}
		}
		if n := s.src.erasures.Load(); n != 1 {
			t.Errorf("erased %d times", n)
		}
	})
}

// A failure leaves the request failed with the error, and the job's retry
// runs it again and writes the same key.
func TestAFailedRequestIsRetried(t *testing.T) {
	eachJobs(t, func(t *testing.T, s setup) {
		ctx := context.Background()
		id, err := s.jobs.Request(ctx, s.q, gdpr.KindExport, "42")
		if err != nil {
			t.Fatal(err)
		}
		s.src.fail.Store(true)
		if err := s.q.run(t); err == nil {
			t.Fatal("the job succeeded with its source down")
		}
		if r, _ := s.req.Get(ctx, id); r.Status != gdpr.StatusFailed || !strings.Contains(r.Error, "source down") {
			t.Errorf("request after a failure: %+v", r)
		}
		if keys := s.storage.Keys(); len(keys) != 0 {
			t.Errorf("a failed export stored %v", keys)
		}
		s.src.fail.Store(false)
		if err := s.q.run(t); err != nil {
			t.Fatal(err)
		}
		if r, _ := s.req.Get(ctx, id); r.Status != gdpr.StatusDone || r.Error != "" {
			t.Errorf("request after the retry: %+v", r)
		}
		if keys := s.storage.Keys(); len(keys) != 1 || keys[0] != "gdpr-exports/"+id+".zip" {
			t.Errorf("stored %v", keys)
		}
	})
}

// Two deliveries of one job at once: one runs it, and the other does
// nothing. A worker that died mid-run leaves the request running; after
// the lease it can be claimed again.
func TestOneDeliveryRunsARequestAtATime(t *testing.T) {
	eachJobs(t, func(t *testing.T, s setup) {
		ctx := context.Background()
		id, err := s.jobs.Request(ctx, s.q, gdpr.KindExport, "42")
		if err != nil {
			t.Fatal(err)
		}
		release := make(chan struct{})
		s.src.hold = map[int32]chan struct{}{1: release}
		s.src.started = make(chan int32, 4)
		first := make(chan error, 1)
		go func() { first <- s.q.run(t) }()
		<-s.src.started
		if err := s.q.run(t); err != nil {
			t.Errorf("the second delivery: %v", err)
		}
		if n := s.src.exports.Load(); n != 1 {
			t.Errorf("exported %d times at once", n)
		}
		close(release)
		if err := <-first; err != nil {
			t.Fatal(err)
		}

		// A request stuck running, as a dead worker leaves it.
		id2, err := s.jobs.Request(ctx, s.q, gdpr.KindExport, "43")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(rebind(s, `UPDATE tjo_gdpr_requests SET status = 'running', claimed_at = ? WHERE id = ?`), s.now.Load(), id2); err != nil {
			t.Fatal(err)
		}
		if err := s.q.run(t); err != nil {
			t.Fatal(err)
		}
		if r, _ := s.req.Get(ctx, id2); r.Status != gdpr.StatusRunning {
			t.Fatalf("a request within its lease was claimed: %+v", r)
		}
		s.now.Add((16 * time.Minute).Milliseconds())
		if err := s.q.run(t); err != nil {
			t.Fatal(err)
		}
		if r, _ := s.req.Get(ctx, id2); r.Status != gdpr.StatusDone {
			t.Errorf("a request past its lease was not claimed: %+v", r)
		}
		_ = id
	})
}

func rebind(s setup, q string) string {
	if s.dialect != jobs.DialectPostgres {
		return q
	}
	n := 0
	var b strings.Builder
	for _, c := range q {
		if c == '?' {
			n++
			b.WriteString(fmt.Sprintf("$%d", n))
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

// Request refuses what it cannot run: an unknown kind or no subject.
func TestARequestNeedsAKindAndASubject(t *testing.T) {
	eachJobs(t, func(t *testing.T, s setup) {
		ctx := context.Background()
		if _, err := s.jobs.Request(ctx, s.q, "delete-everything", "42"); err == nil {
			t.Error("Request accepted an unknown kind")
		}
		if _, err := s.jobs.Request(ctx, s.q, gdpr.KindErase, ""); err == nil {
			t.Error("Request accepted no subject")
		}
		if len(s.q.enqueued) != 0 {
			t.Errorf("enqueued %d jobs", len(s.q.enqueued))
		}
	})
}

type failingQueue struct{ err error }

func (q failingQueue) Enqueue(*jobs.Job) error { return q.err }

// A request whose job cannot be enqueued is recorded as failed, with why,
// not left requested for a job that never comes.
func TestARequestThatCannotBeEnqueuedIsFailed(t *testing.T) {
	eachJobs(t, func(t *testing.T, s setup) {
		ctx := context.Background()
		if _, err := s.jobs.Request(ctx, failingQueue{errors.New("queue down")}, gdpr.KindExport, "99"); err == nil {
			t.Fatal("Request succeeded with the queue down")
		}
		var status, why string
		if err := s.db.QueryRow(rebind(s, `SELECT status, error FROM tjo_gdpr_requests WHERE subject_id = ?`), "99").Scan(&status, &why); err != nil {
			t.Fatal(err)
		}
		if status != gdpr.StatusFailed || !strings.Contains(why, "queue down") {
			t.Errorf("request = %s %q, want failed with the queue's error", status, why)
		}
	})
}

// A worker that stalled past its lease, and whose request another delivery
// took over, cannot write its outcome over the new owner's: its finish
// matches nothing and says so, and the new owner's export is recorded.
func TestAStaleWorkerCannotOverwriteTheNewOwner(t *testing.T) {
	eachJobs(t, func(t *testing.T, s setup) {
		ctx := context.Background()
		id, err := s.jobs.Request(ctx, s.q, gdpr.KindExport, "42")
		if err != nil {
			t.Fatal(err)
		}
		stale, fresh := make(chan struct{}), make(chan struct{})
		s.src.hold = map[int32]chan struct{}{1: stale, 2: fresh}
		s.src.started = make(chan int32, 4)

		first := make(chan error, 1)
		go func() { first <- s.q.run(t) }() // worker 1 claims and stalls
		<-s.src.started
		s.now.Add((16 * time.Minute).Milliseconds())
		second := make(chan error, 1)
		go func() { second <- s.q.run(t) }() // worker 2 takes the lease over
		<-s.src.started

		s.src.fail.Store(true) // worker 1 wakes up and fails
		close(stale)
		if err := <-first; !errors.Is(err, gdpr.ErrLostClaim) {
			t.Errorf("the stale worker: %v, want ErrLostClaim", err)
		}
		if r, _ := s.req.Get(ctx, id); r.Status != gdpr.StatusRunning {
			t.Fatalf("the stale worker overwrote the new owner: %+v", r)
		}

		s.src.fail.Store(false) // worker 2 completes
		close(fresh)
		if err := <-second; err != nil {
			t.Fatal(err)
		}
		if r, _ := s.req.Get(ctx, id); r.Status != gdpr.StatusDone || r.ExportKey == "" || r.Error != "" {
			t.Errorf("after the new owner finished: %+v", r)
		}
	})
}

// A source that keeps a record under a pseudonym gets one from the request:
// "erased:<request id>", the same on a retry, and only the request row can
// tell who it was.
func TestAnErasureJobGivesItsSourcesThePseudonym(t *testing.T) {
	eachJobs(t, func(t *testing.T, s setup) {
		id, err := s.jobs.Request(context.Background(), s.q, gdpr.KindErase, "42")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.q.run(t); err != nil {
			t.Fatal(err)
		}
		if got := s.src.pseudonym.Load(); got != "erased:"+id {
			t.Errorf("Pseudonym = %v, want erased:%s", got, id)
		}
	})
	if got := gdpr.Pseudonym(context.Background()); got != "erased" {
		t.Errorf("Pseudonym outside a request = %q, want erased", got)
	}
}
