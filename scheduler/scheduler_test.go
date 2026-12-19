package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	_ "github.com/go-sql-driver/mysql"
	"github.com/gomodule/redigo/redis"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jimmitjoo/tjo/cache"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
	_ "modernc.org/sqlite"
)

func eachSharedCache(t *testing.T, fn func(t *testing.T, c cache.Cache)) {
	t.Helper()
	eachSharedCacheIn(t, false, fn)
}

// eachSharedCacheIn is eachSharedCache, with each backend's run in a synctest
// bubble when bubble is set: timers, sleeps and the cache's clock then keep the
// bubble's time, which stands still while a goroutine waits on the database,
// so a TTL is not used up by a slow round trip on a loaded machine (#292).
// The miniredis server runs outside the bubble: a goroutine waiting in Accept
// would keep the bubble's clock from ever moving.
func eachSharedCacheIn(t *testing.T, bubble bool, fn func(t *testing.T, c cache.Cache)) {
	t.Helper()
	run := func(t *testing.T, body func(t *testing.T)) {
		if bubble {
			synctest.Test(t, body)
		} else {
			body(t)
		}
	}

	t.Run("sqlite", func(t *testing.T) {
		dir := t.TempDir()
		run(t, func(t *testing.T) {
			dsn := "file:" + filepath.Join(dir, "sched.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
			db, err := sql.Open("sqlite", dsn)
			if err != nil {
				t.Fatal(err)
			}
			db.SetMaxOpenConns(1)
			t.Cleanup(func() { _ = db.Close() })

			c := cache.NewSQLCache(db, cache.DialectSQLite, "sched_sqlite:")
			if err := c.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			fn(t, c)
		})
	})

	t.Run("redis", func(t *testing.T) {
		mr, err := miniredis.Run()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(mr.Close)

		run(t, func(t *testing.T) {
			pool := &redis.Pool{
				MaxIdle: 10,
				Dial: func() (redis.Conn, error) {
					return redis.Dial("tcp", mr.Addr())
				},
			}
			t.Cleanup(func() { _ = pool.Close() })

			fn(t, &cache.RedisCache{Conn: pool, Prefix: "sched_redis:"})
		})
	})

	for _, srv := range []struct {
		name, env, driver string
		dialect           cache.Dialect
	}{
		{"postgres", "TJO_TEST_POSTGRES_DSN", "pgx", cache.DialectPostgres},
		{"mysql", "TJO_TEST_MYSQL_DSN", "mysql", cache.DialectMySQL},
		{"mariadb", "TJO_TEST_MARIADB_DSN", "mysql", cache.DialectMySQL},
	} {
		dsn := os.Getenv(srv.env)
		if dsn == "" {
			continue
		}
		t.Run(srv.name, func(t *testing.T) {
			// Made outside the bubble: what the first connection initialises
			// for the process (the resolver's state) has to belong to none.
			own := testdb.Isolate(t, srv.driver, dsn)
			run(t, func(t *testing.T) {
				db, err := sql.Open(srv.driver, own)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				c := cache.NewSQLCache(db, srv.dialect, "sched_"+srv.name+":")
				if err := c.Migrate(context.Background()); err != nil {
					t.Fatal(err)
				}
				fn(t, c)
			})
		})
	}
}

func TestOnOneInstanceRunsOncePerTickAcrossTwoInstances(t *testing.T) {
	eachSharedCache(t, func(t *testing.T, shared cache.Cache) {
		base := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)

		// Instance A and Instance B share one cache backend, with 150 ms clock
		// skew between them. A fast task finishes on A before B even fires, and
		// tick-slot fencing must still prevent B from running the same tick.
		var runs atomic.Int32
		task := func(context.Context) error {
			runs.Add(1)
			return nil
		}

		sA := New(WithCache(shared), WithClock(func() time.Time { return base }))
		sB := New(WithCache(shared), WithClock(func() time.Time { return base.Add(150 * time.Millisecond) }))

		if err := sA.Add("nightly-report", "0 2 * * *", task, OnOneInstance()); err != nil {
			t.Fatal(err)
		}
		if err := sB.Add("nightly-report", "0 2 * * *", task, OnOneInstance()); err != nil {
			t.Fatal(err)
		}

		// Simulate 3 consecutive daily ticks fired concurrently and with skew.
		for day := 0; day < 3; day++ {
			slot := base.AddDate(0, 0, day)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				sA.execute(context.Background(), sA.entries["nightly-report"], slot)
			}()
			go func() {
				defer wg.Done()
				// Even arriving after A already finished, B sees the slot claimed.
				time.Sleep(15 * time.Millisecond)
				sB.execute(context.Background(), sB.entries["nightly-report"], slot)
			}()
			wg.Wait()
		}

		if got := runs.Load(); got != 3 {
			t.Fatalf("OnOneInstance task ran %d times across 3 ticks on 2 instances, want 3", got)
		}
	})
}

