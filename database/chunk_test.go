package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
)

func chunkTable(t *testing.T, n int) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "chunk.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE tjo_qb_chunk (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i++ {
		if _, err := db.Exec(`INSERT INTO tjo_qb_chunk (id, name) VALUES (?, ?)`, i, "row"); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

// ChunkByID never moved past its first chunk: lastID stayed 0, so with a
// callback that returns true it read the same rows for ever (#333).
func TestChunkByIDWalksEveryChunkOnce(t *testing.T) {
	containsDatabases(t, func(t *testing.T, db *sql.DB, dialect Dialect) {
		if _, err := db.Exec(`CREATE TABLE tjo_qb_chunk (id INT PRIMARY KEY, name VARCHAR(10) NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Exec(`DROP TABLE tjo_qb_chunk`) })
		for i := 1; i <= 25; i++ {
			if _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_chunk").
				Insert(context.Background(), map[string]interface{}{"id": i, "name": "row"}); err != nil {
				t.Fatal(err)
			}
		}
		// The column as ChunkByID accepts it, bare or with its table, which
		// rows.Columns gives as the bare name.
		for _, column := range []string{"id", "tjo_qb_chunk.id"} {
			t.Run(column, func(t *testing.T) { walkChunksByID(t, db, dialect, column) })
		}
	})
}

// A column quoted with the dialect's own quote is accepted, and rows.Columns
// gives it unquoted; the opposite dialect's quote is rejected (#376).
func TestChunkByIDTakesDialectQuotedColumn(t *testing.T) {
	db := chunkTable(t, 25)
	t.Run("backtick on DialectQuestion", func(t *testing.T) {
		walkChunksByID(t, db, DialectQuestion, "`id`")
	})
	t.Run("double-quote rejected on DialectQuestion", func(t *testing.T) {
		err := NewQueryBuilder(db).WithDialect(DialectQuestion).Table("tjo_qb_chunk").Select("id", "name").
			ChunkByID(context.Background(), 10, `"id"`, func(rows *sql.Rows) bool { return true })
		if err == nil {
			t.Fatal(`ChunkByID("\"id\"") on DialectQuestion returned nil error, want error`)
		}
	})
}

func walkChunksByID(t *testing.T, db *sql.DB, dialect Dialect, column string) {
	var ids []int
	calls := 0
	err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_chunk").Select("id", "name").
		ChunkByID(context.Background(), 10, column, func(rows *sql.Rows) bool {
			if calls++; calls > 10 {
				t.Errorf("the callback ran %d times for 25 rows in chunks of 10", calls)
				return false
			}
			for rows.Next() {
				var id int
				var name string
				if err := rows.Scan(&id, &name); err != nil {
					t.Fatal(err)
				}
				ids = append(ids, id)
			}
			return true
		})
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 25 || ids[0] != 1 || ids[24] != 25 {
		t.Errorf("ChunkByID gave %d rows %v, want 1 to 25 once each", len(ids), ids)
	}
	if calls != 3 {
		t.Errorf("the callback ran %d times, want 3", calls)
	}
}

// A chunk that stopped on an error read as the end of the rows, so Chunk
// and ChunkByID returned nil having processed part of the table (#333, no
// rows.Err). SQLite raises the error itself on row 3 of the view, so the
// rows end on it every time, with no cancel to race.
func TestChunkReportsAnErrorThatEndedTheRows(t *testing.T) {
	db := chunkTable(t, 10)
	if _, err := db.Exec(`CREATE VIEW tjo_qb_chunk_boom AS
		SELECT id, CASE WHEN id = 3 THEN abs(-9223372036854775808) ELSE 0 END AS boom FROM tjo_qb_chunk`); err != nil {
		t.Fatal(err)
	}
	for name, chunk := range map[string]func(*QueryBuilder, func(*sql.Rows) bool) error{
		"Chunk": func(qb *QueryBuilder, fn func(*sql.Rows) bool) error {
			return qb.Chunk(context.Background(), 10, fn)
		},
		"ChunkByID": func(qb *QueryBuilder, fn func(*sql.Rows) bool) error {
			return qb.ChunkByID(context.Background(), 10, "id", fn)
		},
	} {
		t.Run(name, func(t *testing.T) {
			read := 0
			err := chunk(NewQueryBuilder(db).WithDialect(DialectQuestion).Table("tjo_qb_chunk_boom").Select("id", "boom"),
				func(rows *sql.Rows) bool {
					for rows.Next() {
						read++
					}
					// Stop here, so no next chunk's query, which would start
					// at the bad row, reports the error instead of rows.Err.
					return false
				})
			if err == nil {
				t.Errorf("%s returned nil for rows that ended on an error after %d rows", name, read)
			}
		})
	}
}

// Regression (#373): Chunk must preserve the builder's dialect (including
// PostgreSQL $1 placeholders) when the query has Where conditions.
func TestChunkKeepsDialectWithWhere(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		dialect := qbDialect(e.Kind)
		if _, err := db.Exec(`CREATE TABLE tjo_qb_chunk_where (id INT PRIMARY KEY, active INT NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 5; i++ {
			active := 1
			if i == 3 {
				active = 0
			}
			if _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_chunk_where").
				Insert(context.Background(), map[string]any{"id": i, "active": active}); err != nil {
				t.Fatal(err)
			}
		}

		var ids []int
		calls := 0
		err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_chunk_where").
			Select("id").Where("active", "=", 1).OrderBy("id", "ASC").
			Chunk(context.Background(), 2, func(rows *sql.Rows) bool {
				calls++
				if calls > 10 {
					t.Errorf("safety stop tripped after %d calls", calls)
					return false
				}
				for rows.Next() {
					var id int
					if err := rows.Scan(&id); err != nil {
						t.Fatal(err)
					}
					ids = append(ids, id)
				}
				return true
			})
		if err != nil {
			t.Fatalf("Chunk with Where: %v", err)
		}
		if len(ids) != 4 || calls != 2 {
			t.Fatalf("Chunk saw %v in %d calls, want [1 2 4 5] in 2 calls", ids, calls)
		}
	})
}

// Regression (#373): ChunkByID must not start with a hardcoded lastID = 0 bound,
// which skips non-positive integer IDs on every engine and crashes on string
// or UUID primary keys on PostgreSQL.
func TestChunkByIDHandlesNonPositiveAndStringIDs(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		dialect := qbDialect(e.Kind)

		t.Run("non-positive ints", func(t *testing.T) {
			if _, err := db.Exec(`CREATE TABLE tjo_qb_chunk_neg (id INT PRIMARY KEY, name VARCHAR(10) NOT NULL)`); err != nil {
				t.Fatal(err)
			}
			want := []int{-5, 0, 1, 2, 3}
			for _, id := range want {
				if _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_chunk_neg").
					Insert(context.Background(), map[string]any{"id": id, "name": "row"}); err != nil {
					t.Fatal(err)
				}
			}
			var got []int
			calls := 0
			err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_chunk_neg").Select("id", "name").
				ChunkByID(context.Background(), 2, "id", func(rows *sql.Rows) bool {
					calls++
					if calls > 10 {
						t.Errorf("safety stop tripped after %d calls", calls)
						return false
					}
					for rows.Next() {
						var id int
						var name string
						if err := rows.Scan(&id, &name); err != nil {
							t.Fatal(err)
						}
						got = append(got, id)
					}
					return true
				})
			if err != nil {
				t.Fatalf("ChunkByID(non-positive ints): %v", err)
			}
			if len(got) != len(want) || got[0] != -5 || got[1] != 0 || got[4] != 3 || calls != 3 {
				t.Fatalf("got %v in %d calls, want %v in 3 calls", got, calls, want)
			}
		})

		t.Run("string keys", func(t *testing.T) {
			if _, err := db.Exec(`CREATE TABLE tjo_qb_chunk_str (id VARCHAR(36) PRIMARY KEY, name VARCHAR(10) NOT NULL)`); err != nil {
				t.Fatal(err)
			}
			want := []string{"a-01", "b-02", "c-03"}
			for _, id := range want {
				if _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_chunk_str").
					Insert(context.Background(), map[string]any{"id": id, "name": "row"}); err != nil {
					t.Fatal(err)
				}
			}
			var got []string
			calls := 0
			err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_chunk_str").Select("id", "name").
				ChunkByID(context.Background(), 2, "id", func(rows *sql.Rows) bool {
					calls++
					if calls > 10 {
						t.Errorf("safety stop tripped after %d calls", calls)
						return false
					}
					for rows.Next() {
						var id, name string
						if err := rows.Scan(&id, &name); err != nil {
							t.Fatal(err)
						}
						got = append(got, id)
					}
					return true
				})
			if err != nil {
				t.Fatalf("ChunkByID(string keys): %v", err)
			}
			if len(got) != len(want) || got[0] != "a-01" || got[2] != "c-03" || calls != 2 {
				t.Fatalf("got %v in %d calls, want %v in 2 calls", got, calls, want)
			}
		})

		if e.Kind == testdb.KindPostgres {
			t.Run("postgres uuid keys", func(t *testing.T) {
				if _, err := db.Exec(`CREATE TABLE tjo_qb_chunk_uuid (id UUID PRIMARY KEY, name TEXT NOT NULL)`); err != nil {
					t.Fatal(err)
				}
				want := []string{
					"00000000-0000-4000-8000-000000000001",
					"00000000-0000-4000-8000-000000000002",
					"00000000-0000-4000-8000-000000000003",
				}
				for _, id := range want {
					if _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_chunk_uuid").
						Insert(context.Background(), map[string]any{"id": id, "name": "row"}); err != nil {
						t.Fatal(err)
					}
				}
				var got []string
				calls := 0
				err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_chunk_uuid").Select("id", "name").
					ChunkByID(context.Background(), 2, "id", func(rows *sql.Rows) bool {
						calls++
						if calls > 10 {
							t.Errorf("safety stop tripped after %d calls", calls)
							return false
						}
						for rows.Next() {
							var id, name string
							if err := rows.Scan(&id, &name); err != nil {
								t.Fatal(err)
							}
							got = append(got, id)
						}
						return true
					})
				if err != nil {
					t.Fatalf("ChunkByID(uuid keys): %v", err)
				}
				if len(got) != len(want) || got[0] != want[0] || got[2] != want[2] || calls != 2 {
					t.Fatalf("got %v in %d calls, want %v in 2 calls", got, calls, want)
				}
			})
		}
	})
}

