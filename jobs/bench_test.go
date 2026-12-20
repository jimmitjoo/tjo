package jobs_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/jimmitjoo/tjo/jobs"
	_ "modernc.org/sqlite"
)

// BenchmarkTjoJobsClaimSQLite measures claiming and completing queued jobs on
// SQLite through jobs.SQLQueue.TryPop + Complete.
func BenchmarkTjoJobsClaimSQLite(b *testing.B) {
	ctx := context.Background()
	dsn := filepath.Join(b.TempDir(), "bench.sqlite") + "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		b.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	b.Cleanup(func() { _ = db.Close() })

	q := jobs.NewSQLQueue(db, "bench", jobs.DialectSQLite)
	if err := q.Migrate(ctx); err != nil {
		b.Fatal(err)
	}

	const batchSize = 256
	refill := func() {
		b.Helper()
		for i := 0; i < batchSize; i++ {
			if err := q.Push(jobs.NewJob("email:send", "bench", map[string]any{"user_id": i})); err != nil {
				b.Fatalf("Push: %v", err)
			}
		}
	}
	refill()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		job, err := q.TryPop(ctx, "worker-1")
		if errors.Is(err, jobs.ErrNoJob) || job == nil {
			if err != nil && !errors.Is(err, jobs.ErrNoJob) {
				b.Fatalf("TryPop: %v", err)
			}
			b.StopTimer()
			refill()
			b.StartTimer()
			job, err = q.TryPop(ctx, "worker-1")
			if err != nil || job == nil {
				b.Fatalf("TryPop after refill: job=%v err=%v", job, err)
			}
		} else if err != nil {
			b.Fatalf("TryPop: %v", err)
		}
		if err := q.Complete(ctx, job); err != nil {
			b.Fatalf("Complete: %v", err)
		}
	}
}