func TestOnOneInstanceLiveTwoInstancesRunOncePerTick(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "live.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	shared := cache.NewSQLCache(db, cache.DialectSQLite, "live:")
	if err := shared.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		perSec   = map[int64]int{}
		totalRun atomic.Int32
	)
	task := func(context.Context) error {
		totalRun.Add(1)
		sec := time.Now().UTC().Unix()
		mu.Lock()
		perSec[sec]++
		mu.Unlock()
		return nil
	}

	sA := New(WithCache(shared), WithSeconds())
	sB := New(WithCache(shared), WithSeconds())
	if err := sA.Add("heartbeat", "* * * * * *", task, OnOneInstance()); err != nil {
		t.Fatal(err)
	}
	if err := sB.Add("heartbeat", "* * * * * *", task, OnOneInstance()); err != nil {
		t.Fatal(err)
	}

	sA.Start()
	sB.Start()

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && totalRun.Load() < 2 {
		time.Sleep(25 * time.Millisecond)
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = sA.Stop(stopCtx)
	_ = sB.Stop(stopCtx)

	if got := totalRun.Load(); got < 2 {
		t.Fatalf("expected at least 2 live ticks, got %d", got)
	}
	mu.Lock()
	defer mu.Unlock()
	for sec, count := range perSec {
		if count > 1 {
			t.Errorf("second %d ran %d times across 2 instances, want 1", sec, count)
		}
	}
}

type nonLockingCache struct{}

func (nonLockingCache) Has(context.Context, string) (bool, error)         { return false, nil }
func (nonLockingCache) Get(context.Context, string) (any, error)          { return nil, cache.ErrNotFound }
func (nonLockingCache) Set(context.Context, string, any, ...int) error    { return nil }
func (nonLockingCache) Forget(context.Context, string) error              { return nil }
func (nonLockingCache) EmptyByMatch(context.Context, string) error        { return nil }
func (nonLockingCache) Flush(context.Context) error                       { return nil }

func TestOnOneInstanceFailsClosedWithoutLocker(t *testing.T) {
	// Neither a nil cache nor a cache without cache.Locker may silently accept
	// OnOneInstance.
	for _, s := range []*Scheduler{
		New(),
		New(WithCache(nonLockingCache{})),
	} {
		err := s.Add("nightly", "0 2 * * *", func(context.Context) error { return nil }, OnOneInstance())
		if !errors.Is(err, ErrNoLocker) {
			t.Fatalf("Add(OnOneInstance) without locker = %v, want ErrNoLocker", err)
		}
	}
}

