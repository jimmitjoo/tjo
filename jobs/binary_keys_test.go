package jobs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/internal/sqlkeys"
)

// A key is the bytes it was given, on every database (#351). MySQL and
// MariaDB used to compare the key columns in the server's default collation,
// which ignores case and accents: a second unique key differing only in case
// was deduplicated against the first, a queue claimed another queue's jobs,
// and a step or an event got another one's checkpoint back.
func TestKeysCompareExactlyOnEveryDatabase(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()

		t.Run("unique keys", func(t *testing.T) {
			for _, pair := range [][2]string{
				{"customer:cus_AbC", "customer:cus_aBc"},
				{"tag:café", "tag:cafe"},
				// utf8mb4_bin ignored trailing spaces (#444).
				{"customer:cus_1", "customer:cus_1 "},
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
			spaced := NewSQLQueue(q.db, "Emails ", q.dialect)
			if job, err := spaced.TryPop(ctx, "w"); err == nil {
				t.Errorf("queue %q claimed job %s, enqueued on %q", spaced.Name(), job.ID, upper.Name())
			}
		})

		ws := NewWorkflows(q.db, q.dialect)
		if err := ws.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		t.Run("step names", func(t *testing.T) {
			wf := ws.ForJob("job-steps")
			var ran []string
			for _, item := range []string{"aB1", "Ab1", "aB1 "} {
				if _, err := Step(ctx, wf, "charge-"+item, func(context.Context) (string, error) {
					ran = append(ran, item)
					return "charged " + item, nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if len(ran) != 3 {
				t.Errorf("steps that ran: %v; a step got the checkpoint of one that differs in case or a trailing space", ran)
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
	"tjo_jobs":            {"id", "queue", "type", "locked_by", "unique_key", "unique_key_orig", "batch_id", "tenant"},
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
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return got
}

// longColumns are the columns #352 makes LONGTEXT on MySQL and MariaDB, and
// whether they are NOT NULL.
var longColumns = map[string]map[string]bool{
	"tjo_jobs":            {"payload": true},
	"tjo_job_batches":     {"then_job": false, "catch_job": false, "finally_job": false},
	"tjo_workflow_steps":  {"result": false},
	"tjo_workflow_events": {"payload": false},
}

// longTypes returns the data type of every long column, by table.column.
func longTypes(t *testing.T, q *SQLQueue) map[string]string {
	t.Helper()
	got := map[string]string{}
	for table, columns := range longColumns {
		for c := range columns {
			var typ string
			if err := q.db.QueryRow(`SELECT data_type FROM information_schema.columns
				WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`, table, c).Scan(&typ); err != nil {
				t.Fatalf("%s.%s: %v", table, c, err)
			}
			got[table+"."+c] = strings.ToLower(typ)
		}
	}
	return got
}

func assertLongValues(t *testing.T, q *SQLQueue, when string) {
	t.Helper()
	for key, typ := range longTypes(t, q) {
		if typ != "longtext" {
			t.Errorf("%s: %s is %s, want longtext", when, key, typ)
		}
	}
}

func assertBinaryKeys(t *testing.T, q *SQLQueue, when string) {
	t.Helper()
	got := keyCollations(t, q)
	for table, columns := range keyColumns {
		for _, c := range columns {
			if collation := got[table+"."+c]; !sqlkeys.Exact(collation) {
				t.Errorf("%s: %s.%s has collation %q, want an exact one", when, table, c, collation)
			}
		}
	}
}

// olds are the tables an older version made: before #351 and #352, keys in
// the table's default collation and values in TEXT; and v0.23's, keys in
// utf8mb4_bin, which ignores trailing spaces (#444), and values in LONGTEXT.
var olds = []struct {
	name, keys string
	text       bool
}{
	{"before #351", "", true},
	{"utf8mb4_bin", " CHARACTER SET utf8mb4 COLLATE utf8mb4_bin", false},
}

// makeColumnsOld sets the key and value columns back to what CREATE TABLE
// made in an older version.
func makeColumnsOld(t *testing.T, q *SQLQueue, keys string, text bool) {
	t.Helper()
	for table, columns := range keyColumns {
		var modify []string
		for _, c := range columns {
			null := " NOT NULL"
			if c == "locked_by" || strings.HasPrefix(c, "unique_key") || c == "batch_id" || c == "tenant" {
				null = " NULL"
			}
			modify = append(modify, "MODIFY "+c+" VARCHAR(191)"+keys+null)
		}
		for c, notNull := range longColumns[table] {
			if !text {
				break
			}
			null := " NULL"
			if notNull {
				null = " NOT NULL"
			}
			modify = append(modify, "MODIFY "+c+" TEXT"+null)
		}
		if _, err := q.db.Exec(`ALTER TABLE ` + table + ` ` + strings.Join(modify, ", ")); err != nil {
			t.Fatal(err)
		}
	}
	for key, collation := range keyCollations(t, q) {
		if sqlkeys.Exact(collation) {
			t.Fatalf("setting up an old table: %s is still %s", key, collation)
		}
	}
	for key, typ := range longTypes(t, q) {
		if text && typ != "text" {
			t.Fatalf("setting up an old table: %s is %s, want text", key, typ)
		}
	}
}

// migrateSaying runs what tjo.New runs and returns the DDL Migrate advised,
// by table, from the warnings it logged.
func migrateSaying(t *testing.T, db *sql.DB, dialect Dialect) (map[string]string, error) {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	err := migrateAll(db, dialect)
	slog.SetDefault(old)

	advised := map[string]string{}
	for _, line := range bytes.Split(buf.Bytes(), []byte("\n")) {
		var rec struct{ Msg, Table, DDL string }
		if json.Unmarshal(line, &rec) == nil && strings.Contains(rec.Msg, "column types from an older version") {
			advised[rec.Table] = rec.DDL
		}
	}
	return advised, err
}

// Converting a table made before #351 rebuilds it with ALGORITHM=COPY, which
// blocks every write to it for as long as the copy takes, and tjo_jobs keeps
// settled jobs. So Migrate never runs it at start, where it also has 30
// seconds: it says, on every start, which statement to run, and the
// application starts as before, a role that may not change the schema
// included. The statement converts the table and keeps its rows.
func TestMigrateLeavesOldKeyColumnsAndSaysWhatToRun(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		if q.dialect != DialectMySQL {
			t.Skip("collations are a MySQL and MariaDB matter")
		}
		ctx := context.Background()
		dropSchema(t, q.db)
		if advised, err := migrateSaying(t, q.db, q.dialect); err != nil || len(advised) > 0 {
			t.Fatalf("Migrate on a new database: err=%v, advised %v", err, advised)
		}
		assertBinaryKeys(t, q, "new tables")
		assertLongValues(t, q, "new tables")

		for _, old := range olds {
			t.Run(old.name, func(t *testing.T) {
				dropSchema(t, q.db)
				if err := migrateAll(q.db, q.dialect); err != nil {
					t.Fatal(err)
				}
				makeColumnsOld(t, q, old.keys, old.text)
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

				advised, err := migrateSaying(t, q.db, q.dialect)
				if err != nil {
					t.Fatalf("Migrate on old tables: %v", err)
				}
				for key, collation := range keyCollations(t, q) {
					if sqlkeys.Exact(collation) {
						t.Errorf("Migrate converted %s at start", key)
					}
				}
				for key, typ := range longTypes(t, q) {
					if old.text && typ != "text" {
						t.Errorf("Migrate converted %s to %s at start", key, typ)
					}
				}
				rows := asRowsOnlyRole(t, q)
				if err := migrateAll(rows, q.dialect); err != nil {
					t.Errorf("Migrate as a rows-only role on old tables: %v", err)
				}

				for table := range keyColumns {
					ddl := advised[table]
					if !strings.HasPrefix(ddl, "ALTER TABLE "+table+" ") {
						t.Fatalf("Migrate advised %q for %s", ddl, table)
					}
					if _, err := q.db.Exec(ddl); err != nil {
						t.Fatalf("running the advised %q: %v", ddl, err)
					}
				}
				assertBinaryKeys(t, q, "after the advised statements")
				assertLongValues(t, q, "after the advised statements")
				assertNullsKept(t, q)
				if got := q.Size(); got != 3 {
					t.Errorf("after the advised statements the queue holds %d jobs, want the 3 from before", got)
				}
				if advised, err := migrateSaying(t, q.db, q.dialect); err != nil || len(advised) > 0 {
					t.Errorf("Migrate on converted tables: err=%v, still advised %v", err, advised)
				}
				// The next start, as a role with rights to the rows only, says
				// nothing and needs no DDL.
				if advised, err := migrateSaying(t, rows, q.dialect); err != nil || len(advised) > 0 {
					t.Errorf("Migrate on converted tables, rows only: err=%v, advised %v", err, advised)
				}
			})
		}
	})
}

// assertNullsKept checks that the advised statement kept each column's NULL:
// MODIFY restates the whole column, so a NULL left out would become NOT NULL.
func assertNullsKept(t *testing.T, q *SQLQueue) {
	t.Helper()
	var n int
	if err := q.db.QueryRow(`SELECT COUNT(*) FROM information_schema.columns
		WHERE table_schema = DATABASE() AND table_name = 'tjo_jobs' AND is_nullable = 'YES'
		AND column_name IN ('locked_by', 'unique_key', 'unique_key_orig', 'batch_id', 'tenant')`).Scan(&n); err != nil || n != 5 {
		t.Errorf("nullable key columns after the advised statement: %d of 5, %v", n, err)
	}
}

// A key column in an exact collation is still old when it is TEXT, as some
// were before #351: the type is checked, not only the collation.
func TestMigrateSaysWhatToRunForATextKeyInAnExactCollation(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		if q.dialect != DialectMySQL {
			t.Skip("collations are a MySQL and MariaDB matter")
		}
		dropSchema(t, q.db)
		if err := migrateAll(q.db, q.dialect); err != nil {
			t.Fatal(err)
		}
		c, err := sqlkeys.Collation(context.Background(), q.db)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := q.db.Exec(`ALTER TABLE tjo_jobs MODIFY locked_by TEXT CHARACTER SET utf8mb4 COLLATE ` + c + ` NULL`); err != nil {
			t.Fatal(err)
		}
		advised, err := migrateSaying(t, q.db, q.dialect)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(advised["tjo_jobs"], "MODIFY locked_by VARCHAR(191)") {
			t.Errorf("Migrate advised %q for a TEXT locked_by", advised["tjo_jobs"])
		}
	})
}

// MySQL 8's default collation is NO PAD, so a table made before #351 can
// hold two keys that differ only in a trailing space. Converting it into
// utf8mb4_bin, which is PAD SPACE, failed with the duplicate; into a NO PAD
// collation it keeps both (#444). MariaDB's default is PAD SPACE, so such a
// table cannot exist there.
func TestTheAdvisedConversionKeepsTwoOldKeysATrailingSpaceApart(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		if q.dialect != DialectMySQL {
			t.Skip("collations are a MySQL and MariaDB matter")
		}
		dropSchema(t, q.db)
		if err := migrateAll(q.db, q.dialect); err != nil {
			t.Fatal(err)
		}
		makeColumnsOld(t, q, "", true)
		for _, name := range []string{"s", "s "} {
			if _, err := q.db.Exec(`INSERT INTO tjo_workflow_steps (job_id, name, status, attempts, updated_at)
				VALUES ('j', ?, 'completed', 1, NOW(6))`, name); err != nil {
				t.Skipf("the server's default collation is PAD SPACE, so %q and %q are one key already: %v", "s", "s ", err)
			}
		}

		advised, err := migrateSaying(t, q.db, q.dialect)
		if err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		if _, err := q.db.Exec(advised["tjo_workflow_steps"]); err != nil {
			t.Fatalf(`the advised statement failed on keys "s" and "s ": %v`, err)
		}
		var n int
		if err := q.db.QueryRow(`SELECT COUNT(*) FROM tjo_workflow_steps`).Scan(&n); err != nil || n != 2 {
			t.Errorf("after the advised statement: %d rows (err %v), want both", n, err)
		}
	})
}
