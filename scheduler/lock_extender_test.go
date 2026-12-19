package scheduler

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimmitjoo/tjo/cache"
	_ "modernc.org/sqlite"
)

// lateAnswerLocker takes the lock at once and hands it over late, as a slow
// round trip to the database does: the expiry in the store is counting down
// before Lock has returned.
type lateAnswerLocker struct {
	cache.Locker
	delay time.Duration
}

func (l lateAnswerLocker) Lock(ctx context.Context, key string, ttl time.Duration) (*cache.Lock, error) {
	lk, err := l.Locker.Lock(ctx, key, ttl)
	time.Sleep(l.delay)
	return lk, err
}

// The extender dated the lock from when Lock returned and waited a full third
// of the TTL from there before its first Extend. The store dated it from when
// Lock was sent. With the answer two thirds of the TTL late the first Extend
// came after the real expiry, and another instance took the WithoutOverlapping
// lock and ran the task beside the first run. One slow round trip under -race
// was enough to do this to TestWithoutOverlappingPreventsConcurrentRunAndExtendsLock
// on MySQL in CI (#292).
//
// In a synctest bubble, so the TTL and the late answer are measured on the
// bubble's clock and the result does not depend on how loaded the machine is.
func TestAnOverlapLockAnsweredLateIsStillExtendedInTime(t *testing.T) {
	synctest.Test(t, overlapLockAnsweredLate)
}

func overlapLockAnsweredLate(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "late.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	c := cache.NewSQLCache(db, cache.DialectSQLite, "late:")
	if err := c.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	const ttl = 600 * time.Millisecond
	var running, peak, lost atomic.Int32
	release := make(chan struct{})
	task := func(ctx context.Context) error {
		cur := running.Add(1)
		defer running.Add(-1)
		if cur > peak.Load() {
			peak.Store(cur)
		}
		if cur > 1 {
			return nil
		}
		select {
		case <-release:
		case <-ctx.Done():
			lost.Add(1)
			<-release // a real task finishing what it was writing
		}
		return nil
	}

	sA := New(WithLocker(lateAnswerLocker{Locker: c, delay: ttl * 2 / 3}), WithOverlapTTL(ttl))
	sB := New(WithLocker(c), WithOverlapTTL(ttl))
	for _, s := range []*Scheduler{sA, sB} {
		if err := s.Add("reindex", "* * * * *", task, WithoutOverlapping()); err != nil {
			t.Fatal(err)
		}
	}

	t0 := time.Now().UTC()
	doneA := make(chan struct{})
	go func() { defer close(doneA); sA.execute(context.Background(), sA.entries["reindex"], t0) }()

	// Past the TTL, with A still running.
	time.Sleep(ttl + ttl/4)
	sB.execute(context.Background(), sB.entries["reindex"], t0.Add(time.Minute))
	close(release)
	<-doneA

	if got := peak.Load(); got != 1 {
		t.Fatalf("B ran the task while A's run was still going (peak %d): A's lock expired before its first Extend", got)
	}
	if lost.Load() != 0 {
		t.Fatal("A's run was cancelled: its lock was not extended in time")
	}
}