func TestWithoutOverlappingPreventsConcurrentRunAndExtendsLock(t *testing.T) {
	eachSharedCacheIn(t, true, func(t *testing.T, shared cache.Cache) {
		var (
			running atomic.Int32
			peak    atomic.Int32
			runs    atomic.Int32
		)
		started := make(chan struct{}, 1)
		release := make(chan struct{})

		var lost atomic.Int32
		slowTask := func(ctx context.Context) error {
			n := runs.Add(1)
			cur := running.Add(1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}
			defer running.Add(-1)

			// Only the first run waits. A run that slipped past the overlap
			// guard returns at once, so the assertions below report it
			// instead of the test hanging until its deadline.
			if n > 1 {
				return nil
			}
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-ctx.Done():
				lost.Add(1)
				<-release
			}
			return nil
		}

		// The task outlives the overlap TTL by half again, so only automatic
		// lock extension keeps Instance B out until A finishes. The TTL is on
		// the bubble's clock, which does not move while a round trip to the
		// database is under way: in real time one slow extend on a loaded CI
		// runner used up the renewal window, at 120ms and again at 600ms
		// (#292).
		const ttl = 600 * time.Millisecond
		sA := New(WithCache(shared), WithOverlapTTL(ttl))
		sB := New(WithCache(shared), WithOverlapTTL(ttl))

		if err := sA.Add("reindex", "* * * * *", slowTask, WithoutOverlapping()); err != nil {
			t.Fatal(err)
		}
		if err := sB.Add("reindex", "* * * * *", slowTask, WithoutOverlapping()); err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC()
		var firstWG sync.WaitGroup
		firstWG.Add(1)
		firstDone := make(chan struct{})
		go func() {
			defer firstWG.Done()
			defer close(firstDone)
			sA.execute(context.Background(), sA.entries["reindex"], t0)
		}()

		select {
		case <-started:
		case <-firstDone:
			t.Fatal("the first execution returned without running the task (overlap lock not acquired?)")
		}

		// While A is still running (even past overlapTTL), neither A nor B may
		// start an overlapping run.
		time.Sleep(ttl * 3 / 2)
		sA.execute(context.Background(), sA.entries["reindex"], t0.Add(time.Minute))
		sB.execute(context.Background(), sB.entries["reindex"], t0.Add(time.Minute))

		if got := runs.Load(); got != 1 {
			close(release)
			firstWG.Wait()
			t.Fatalf("runs while first execution active = %d (peak %d), want 1", got, peak.Load())
		}
		if lost.Load() != 0 {
			close(release)
			firstWG.Wait()
			t.Fatal("the first run's context was cancelled: its overlap lock was not extended")
		}

		// Let A finish; overlap lock must be released immediately so B can run next.
		close(release)
		firstWG.Wait()

		// Release channel is now closed, so B's run completes immediately.
		sB.execute(context.Background(), sB.entries["reindex"], t0.Add(2*time.Minute))
		if got := runs.Load(); got != 2 {
			t.Fatalf("runs after first execution finished = %d, want 2", got)
		}
		if got := peak.Load(); got != 1 {
			t.Fatalf("peak concurrency = %d, want 1", got)
		}
	})
}

func TestWithoutOverlappingReleasesLockAfterPanic(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "panic.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	shared := cache.NewSQLCache(db, cache.DialectSQLite, "panic:")
	if err := shared.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	s := New(WithCache(shared))
	if err := s.Add("flaky", "* * * * *", func(context.Context) error {
		if calls.Add(1) == 1 {
			panic("boom")
		}
		return nil
	}, WithoutOverlapping()); err != nil {
		t.Fatal(err)
	}

	t0 := time.Now().UTC()
	s.execute(context.Background(), s.entries["flaky"], t0)
	// Second run must succeed immediately because the overlap lock was released.
	s.execute(context.Background(), s.entries["flaky"], t0.Add(time.Minute))

	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2 (lock leaked after panic)", calls.Load())
	}
}

type fakeEnqueuer struct {
	mu   sync.Mutex
	jobs []*jobs.Job
}

func (f *fakeEnqueuer) Enqueue(job *jobs.Job) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs = append(f.jobs, job)
	return nil
}

