package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fill inserts n rows at the given status, a few hundred to a statement.
func fill(t *testing.T, q *SQLQueue, n int, status JobStatus) {
	t.Helper()
	now := time.Now().UTC()

	for done := 0; done < n; {
		batch := min(500, n-done)
		var (
			values []string
			args   []any
		)
		for i := 0; i < batch; i++ {
			values = append(values, "(?, ?, 'work', 1, '{}', ?, 1, 3, ?, ?)")
			args = append(args, generateJobID(), q.name, string(status), now, now)
		}
		if _, err := q.db.Exec(q.rebind(
			`INSERT INTO tjo_jobs (id, queue, type, priority, payload, status, attempts, max_attempts, created_at, updated_at)
			 VALUES `+strings.Join(values, ", ")), args...); err != nil {
			t.Fatal(err)
		}
		done += batch
	}
}

// explain returns the database's plan for a query as one string.
func explain(t *testing.T, q *SQLQueue, query string, args ...any) string {
	t.Helper()

	prefix := "EXPLAIN "
	if q.dialect == DialectSQLite {
		prefix = "EXPLAIN QUERY PLAN "
	}
	rows, err := q.db.Query(q.rebind(prefix+query), args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}

	var plan strings.Builder
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			fmt.Fprintf(&plan, "%s=%v ", cols[i], v)
		}
		plan.WriteString("\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return plan.String()
}

// wantsIndexOnStatus fails unless plan reaches the rows through both leading
// columns of tjo_jobs_claim, queue and status, which is what keeps a statement
// away from the rows that are settled. Asserted on the plan and not on a
// timing, so that it means the same on a loaded CI runner.
func wantsIndexOnStatus(t *testing.T, q *SQLQueue, what, plan string) {
	t.Helper()

	var ok bool
	switch q.dialect {
	case DialectSQLite:
		// "SEARCH tjo_jobs USING INDEX tjo_jobs_claim_order (queue=? AND status=?)".
		// The plan this replaced read "(queue=?)": every row of the queue.
		ok = strings.Contains(plan, claimIndex+" (queue=? AND status=?") &&
			!strings.Contains(plan, "(queue=?)") && !strings.Contains(plan, "SCAN tjo_jobs")
	case DialectPostgres:
		ok = strings.Contains(plan, claimIndex) && !strings.Contains(plan, "Seq Scan") &&
			strings.Contains(plan, "Index Cond: ((queue = ") && strings.Contains(plan, "(status = ")
	case DialectMySQL:
		// type=range or ref on the index, never ALL (the table) or index (all
		// of the index).
		ok = strings.Contains(plan, "key="+claimIndex) &&
			(strings.Contains(plan, "type=range") || strings.Contains(plan, "type=ref"))
	}
	if !ok {
		t.Errorf("%s does not use the index down to status, so it reads settled rows:\n%s", what, plan)
	}
}

// A claim must not read the rows that are finished.
//
// Completed rows are kept, so a table that has been in use for a while is
// almost all completed rows, and every idle worker polls it once a second. The
// claim's WHERE clause was "waiting, OR running with a stale lock", and with
// that OR SQLite, which has no statistics unless someone runs ANALYZE, used
// the index for the queue name only and walked every row: 57 ms a poll at
// 200,000 completed rows. No ANALYZE here either, because an application does
// not run one.
func TestClaimingDoesNotReadSettledRows(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		fill(t, q, 20000, JobStatusCompleted)
		fill(t, q, 2000, JobStatusFailed)
		fill(t, q, 5, JobStatusPending)
		now := time.Now().UTC()

		wantsIndexOnStatus(t, q, "the claim",
			explain(t, q, `SELECT id `+nextJob, q.name, now))

		wantsIndexOnStatus(t, q, "the sweep for expired claims",
			explain(t, q, `SELECT id FROM tjo_jobs WHERE queue = ? AND status = 'running' AND locked_at < ?`, q.name, now))

		wantsIndexOnStatus(t, q, "the retrying count",
			explain(t, q, `SELECT COUNT(*) FROM tjo_jobs WHERE queue = ? AND status IN ('pending', 'retrying') AND (status = 'retrying' OR attempts > 0)`, q.name))

		wantsIndexOnStatus(t, q, "the legacy status check",
			explain(t, q, `SELECT 1 FROM tjo_jobs WHERE queue = ? AND status IN ('retrying', 'scheduled') LIMIT 1`, q.name))

		// And the statements still do what they are for.
		if _, err := q.TryPop(context.Background(), "w1"); err != nil {
			t.Fatalf("TryPop: %v", err)
		}
	})
}

// wantsNoSort fails if plan sorts the waiting rows to satisfy ORDER BY.
// Sorting every waiting row is slow under a backlog and on MySQL causes
// FOR UPDATE SKIP LOCKED to lock every row it sorted before LIMIT 1,
// serialising concurrent workers.
func wantsNoSort(t *testing.T, q *SQLQueue, what, plan string) {
	t.Helper()

	var sorts bool
	switch q.dialect {
	case DialectSQLite:
		sorts = strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY")
	case DialectPostgres:
		sorts = strings.Contains(plan, "Sort")
	case DialectMySQL:
		sorts = strings.Contains(plan, "Using filesort")
	}
	if sorts {
		t.Errorf("%s sorts the waiting rows instead of reading them in index order:\n%s", what, plan)
	}
}

