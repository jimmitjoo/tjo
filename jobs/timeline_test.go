package jobs

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The four tests below walk a crash and a restart, one segment of the timeline
// each: a claim made before the old process's last sweep, one made between
// that sweep and the crash, what happens while nothing is running, and what
// the new process does once it is up.
//
// A process here is an SQLQueue: it has the only state a process keeps about
// the queue, which is when it last swept. A crash is that value never being
// used again, with no settle and no release. Time is a clock the test moves.
//
// What they pin down between them:
//
//   - Whether a claim is dead is decided per row, by how long ago it was made
//     or last extended. Not by whether a sweep has seen it, not by when the
//     last sweep was, and not by whether it predates the process looking at
//     it: a claim older than this process may belong to a worker in another
//     instance that is alive and extending it.
//   - When a process sweeps is decided by its own start. A new process sweeps
//     with its first claim, however recently the process before it did, and
//     so does not sit out an interval measured from a sweep it never made.

// timeline is a database and a clock, with processes started on it.
type timeline struct {
	t     *testing.T
	db    *SQLQueue // the queue the test database came with: the first process
	clock time.Time
}

func newTimeline(t *testing.T, q *SQLQueue) *timeline {
	tl := &timeline{t: t, db: q, clock: time.Now().UTC().Truncate(time.Second)}
	q.LockTimeout = 5 * time.Minute
	q.now = func() time.Time { return tl.clock }
	return tl
}

// start is a process coming up on the same database: it knows nothing of any
// sweep made before it.
func (tl *timeline) start() *SQLQueue {
	q := NewSQLQueue(tl.db.db, tl.db.name, tl.db.dialect)
	q.LockTimeout = tl.db.LockTimeout
	q.now = tl.db.now
	return q
}

func (tl *timeline) advance(d time.Duration) { tl.clock = tl.clock.Add(d) }

// push enqueues a job stamped with the timeline's clock.
func (tl *timeline) push(q *SQLQueue, name string) *Job {
	tl.t.Helper()
	job := NewJob(name, q.name, nil)
	job.CreatedAt, job.UpdatedAt = tl.clock, tl.clock
	if err := q.Push(job); err != nil {
		tl.t.Fatal(err)
	}
	return job
}

func (tl *timeline) claim(q *SQLQueue, what string) *Job {
	tl.t.Helper()
	job, err := q.TryPop(context.Background(), "w")
	if err != nil {
		tl.t.Fatalf("%s: %v", what, err)
	}
	return job
}

func (tl *timeline) nothingToClaim(q *SQLQueue, what string) {
	tl.t.Helper()
	if job, err := q.TryPop(context.Background(), "w"); !errors.Is(err, ErrNoJob) {
		tl.t.Fatalf("%s: got %+v, %v", what, job, err)
	}
}

// Segment one: the job was claimed before the old process's last sweep.
//
// That sweep saw the claim and left it, rightly. The claim is no more alive
// for having been seen, and no more dead for predating the sweep or the new
// process: it expires LockTimeout after it was made.
func TestTimelineAClaimMadeBeforeTheLastSweep(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		tl := newTimeline(t, q)
		old := q

		job := tl.push(old, "payout")
		lost := tl.claim(old, "the old process claims the job") // T+0

		tl.advance(20 * time.Second)
		tl.nothingToClaim(old, "the old process polls again, which sweeps") // T+20s, its last sweep
		if status, _, lockedBy := lockOf(t, q, job.ID); status != "running" || lockedBy.String != lost.lease {
			t.Fatalf("the sweep disturbed a claim 20 s old: %s, held by %q", status, lockedBy.String)
		}

		tl.advance(10 * time.Second) // T+30s: the old process dies
		tl.advance(10 * time.Second) // T+40s: the new one is up
		restarted := tl.start()
		tl.nothingToClaim(restarted, "the new process took a claim 40 s old because it predates it")

		tl.advance(4*time.Minute + 19*time.Second) // T+4m59s
		tl.nothingToClaim(restarted, "the claim was taken before it expired")

		// Expired at T+5m, and back in the queue by the next sweep after that.
		tl.advance(maxSweepEvery)
		recovered := tl.claim(restarted, "the claim has expired and the job was not recovered")
		if recovered.ID != job.ID || recovered.Attempts != 2 {
			t.Errorf("recovered %s at attempt %d, want %s at attempt 2", recovered.ID, recovered.Attempts, job.ID)
		}

		// The old worker, if it was only slow and not dead, writes nothing.
		if err := old.Complete(context.Background(), lost); !errors.Is(err, ErrLeaseLost) {
			t.Errorf("the old process's late Complete returned %v, want ErrLeaseLost", err)
		}
		if status, _, lockedBy := lockOf(t, q, job.ID); status != "running" || lockedBy.String != recovered.lease {
			t.Errorf("row is %s, held by %q; want running, held by the new process", status, lockedBy.String)
		}
	})
}

