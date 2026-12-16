package database

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// openMemory returns a sqlite database with one table and one row. One
// connection, because every connection to :memory: is a separate database.
func openMemory(t *testing.T) *sql.DB {
	t.Helper()

	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })

	if _, err := db.Exec(`CREATE TABLE things (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL,
		note TEXT,
		deleted_at DATETIME
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO things (name) VALUES ('a')`); err != nil {
		t.Fatal(err)
	}
	return db
}

// Every method that reaches the database has to hand it the caller's context.
// A forgotten one is not a compile error once the signature takes ctx: it is a
// method that accepts the context and then calls Query instead of
// QueryContext. So each is run with a context that is already cancelled, and
// must fail with context.Canceled rather than succeed against the database.
func TestExecutingMethodsHonourContext(t *testing.T) {
	type thing struct {
		ID   int64  `db:"id"`
		Name string `db:"name"`
	}

	methods := map[string]func(ctx context.Context, qb *QueryBuilder) error{
		"Get": func(ctx context.Context, qb *QueryBuilder) error {
			rows, err := qb.Get(ctx)
			if rows != nil {
				rows.Close()
			}
			return err
		},
		"Count": func(ctx context.Context, qb *QueryBuilder) error {
			_, err := qb.Count(ctx)
			return err
		},
		"Exists": func(ctx context.Context, qb *QueryBuilder) error {
			_, err := qb.Exists(ctx)
			return err
		},
		"Insert": func(ctx context.Context, qb *QueryBuilder) error {
			_, err := qb.Insert(ctx, map[string]any{"name": "b"})
			return err
		},
		"InsertGetID": func(ctx context.Context, qb *QueryBuilder) error {
			_, err := qb.InsertGetID(ctx, map[string]any{"name": "b"})
			return err
		},
		"Update": func(ctx context.Context, qb *QueryBuilder) error {
			_, err := qb.Where("id", "=", 1).Update(ctx, map[string]any{"name": "c"})
			return err
		},
		"Delete": func(ctx context.Context, qb *QueryBuilder) error {
			_, err := qb.Where("id", "=", 1).Delete(ctx)
			return err
		},
		"SoftDelete": func(ctx context.Context, qb *QueryBuilder) error {
			_, err := qb.Where("id", "=", 1).SoftDelete(ctx)
			return err
		},
		"Restore": func(ctx context.Context, qb *QueryBuilder) error {
			_, err := qb.Where("id", "=", 1).Restore(ctx)
			return err
		},
		"ForceDelete": func(ctx context.Context, qb *QueryBuilder) error {
			_, err := qb.Where("id", "=", 1).ForceDelete(ctx)
			return err
		},
		"Raw": func(ctx context.Context, qb *QueryBuilder) error {
			rows, err := qb.Raw(ctx, "SELECT id FROM things")
			if rows != nil {
				rows.Close()
			}
			return err
		},
		"RawExec": func(ctx context.Context, qb *QueryBuilder) error {
			_, err := qb.RawExec(ctx, "DELETE FROM things")
			return err
		},
		"Chunk": func(ctx context.Context, qb *QueryBuilder) error {
			return qb.Chunk(ctx, 10, func(*sql.Rows) bool { return false })
		},
		"ChunkByID": func(ctx context.Context, qb *QueryBuilder) error {
			return qb.ChunkByID(ctx, 10, "id", func(*sql.Rows) bool { return false })
		},
		"Transaction": func(ctx context.Context, qb *QueryBuilder) error {
			return qb.Transaction(ctx, func(*QueryBuilder) error { return nil })
		},
		"All": func(ctx context.Context, qb *QueryBuilder) error {
			_, err := All[thing](ctx, qb)
			return err
		},
		"One": func(ctx context.Context, qb *QueryBuilder) error {
			_, err := One[thing](ctx, qb)
			return err
		},
	}

	for name, run := range methods {
		t.Run(name, func(t *testing.T) {
			db := openMemory(t)

			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			err := run(ctx, NewQueryBuilder(db).Table("things"))
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%s with a cancelled context: got %v, want context.Canceled", name, err)
			}

			// And nothing was written: a cancelled request must not leave a row
			// behind or remove one.
			var n int
			if err := db.QueryRow(`SELECT COUNT(*) FROM things WHERE name = 'a' AND deleted_at IS NULL`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			var total int
			if err := db.QueryRow(`SELECT COUNT(*) FROM things`).Scan(&total); err != nil {
				t.Fatal(err)
			}
			if n != 1 || total != 1 {
				t.Fatalf("%s with a cancelled context changed the table: %d untouched rows of %d", name, n, total)
			}
		})
	}
}

// The case the issue is about: the request goes away while its query is
// running. A view over a recursive CTE gives the builder a table that takes
// far longer to count than the test is willing to wait, so the only way this
// returns in time is if the cancellation reaches the driver. If it stops
// reaching it, this test does not fail quickly: it hangs until go test's
// timeout, with this line in the stack.
func TestCancellingTheContextStopsARunningQuery(t *testing.T) {
	db := openMemory(t)
	if _, err := db.Exec(`CREATE VIEW slow AS
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1000000000)
		SELECT i FROM n`); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)

	start := time.Now()
	_, err := NewQueryBuilder(db).Table("slow").Count(ctx)
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("the query ran for %s after its context was cancelled", elapsed)
	}
}