func (f *fakeEnqueuer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.jobs)
}

func TestDispatchEnqueuesOntoJobQueueAndFailsClosedWithoutEnqueuer(t *testing.T) {
	if err := New().Dispatch("nightly", "0 2 * * *", func() *jobs.Job {
		return jobs.NewJob("report", "default", nil)
	}); !errors.Is(err, ErrNoEnqueuer) {
		t.Fatalf("Dispatch without enqueuer = %v, want ErrNoEnqueuer", err)
	}

	dsn := "file:" + filepath.Join(t.TempDir(), "dispatch.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	shared := cache.NewSQLCache(db, cache.DialectSQLite, "disp:")
	if err := shared.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	eq := &fakeEnqueuer{}
	sA := New(WithCache(shared), WithEnqueuer(eq))
	sB := New(WithCache(shared), WithEnqueuer(eq))

	factory := func() *jobs.Job { return jobs.NewJob("billing.daily", "default", map[string]any{"source": "cron"}) }
	if err := sA.Dispatch("billing", "0 2 * * *", factory, OnOneInstance()); err != nil {
		t.Fatal(err)
	}
	if err := sB.Dispatch("billing", "0 2 * * *", factory, OnOneInstance()); err != nil {
		t.Fatal(err)
	}

	slot := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); sA.execute(context.Background(), sA.entries["billing"], slot) }()
	go func() { defer wg.Done(); sB.execute(context.Background(), sB.entries["billing"], slot) }()
	wg.Wait()

	if eq.count() != 1 {
		t.Fatalf("dispatched %d jobs across 2 instances, want 1", eq.count())
	}
	if eq.jobs[0].Type != "billing.daily" {
		t.Fatalf("job type = %q, want billing.daily", eq.jobs[0].Type)
	}
}

