package jobs

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// A key is the bytes it was given, on every database (#351). MySQL and
// MariaDB used to compare the key columns in the server's default collation,
// which ignores case and accents: a second unique key differing only in case
// was deduplicated against the first, a queue claimed another queue's jobs,
// and a step or an event got another one's checkpoint back.
func TestKeysCompareExactlyOnEveryDatabase(t *testing.T) {
	eachSQLQueueWithMariaDB(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()

		t.Run("unique keys", func(t *testing.T) {
			for _, pair := range [][2]string{
				{"customer:cus_AbC", "customer:cus_aBc"},
				{"tag:café", "tag:cafe"},
			} {
				a := NewJob("sync", "default", nil).WithUniqueKey(pair[0])
				b := NewJob("sync", "default", nil).WithUniqueKey(pair[1])
				if err := q.Push(a); err != nil {
					t.Fatal(err)
				}
				if err := q.Push(b); err != nil {
					t.Fatal(err)
				}
				if b.Deduplicated {
					t.Errorf("unique key %q was deduplicated against %q", pair[1], pair[0])
				}
			}
		})

		t.Run("queue names", func(t *testing.T) {
			upper := NewSQLQueue(q.db, "Emails", q.dialect)
			lower := NewSQLQueue(q.db, "emails", q.dialect)
			if err := upper.Push(NewJob("send", "Emails", nil)); err != nil {
				t.Fatal(err)
			}
			if job, err := lower.TryPop(ctx, "w"); err == nil {
				t.Errorf("queue %q claimed job %s, enqueued on %q", lower.Name(), job.ID, upper.Name())
			}
		})

		ws := NewWorkflows(q.db, q.dialect)
		if err := ws.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		t.Run("step names", func(t *testing.T) {
			wf := ws.ForJob("job-steps")
			var ran []string
			for _, item := range []string{"aB1", "Ab1"} {
				if _, err := Step(ctx, wf, "charge-"+item, func(context.Context) (string, error) {
					ran = append(ran, item)
					return "charged " + item, nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if len(ran) != 2 {
				t.Errorf("steps that ran: %v; charge-Ab1 got the checkpoint of charge-aB1", ran)
			}
		})

		t.Run("event names", func(t *testing.T) {
			if err := ws.Notify(ctx, "job-events", "paid-AbC", "first"); err != nil {
				t.Fatal(err)
			}
			if err := ws.Notify(ctx, "job-events", "paid-aBc", "second"); err != nil {
				t.Fatal(err)
			}
			payload, ok, err := ws.ForJob("job-events").event(ctx, "paid-aBc")
			if err != nil || !ok {
				t.Fatalf("event paid-aBc: ok=%v err=%v", ok, err)
			}
			if string(payload) != `"second"` {
				t.Errorf("event paid-aBc has payload %s, the payload of paid-AbC", payload)
			}
		})
	})
}

// keyColumns are the columns #351 makes binary on MySQL and MariaDB, written
// out here rather than read from the code under test.
var keyColumns = map[string][]string{
	"tjo_jobs":            {"id", "queue", "type", "locked_by", "unique_key", "unique_key_orig", "batch_id"},
	"tjo_job_batches":     {"id", "name"},
	"tjo_workflow_steps":  {"job_id", "name"},
	"tjo_workflow_events": {"job_id", "name"},
}

// keyCollations returns the collation of every key column, by table.column.
func keyCollations(t *testing.T, q *SQLQueue) map[string]string {
	t.Helper()
	got := map[string]string{}
	for table, columns := range keyColumns {
		rows, err := q.db.Query(`SELECT column_name, COALESCE(collation_name, '')
			FROM information_schema.columns
			WHERE table_schema = DATABASE() AND table_name = ?`, table)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var column, collation string
			if err := rows.Scan(&column, &collation); err != nil {
				t.Fatal(err)
			}
			for _, c := range columns {
				if strings.EqualFold(column, c) {
					got[table+"."+c] = collation
				}
			}
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return got
}

func assertBinaryKeys(t *testing.T, q *SQLQueue, when string) {
	t.Helper()
	got := keyCollations(t, q)
	for table, columns := range keyColumns {
		for _, c := range columns {
			if collation := got[table+"."+c]; collation != "utf8mb4_bin" {
				t.Errorf("%s: %s.%s has collation %q, want utf8mb4_bin", when, table, c, collation)
			}
		}
	}
}

// Tables made before #351 have key columns in the server's case-insensitive
// collation. Migrate converts them and keeps their rows, and a role that may
// not change the schema then starts against the converted tables, because a
// second Migrate finds nothing to do.
func TestMigrateMakesTheKeyColumnsOfOldTablesBinary(t *testing.T) {
	eachSQLQueueWithMariaDB(t, func(t *testing.T, q *SQLQueue) {
		if q.dialect != DialectMySQL {
			t.Skip("collations are a MySQL and MariaDB matter")
		}
		ctx := context.Background()
		dropSchema(t, q.db)
		if err := migrateAll(q.db, q.dialect); err != nil {
			t.Fatal(err)
		}
		assertBinaryKeys(t, q, "new tables")

		// What CREATE TABLE made before #351: the table's default collation.
		for table, columns := range keyColumns {
			var modify []string
			for _, c := range columns {
				null := " NOT NULL"
				if c == "locked_by" || strings.HasPrefix(c, "unique_key") || c == "batch_id" {
					null = " NULL"
				}
				modify = append(modify, "MODIFY "+c+" VARCHAR(191)"+null)
			}
			if _, err := q.db.Exec(`ALTER TABLE ` + table + ` ` + strings.Join(modify, ", ")); err != nil {
				t.Fatal(err)
			}
		}
		for key, collation := range keyCollations(t, q) {
			if collation == "utf8mb4_bin" {
				t.Fatalf("setting up an old table: %s is still utf8mb4_bin", key)
			}
		}

		for i := range 3 {
			if err := q.Push(NewJob("old", "default", nil).WithUniqueKey(fmt.Sprintf("k%d", i))); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := Step(ctx, NewWorkflows(q.db, q.dialect).ForJob("old-job"), "s", func(context.Context) (int, error) {
			return 1, nil
		}); err != nil {
			t.Fatal(err)
		}

		if err := migrateAll(q.db, q.dialect); err != nil {
			t.Fatalf("Migrate on old tables: %v", err)
		}
		assertBinaryKeys(t, q, "after Migrate")
		if got := q.Size(); got != 3 {
			t.Errorf("after Migrate the queue holds %d jobs, want the 3 from before", got)
		}

		if err := migrateAll(asRowsOnlyRole(t, q), q.dialect); err != nil {
			t.Errorf("Migrate as a rows-only role on converted tables: %v", err)
		}
	})
}

// utf8mb4_bin is PAD SPACE and MySQL 8's default collation is NO PAD, so two
// keys of an old table that differ only in trailing spaces become one. The
// conversion cannot keep both, and Migrate says so, with the DDL, instead of
// starting on a table that is half converted. MariaDB's default collation is
// PAD SPACE as well, so such a table cannot exist there.
func TestMigrateSaysSoWhenTwoOldKeysBecomeOne(t *testing.T) {
	eachSQLQueueWithMariaDB(t, func(t *testing.T, q *SQLQueue) {
		if q.dialect != DialectMySQL {
			t.Skip("collations are a MySQL and MariaDB matter")
		}
		dropSchema(t, q.db)
		if err := migrateAll(q.db, q.dialect); err != nil {
			t.Fatal(err)
		}
		if _, err := q.db.Exec(`ALTER TABLE tjo_workflow_steps MODIFY job_id VARCHAR(191) NOT NULL, MODIFY name VARCHAR(191) NOT NULL`); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"s", "s "} {
			if _, err := q.db.Exec(`INSERT INTO tjo_workflow_steps (job_id, name, status, attempts, updated_at)
				VALUES ('j', ?, 'completed', 1, NOW(6))`, name); err != nil {
				t.Skipf("the server's default collation is PAD SPACE, so %q and %q are one key already: %v", "s", "s ", err)
			}
		}

		err := NewWorkflows(q.db, q.dialect).Migrate(context.Background())
		if err == nil {
			t.Fatal("Migrate converted a table whose keys \"s\" and \"s \" collide in utf8mb4_bin")
		}
		if !strings.Contains(err.Error(), "ALTER TABLE tjo_workflow_steps MODIFY") {
			t.Errorf("Migrate failed without the DDL to run: %v", err)
		}
	})
}