// Segment two: the job was claimed after the old process's last sweep and
// before it died, so no sweep by anyone has ever seen the claim.
//
// Recovery cannot depend on having seen it. A scheme that recovers what a
// sweep had recorded as claimed would lose exactly these.
func TestTimelineAClaimMadeBetweenTheLastSweepAndTheCrash(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		tl := newTimeline(t, q)
		old := q

		tl.nothingToClaim(old, "the old process polls an empty queue, which sweeps") // T+0, its last sweep

		tl.advance(5 * time.Second)
		job := tl.push(old, "payout")
		tl.claim(old, "the old process claims the job") // T+5s, no sweep due

		tl.advance(time.Second) // T+6s: the old process dies
		tl.advance(4 * time.Second)
		restarted := tl.start() // T+10s
		tl.nothingToClaim(restarted, "the new process took a claim 5 s old")

		tl.advance(4*time.Minute + 54*time.Second) // T+5m04s, 4m59s after the claim
		tl.nothingToClaim(restarted, "the claim was taken before it expired")

		tl.advance(maxSweepEvery) // expired, and a sweep is due
		recovered := tl.claim(restarted, "a claim no sweep had ever seen was not recovered")
		if recovered.ID != job.ID || recovered.Attempts != 2 {
			t.Errorf("recovered %s at attempt %d, want %s at attempt 2", recovered.ID, recovered.Attempts, job.ID)
		}
	})
}

// Segment three: nothing is running. Claims expire, delayed jobs come due and
// other programs enqueue, and nobody is there to notice any of it.
//
// All of it has to be picked up by the new process's first claims, at once.
// In particular the new process must not wait out a sweep interval counted
// from the old process's last sweep: here that sweep was two seconds before
// the restart.
func TestTimelineWhatHappenedWhileNothingWasRunning(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		tl := newTimeline(t, q)
		old := q

		abandoned := tl.push(old, "abandoned")
		tl.claim(old, "the old process claims a job") // T+0

		tl.advance(time.Second)
		delayed := NewJob("delayed", q.name, nil).WithScheduledAt(tl.clock.Add(10 * time.Minute))
		delayed.CreatedAt = tl.clock
		if err := old.Push(delayed); err != nil {
			t.Fatal(err)
		}

		// The old process keeps polling until just short of the claim's expiry,
		// and dies. Its last sweep is at T+4m58s.
		tl.advance(4*time.Minute + 57*time.Second)
		tl.nothingToClaim(old, "the old process's last poll")

		// Down from T+4m59s. The claim expires at T+5m, with nobody watching.
		tl.advance(2 * time.Second) // T+5m00s: two seconds after that last sweep
		restarted := tl.start()
		tl.advance(time.Second)

		first := tl.claim(restarted, "a claim that expired during the downtime was not recovered by the first claim after it")
		if first.ID != abandoned.ID || first.Attempts != 2 {
			t.Errorf("claimed %s at attempt %d, want the abandoned job at attempt 2", first.ID, first.Attempts)
		}
		tl.nothingToClaim(restarted, "the delayed job was claimed nine minutes early")

		// A longer outage: down again, for an hour.
		tl.advance(30 * time.Minute)
		enqueued := tl.push(tl.start(), "enqueued-by-another-program")
		tl.advance(30 * time.Minute)

		again := tl.start()
		got := map[string]bool{}
		for _, what := range []string{"first", "second", "third"} {
			got[tl.claim(again, "the "+what+" of three jobs waiting after the outage was not claimable").ID] = true
		}
		// The job claimed before the outage and never settled has expired too.
		for name, id := range map[string]string{"abandoned": abandoned.ID, "delayed": delayed.ID, "enqueued": enqueued.ID} {
			if !got[id] {
				t.Errorf("the %s job was not among the first claims after the outage", name)
			}
		}
	})
}

// Segment four: the new process is up and working, next to an instance that
// never went down.
//
// A claim made before this process started is not thereby a dead one. The
// other instance's worker is extending its claim, and a restart that took
// everything claimed before it started would run that job twice. Nor may the
// new process's own sweeps touch what it has just claimed.
func TestTimelineAfterTheRestartNextToALiveInstance(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		tl := newTimeline(t, q)
		ctx := context.Background()
		neighbour := q

		theirs := tl.push(neighbour, "theirs")
		held := tl.claim(neighbour, "the other instance claims its job") // T+0
		extend := func() {
			t.Helper()
			if err := neighbour.Extend(ctx, held); err != nil {
				t.Fatalf("the other instance lost a claim it was extending: %v", err)
			}
		}

		tl.advance(100 * time.Second)
		extend()
		tl.advance(100 * time.Second)
		extend() // T+200s

		// This process starts when their claim is 4m50s old and was last
		// extended 90 s ago.
		tl.advance(90 * time.Second) // T+290s
		restarted := tl.start()
		tl.nothingToClaim(restarted, "the new process took a job the other instance is running")

		mine := tl.push(restarted, "mine")
		own := tl.claim(restarted, "the new process claims a job of its own")
		if own.ID != mine.ID {
			t.Fatalf("claimed %s, want the new job", own.ID)
		}

		// Ten more minutes of both working: each extends, each polls and sweeps.
		for i := 0; i < 6; i++ {
			tl.advance(10 * time.Second)
			extend()
			tl.advance(90 * time.Second)
			if err := restarted.Extend(ctx, own); err != nil {
				t.Fatalf("the new process lost its own claim: %v", err)
			}
			tl.nothingToClaim(restarted, "a held job was handed out again")
			tl.nothingToClaim(neighbour, "a held job was handed out again")
		}

		if err := neighbour.Complete(ctx, held); err != nil {
			t.Errorf("the other instance could not complete the job it held throughout: %v", err)
		}
		if err := restarted.Complete(ctx, own); err != nil {
			t.Errorf("the new process could not complete its own job: %v", err)
		}
		if _, attempts, _ := lockOf(t, q, theirs.ID); attempts != 1 {
			t.Errorf("the other instance's job has %d attempts, want 1", attempts)
		}
	})
}