// Covers all four timeline segments for missed-run recovery using process start
// time as the boundary:
//  1. Fresh deploy (never ran before): no catch-up.
//  2. Restart with no tick in (lastRun, startTime]: no catch-up.
//  3. Downtime spanning multiple ticks in (lastRun, startTime]: MissedSkip
//     skips all; MissedRunOnce runs exactly once across restarting instances.
//  4. Second restart after catch-up ran: no duplicate catch-up.
func TestMissedRunPolicyAllFourSegments(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "missed.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	shared := cache.NewSQLCache(db, cache.DialectSQLite, "missed:")
	if err := shared.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	day1 := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)

	// Segment 1: never ran before -> MissedRunOnce must not fire on first boot.
	var runs atomic.Int32
	s1 := New(WithCache(shared), WithClock(func() time.Time { return day1.Add(30 * time.Minute) }))
	if err := s1.Add("hourly", "0 * * * *", func(context.Context) error {
		runs.Add(1)
		return nil
	}, OnOneInstance(), OnMissedRun(MissedRunOnce)); err != nil {
		t.Fatal(err)
	}
	s1.Start()
	_ = s1.Stop(context.Background())
	if runs.Load() != 0 {
		t.Fatalf("segment 1 (never ran): got %d runs, want 0", runs.Load())
	}

	// Record a real run at 01:00.
	sRun := New(WithCache(shared), WithClock(func() time.Time { return day1 }))
	if err := sRun.Add("hourly", "0 * * * *", func(context.Context) error { return nil }, OnOneInstance()); err != nil {
		t.Fatal(err)
	}
	sRun.execute(context.Background(), sRun.entries["hourly"], day1)

	// Segment 2: restart at 01:30 (no tick fell in (01:00, 01:30]) -> 0 runs.
	s2 := New(WithCache(shared), WithClock(func() time.Time { return day1.Add(30 * time.Minute) }))
	if err := s2.Add("hourly", "0 * * * *", func(context.Context) error {
		runs.Add(1)
		return nil
	}, OnOneInstance(), OnMissedRun(MissedRunOnce)); err != nil {
		t.Fatal(err)
	}
	s2.Start()
	_ = s2.Stop(context.Background())
	if runs.Load() != 0 {
		t.Fatalf("segment 2 (no tick missed): got %d runs, want 0", runs.Load())
	}

	// Segment 3a: downtime until 04:30 (ticks 02:00, 03:00, 04:00 missed).
	// MissedSkip must skip all three and schedule NextRun at 05:00.
	restartAt := day1.Add(3*time.Hour + 30*time.Minute) // 04:30
	sSkip := New(WithCache(shared), WithClock(func() time.Time { return restartAt }))
	if err := sSkip.Add("hourly", "0 * * * *", func(context.Context) error {
		runs.Add(1)
		return nil
	}, OnOneInstance(), OnMissedRun(MissedSkip)); err != nil {
		t.Fatal(err)
	}
	sSkip.Start()
	stSkip := sSkip.Status()
	_ = sSkip.Stop(context.Background())
	if runs.Load() != 0 {
		t.Fatalf("segment 3a (MissedSkip): got %d runs, want 0", runs.Load())
	}
	if wantNext := day1.Add(4 * time.Hour); !stSkip[0].NextRun.Equal(wantNext) {
		t.Fatalf("MissedSkip NextRun = %v, want %v", stSkip[0].NextRun, wantNext)
	}

	// Segment 3b: TWO instances restart together after downtime (04:30:01 and
	// 04:30:03) with MissedRunOnce + OnOneInstance -> runs ONCE across both!
	done := make(chan struct{}, 2)
	sA := New(WithCache(shared), WithClock(func() time.Time { return restartAt.Add(time.Second) }))
	sB := New(WithCache(shared), WithClock(func() time.Time { return restartAt.Add(3 * time.Second) }))
	for _, s := range []*Scheduler{sA, sB} {
		if err := s.Add("hourly", "0 * * * *", func(context.Context) error {
			runs.Add(1)
			done <- struct{}{}
			return nil
		}, OnOneInstance(), OnMissedRun(MissedRunOnce)); err != nil {
			t.Fatal(err)
		}
	}
	sA.Start()
	sB.Start()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("segment 3b: timed out waiting for catch-up run")
	}
	// Allow the peer instance's catch-up goroutine to hit the claimed slot.
	time.Sleep(30 * time.Millisecond)
	_ = sA.Stop(context.Background())
	_ = sB.Stop(context.Background())
	if got := runs.Load(); got != 1 {
		t.Fatalf("segment 3b (MissedRunOnce across 2 restarting instances): got %d runs, want 1", got)
	}

	// Segment 4: second restart at 04:35 after catch-up ran -> must not re-run.
	s4 := New(WithCache(shared), WithClock(func() time.Time { return restartAt.Add(5 * time.Minute) }))
	if err := s4.Add("hourly", "0 * * * *", func(context.Context) error {
		runs.Add(1)
		return nil
	}, OnOneInstance(), OnMissedRun(MissedRunOnce)); err != nil {
		t.Fatal(err)
	}
	s4.Start()
	_ = s4.Stop(context.Background())
	if got := runs.Load(); got != 1 {
		t.Fatalf("segment 4 (restart after catch-up): got %d runs, want 1", got)
	}
}

