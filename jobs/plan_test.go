package jobs

import (
	"context"
	"fmt"
	"strings"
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
		// "SEARCH tjo_jobs USING INDEX tjo_jobs_claim (queue=? AND status=?)".
		// The plan this replaced read "(queue=?)": every row of the queue.
		ok = strings.Contains(plan, "tjo_jobs_claim (queue=? AND status=?") &&
			!strings.Contains(plan, "(queue=?)") && !strings.Contains(plan, "SCAN tjo_jobs")
	case DialectPostgres:
		ok = strings.Contains(plan, "tjo_jobs_claim") && !strings.Contains(plan, "Seq Scan") &&
			strings.Contains(plan, "Index Cond: ((queue = ") && strings.Contains(plan, "(status = ")
	case DialectMySQL:
		// type=range or ref on the index, never ALL (the table) or index (all
		// of the index).
		ok = strings.Contains(plan, "key=tjo_jobs_claim") &&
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

		// And the statements still do what they are for.
		if _, err := q.TryPop(context.Background(), "w1"); err != nil {
			t.Fatalf("TryPop: %v", err)
		}
	})
}