// A claim must read waiting rows in priority and creation order directly from
// the index, without sorting the backlog.
func TestClaimingDoesNotSortWaitingRows(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		fill(t, q, 5000, JobStatusCompleted)
		fill(t, q, 2000, JobStatusPending)
		now := time.Now().UTC()

		query := `SELECT id ` + nextJob
		if q.dialect != DialectSQLite {
			query += ` FOR UPDATE SKIP LOCKED`
		}
		plan := explain(t, q, query, q.name, now)

		wantsIndexOnStatus(t, q, "the claim", plan)
		wantsNoSort(t, q, "the claim", plan)
	})

	// On an upgraded table both the legacy ascending tjo_jobs_claim and the new
	// descending tjo_jobs_claim_order exist until operators drop the old one.
	// With a populated backlog, all three databases must pick tjo_jobs_claim_order
	// and avoid sorting.
	t.Run("upgraded table with both indexes", func(t *testing.T) {
		eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
			drop := `DROP INDEX ` + claimIndex
			if q.dialect == DialectMySQL {
				drop += ` ON tjo_jobs`
			}
			if _, err := q.db.Exec(drop); err != nil {
				t.Fatal(err)
			}
			if _, err := q.db.Exec(`CREATE INDEX ` + legacyClaimIndex + ` ON tjo_jobs (queue, status, priority, created_at)`); err != nil {
				t.Fatal(err)
			}

			fill(t, q, 5000, JobStatusCompleted)
			fill(t, q, 2000, JobStatusPending)

			if err := q.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}

			now := time.Now().UTC()
			query := `SELECT id ` + nextJob
			if q.dialect != DialectSQLite {
				query += ` FOR UPDATE SKIP LOCKED`
			}
			plan := explain(t, q, query, q.name, now)

			wantsIndexOnStatus(t, q, "the claim on an upgraded table", plan)
			wantsNoSort(t, q, "the claim on an upgraded table", plan)
		})
	})
}

func BenchmarkDrain2000(b *testing.B) {
	run := func(b *testing.B, q *SQLQueue) {
		ctx := context.Background()
		const total = 2000
		const workers = 8

		for i := 0; i < b.N; i++ {
			b.StopTimer()
			if err := q.Clear(); err != nil {
				b.Fatal(err)
			}
			now := time.Now().UTC()
			for done := 0; done < total; {
				batch := min(500, total-done)
				var values []string
				var args []any
				for j := 0; j < batch; j++ {
					values = append(values, "(?, ?, 'work', ?, '{}', 'pending', 0, 3, ?, ?)")
					args = append(args, generateJobID(), q.name, j%3, now.Add(time.Duration(done+j)*time.Microsecond), now)
				}
				if _, err := q.db.Exec(q.rebind(
					`INSERT INTO tjo_jobs (id, queue, type, priority, payload, status, attempts, max_attempts, created_at, updated_at)
					 VALUES `+strings.Join(values, ", ")), args...); err != nil {
					b.Fatal(err)
				}
				done += batch
			}
			b.StartTimer()

			var (
				wg      sync.WaitGroup
				claimed atomic.Int64
			)
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					name := fmt.Sprintf("w%d", id)
					for {
						job, err := q.TryPop(ctx, name)
						if errors.Is(err, ErrNoJob) {
							if claimed.Load() >= total {
								return
							}
							time.Sleep(5 * time.Millisecond)
							continue
						}
						if err != nil {
							b.Errorf("TryPop: %v", err)
							return
						}
						if err := q.Complete(ctx, job); err != nil {
							b.Errorf("Complete: %v", err)
							return
						}
						claimed.Add(1)
					}
				}(w)
			}
			wg.Wait()
			if got := claimed.Load(); got != total {
				b.Fatalf("claimed %d jobs, want %d", got, total)
			}
		}
	}

	b.Run("sqlite", func(b *testing.B) {
		db, err := sql.Open("sqlite", "file:"+filepath.Join(b.TempDir(), "bench.db")+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
		if err != nil {
			b.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		q := NewSQLQueue(db, "default", DialectSQLite)
		if err := q.Migrate(context.Background()); err != nil {
			b.Fatal(err)
		}
		run(b, q)
	})
	if dsn := os.Getenv("TJO_TEST_POSTGRES_DSN"); dsn != "" {
		b.Run("postgres", func(b *testing.B) {
			db, err := sql.Open("pgx", dsn)
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			q := NewSQLQueue(db, "bench_drain", DialectPostgres)
			if err := q.Migrate(context.Background()); err != nil {
				b.Fatal(err)
			}
			defer q.Clear()
			run(b, q)
		})
	}
	if dsn := os.Getenv("TJO_TEST_MYSQL_DSN"); dsn != "" {
		b.Run("mysql", func(b *testing.B) {
			db, err := sql.Open("mysql", dsn)
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			q := NewSQLQueue(db, "bench_drain", DialectMySQL)
			if err := q.Migrate(context.Background()); err != nil {
				b.Fatal(err)
			}
			defer q.Clear()
			run(b, q)
		})
	}
}