func TestStatusRecordsErrorsPanicsAndClusterHistory(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "status.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	shared := cache.NewSQLCache(db, cache.DialectSQLite, "status:")
	if err := shared.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)
	sA := New(WithCache(shared), WithClock(func() time.Time { return now }))
	sB := New(WithCache(shared), WithClock(func() time.Time { return now }))

	var step atomic.Int32
	fn := func(context.Context) error {
		switch step.Add(1) {
		case 1:
			return errors.New("upstream 503")
		case 2:
			panic("nil map write")
		default:
			return nil
		}
	}
	if err := sA.Add("sync", "0 * * * *", fn, OnOneInstance()); err != nil {
		t.Fatal(err)
	}
	if err := sB.Add("sync", "0 * * * *", fn, OnOneInstance()); err != nil {
		t.Fatal(err)
	}

	// Run 1 (error) on A -> visible on B's Status().
	sA.execute(context.Background(), sA.entries["sync"], now)
	stB := sB.Status()
	if len(stB) != 1 || stB[0].Schedule != "0 * * * *" || stB[0].Runs != 1 || stB[0].Failures != 1 || !strings.Contains(stB[0].LastError, "upstream 503") {
		t.Fatalf("Status on B after error on A = %+v", stB)
	}
	if stB[0].NextRun.IsZero() {
		t.Fatalf("NextRun is zero: %+v", stB[0])
	}

	// Run 2 (panic) on A -> recovered and recorded.
	now = now.Add(time.Hour)
	sA.execute(context.Background(), sA.entries["sync"], now)
	stB = sB.Status()
	if stB[0].Runs != 2 || stB[0].Failures != 2 || !strings.Contains(stB[0].LastError, "panic: nil map write") {
		t.Fatalf("Status on B after panic on A = %+v", stB)
	}

	// Run 3 (success) on B -> clears LastError, preserves cumulative Runs/Failures.
	now = now.Add(time.Hour)
	sB.execute(context.Background(), sB.entries["sync"], now)
	stA := sA.Status()
	if stA[0].Runs != 3 || stA[0].Failures != 2 || stA[0].LastError != "" {
		t.Fatalf("Status on A after recovery on B = %+v", stA)
	}
}

// Regression test for PR #195 review item 1: @every schedules must align to
// UTC epoch multiples so two instances booted at different times (93s apart)
// compute the exact same OnOneInstance slot and execute once, not twice.
func TestEveryWithOnOneInstanceRunsOnceAcrossOffsetStartTimes(t *testing.T) {
	eachSharedCache(t, func(t *testing.T, shared cache.Cache) {
		startA := time.Date(2026, 12, 18, 10, 0, 7, 0, time.UTC)
		startB := startA.Add(93 * time.Second) // 10:01:40

		var runs atomic.Int32
		task := func(context.Context) error {
			runs.Add(1)
			return nil
		}

		sA := New(WithCache(shared), WithClock(func() time.Time { return startA }))
		sB := New(WithCache(shared), WithClock(func() time.Time { return startB }))
		if err := sA.Add("poll", "@every 5m", task, OnOneInstance()); err != nil {
			t.Fatal(err)
		}
		if err := sB.Add("poll", "@every 5m", task, OnOneInstance()); err != nil {
			t.Fatal(err)
		}

		slotA := sA.Status()[0].NextRun
		slotB := sB.Status()[0].NextRun
		wantSlot := time.Date(2026, 12, 18, 10, 5, 0, 0, time.UTC)
		if !slotA.Equal(wantSlot) || !slotB.Equal(wantSlot) {
			t.Fatalf("aligned slots = (%v, %v), want both %v", slotA, slotB, wantSlot)
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); sA.execute(context.Background(), sA.entries["poll"], slotA) }()
		go func() { defer wg.Done(); sB.execute(context.Background(), sB.entries["poll"], slotB) }()
		wg.Wait()

		if got := runs.Load(); got != 1 {
			t.Fatalf("@every 5m with OnOneInstance ran %d times across 2 offset instances, want 1", got)
		}
	})
}

