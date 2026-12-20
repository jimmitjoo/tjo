package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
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