// Regression (#373): Chunk and ChunkByID report a mid-chunk read error on both
// SQLite and PostgreSQL (where a view column fails on row 2).
func TestChunkReportsReadErrorAcrossDatabases(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		var expr string
		switch e.Kind {
		case testdb.KindSQLite:
			expr = "CASE WHEN id = 2 THEN abs(-9223372036854775807 - 1) ELSE id END"
		case testdb.KindPostgres:
			expr = "1 / (id - 2)"
		default:
			t.Skip("MySQL/MariaDB have no row-level error in a plain SELECT")
		}
		db := e.Open(t)
		dialect := qbDialect(e.Kind)
		if _, err := db.Exec(`CREATE TABLE tjo_qb_chunk_err (id INT PRIMARY KEY, name VARCHAR(20) NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 3; i++ {
			if _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_chunk_err").
				Insert(context.Background(), map[string]any{"id": i, "name": "row"}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.Exec("CREATE VIEW tjo_qb_chunk_err_v AS SELECT id, " + expr + " AS x FROM tjo_qb_chunk_err"); err != nil {
			t.Fatal(err)
		}

		for name, run := range map[string]func(*QueryBuilder, func(*sql.Rows) bool) error{
			"Chunk": func(qb *QueryBuilder, fn func(*sql.Rows) bool) error {
				return qb.OrderBy("id", "ASC").Chunk(context.Background(), 2, fn)
			},
			"ChunkByID": func(qb *QueryBuilder, fn func(*sql.Rows) bool) error {
				return qb.ChunkByID(context.Background(), 2, "id", fn)
			},
		} {
			t.Run(name, func(t *testing.T) {
				calls := 0
				err := run(NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_chunk_err_v").Select("id", "x"),
					func(rows *sql.Rows) bool {
						calls++
						if calls > 10 {
							return false
						}
						for rows.Next() {
						}
						return true
					})
				if err == nil {
					t.Fatalf("%s returned nil on failing row 2", name)
				}
			})
		}
	})
}

// Regression (#373): ChunkByID stops once a chunk returns fewer than size rows
// instead of issuing an extra empty trailing query.
type queryCountingDB struct {
	DB
	queries int
}

func (c *queryCountingDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.queries++
	return c.DB.QueryContext(ctx, query, args...)
}

func TestChunkByIDStopsOnPartialChunk(t *testing.T) {
	db := chunkTable(t, 3)
	cdb := &queryCountingDB{DB: db}
	calls := 0
	err := newQueryBuilderWithDB(cdb, db).Table("tjo_qb_chunk").Select("id", "name").
		ChunkByID(context.Background(), 2, "id", func(rows *sql.Rows) bool {
			calls++
			if calls > 10 {
				return false
			}
			for rows.Next() {
			}
			return true
		})
	if err != nil {
		t.Fatalf("ChunkByID: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
	// 2 chunks (sizes 2 and 1): stopping on count < size avoids the 3rd empty
	// chunk probe (4 queries instead of 5).
	if cdb.queries > 4 {
		t.Fatalf("queries = %d, want <= 4 (trailing empty chunk query was not skipped)", cdb.queries)
	}
}

type hookDB struct {
	DB
	n    int
	hook func(n int)
}

func (h *hookDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	h.n++
	if h.hook != nil {
		h.hook(h.n)
	}
	return h.DB.QueryContext(ctx, query, args...)
}

// Regression (#373): if a row is inserted below lastID between ChunkByID's
// probe query and its callback query, an unbounded LIMIT query shifts the
// window and silently skips rows at the end of the chunk (and a delete shifts
// the window forward and duplicates the next chunk's first row). Bounding the
// callback query with column <= last keeps both queries on the exact same key
// range.
func TestChunkByIDConcurrentWriteBetweenProbeAndCallback(t *testing.T) {
	t.Run("insert below last does not skip row", func(t *testing.T) {
		db := chunkTable(t, 4)
		h := &hookDB{DB: db}
		h.hook = func(n int) {
			if n == 2 { // callback re-query of chunk 1
				if _, err := db.Exec(`INSERT INTO tjo_qb_chunk (id, name) VALUES (0, 'late')`); err != nil {
					t.Fatal(err)
				}
			}
		}
		seen := map[int64]int{}
		calls := 0
		err := newQueryBuilderWithDB(h, db).Table("tjo_qb_chunk").
			ChunkByID(context.Background(), 2, "id", func(rows *sql.Rows) bool {
				calls++
				for rows.Next() {
					var id int64
					var name string
					if err := rows.Scan(&id, &name); err != nil {
						t.Fatal(err)
					}
					seen[id]++
				}
				return calls < 10
			})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []int64{1, 2, 3, 4} {
			if seen[id] != 1 {
				t.Errorf("row %d seen %d times (seen %v), want 1", id, seen[id], seen)
			}
		}
	})

	t.Run("delete inside chunk does not duplicate next chunk row", func(t *testing.T) {
		db := chunkTable(t, 4)
		h := &hookDB{DB: db}
		h.hook = func(n int) {
			if n == 2 { // callback re-query of chunk 1
				if _, err := db.Exec(`DELETE FROM tjo_qb_chunk WHERE id = 1`); err != nil {
					t.Fatal(err)
				}
			}
		}
		seen := map[int64]int{}
		calls := 0
		err := newQueryBuilderWithDB(h, db).Table("tjo_qb_chunk").
			ChunkByID(context.Background(), 2, "id", func(rows *sql.Rows) bool {
				calls++
				for rows.Next() {
					var id int64
					var name string
					if err := rows.Scan(&id, &name); err != nil {
						t.Fatal(err)
					}
					seen[id]++
				}
				return calls < 10
			})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []int64{2, 3, 4} {
			if seen[id] != 1 {
				t.Errorf("row %d seen %d times (seen %v), want 1", id, seen[id], seen)
			}
		}
	})
}