// Regression test for PR #195 review item 2: a peer restarting while another
// instance is still executing an hourly slot (even past slotTTL) must not
// treat that in-flight slot as missed and replay it.
func TestRestartDoesNotReplayInFlightSlotOnAnotherInstance(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "inflight.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	shared := cache.NewSQLCache(db, cache.DialectSQLite, "inflight:")
	if err := shared.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	h01 := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
	h02 := h01.Add(time.Hour)

	// Seed a completed 01:00 run in shared state.
	seed := New(WithCache(shared), WithClock(func() time.Time { return h01 }))
	if err := seed.Add("hourly", "0 * * * *", func(context.Context) error { return nil }, OnOneInstance()); err != nil {
		t.Fatal(err)
	}
	seed.execute(context.Background(), seed.entries["hourly"], h01)

	// Instance A starts the 02:00 run with a short slotTTL (60ms) and stays in
	// flight for 150ms (longer than slotTTL).
	var runs atomic.Int32
	inFlight := make(chan struct{})
	release := make(chan struct{})

	sA := New(WithCache(shared), WithSlotTTL(60*time.Millisecond), WithClock(func() time.Time { return h02 }))
	if err := sA.Add("hourly", "0 * * * *", func(context.Context) error {
		runs.Add(1)
		close(inFlight)
		<-release
		return nil
	}, OnOneInstance(), OnMissedRun(MissedRunOnce)); err != nil {
		t.Fatal(err)
	}

	var wgA sync.WaitGroup
	wgA.Add(1)
	go func() {
		defer wgA.Done()
		sA.execute(context.Background(), sA.entries["hourly"], h02)
	}()

	<-inFlight
	// Wait past slotTTL while A is still running.
	time.Sleep(100 * time.Millisecond)

	// Instance B restarts at 02:10 while A is still running 02:00.
	sB := New(WithCache(shared), WithSlotTTL(60*time.Millisecond), WithClock(func() time.Time { return h02.Add(10 * time.Minute) }))
	if err := sB.Add("hourly", "0 * * * *", func(context.Context) error {
		runs.Add(1)
		return nil
	}, OnOneInstance(), OnMissedRun(MissedRunOnce)); err != nil {
		t.Fatal(err)
	}
	sB.Start()
	time.Sleep(30 * time.Millisecond)
	_ = sB.Stop(context.Background())

	close(release)
	wgA.Wait()

	if got := runs.Load(); got != 1 {
		t.Fatalf("in-flight 02:00 slot ran %d times across restart, want 1", got)
	}
}

// Regression test for PR #195 review item 3: losing the distributed overlap
// lock cancels the running task's context with cache.ErrLockNotHeld.
func TestLostOverlapLockCancelsRunningTask(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "lostlock.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	shared := cache.NewSQLCache(db, cache.DialectSQLite, "lost:")
	if err := shared.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	cause := make(chan error, 1)
	s := New(WithCache(shared), WithOverlapTTL(120*time.Millisecond))
	if err := s.Add("long", "* * * * *", func(ctx context.Context) error {
		close(started)
		select {
		case <-ctx.Done():
			cause <- context.Cause(ctx)
			return ctx.Err()
		case <-time.After(2 * time.Second):
			cause <- nil
			return nil
		}
	}, WithoutOverlapping()); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.execute(context.Background(), s.entries["long"], time.Now().UTC())
	}()

	<-started
	// Simulate another process stealing the overlap lock row.
	if _, err := db.Exec(`UPDATE tjo_cache_locks SET owner = 'stolen' WHERE lock_key = ?`, "lost:"+overlapLockKey("long")); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-cause:
		if !errors.Is(err, cache.ErrLockNotHeld) {
			t.Fatalf("task cancelled with %v, want cache.ErrLockNotHeld", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("task was not cancelled after its overlap lock was stolen")
	}
	wg.Wait()
}

// Regression test for PR #195 review item 4: Stop cancels running task contexts
// promptly and waits for them to exit and release their overlap lock.
func TestStopCancelsRunningTaskAndReleasesOverlapLock(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "stop.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	shared := cache.NewSQLCache(db, cache.DialectSQLite, "stop:")
	if err := shared.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	s := New(WithCache(shared), WithSeconds(), WithOverlapTTL(time.Minute))
	if err := s.Add("tick", "* * * * * *", func(ctx context.Context) error {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	}, WithoutOverlapping()); err != nil {
		t.Fatal(err)
	}

	s.Start()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for task to start")
	}

	stopStart := time.Now()
	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if elapsed := time.Since(stopStart); elapsed > time.Second {
		t.Fatalf("Stop took %s, expected prompt cancellation", elapsed)
	}

	// Overlap lock must already be released so a peer can acquire it immediately.
	lk, err := shared.Lock(context.Background(), overlapLockKey("tick"), time.Minute)
	if err != nil {
		t.Fatalf("overlap lock was not released on Stop: %v", err)
	}
	_ = lk.Release(context.Background())
}

// Regression test: when an earlier run (02:00) takes longer than an hour and
// finishes AFTER a faster later run (03:00) on another instance, the final save
// must not overwrite LastRun backwards from 03:00 to 02:00 and cause a restart
// at 03:40 with MissedRunOnce to replay 03:00.
func TestSlowEarlierRunFinishingAfterLaterRunDoesNotRegressLastRun(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "monotonic.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	shared := cache.NewSQLCache(db, cache.DialectSQLite, "monotonic:")
	if err := shared.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	slot02 := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)
	slot03 := time.Date(2026, 12, 18, 3, 0, 0, 0, time.UTC)
	boot0340 := time.Date(2026, 12, 18, 3, 40, 0, 0, time.UTC)

	aStarted := make(chan struct{})
	releaseA := make(chan struct{})
	var runs atomic.Int32

	sA := New(WithCache(shared), WithClock(func() time.Time { return slot02 }), WithSlotTTL(20*time.Millisecond))
	if err := sA.Add("hourly", "0 * * * *", func(context.Context) error {
		runs.Add(1)
		close(aStarted)
		<-releaseA
		return nil
	}, OnOneInstance(), OnMissedRun(MissedRunOnce)); err != nil {
		t.Fatal(err)
	}

	sB := New(WithCache(shared), WithClock(func() time.Time { return slot03 }), WithSlotTTL(20*time.Millisecond))
	if err := sB.Add("hourly", "0 * * * *", func(context.Context) error {
		runs.Add(1)
		return nil
	}, OnOneInstance(), OnMissedRun(MissedRunOnce)); err != nil {
		t.Fatal(err)
	}

	// 1. Instance A starts the slow 02:00 run.
	aDone := make(chan struct{})
	go func() {
		defer close(aDone)
		sA.execute(context.Background(), sA.entries["hourly"], slot02)
	}()
	<-aStarted

	// 2. Instance B starts and finishes the faster 03:00 run while A is still running.
	sB.execute(context.Background(), sB.entries["hourly"], slot03)

	// 3. Instance A finishes 02:00 after B already completed 03:00.
	close(releaseA)
	<-aDone

	// Let B's 20ms slot lock expire, simulating a restart at 03:40.
	time.Sleep(50 * time.Millisecond)

	// 4. Instance C boots at 03:40 with MissedRunOnce: 03:00 already ran, so
	// C must NOT replay it.
	var replayed atomic.Int32
	sC := New(WithCache(shared), WithClock(func() time.Time { return boot0340 }), WithSlotTTL(20*time.Millisecond))
	if err := sC.Add("hourly", "0 * * * *", func(context.Context) error {
		replayed.Add(1)
		return nil
	}, OnOneInstance(), OnMissedRun(MissedRunOnce)); err != nil {
		t.Fatal(err)
	}
	sC.Start()
	time.Sleep(50 * time.Millisecond)
	_ = sC.Stop(context.Background())

	if got := replayed.Load(); got != 0 {
		t.Fatalf("restarted instance replayed 03:00 slot %d time(s) because slow 02:00 run regressed LastRun", got)
	}
	if st, ok := loadPersistedState(context.Background(), shared, "hourly"); !ok || !st.LastRun.Equal(slot03) {
		t.Fatalf("persisted LastRun = %v (ok=%v), want %v", st.LastRun, ok, slot03)
	}
}
