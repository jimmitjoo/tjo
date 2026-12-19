package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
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
		walkChunksByID(t, db, dialect)
	})
}

func walkChunksByID(t *testing.T, db *sql.DB, dialect Dialect) {
	var ids []int
	calls := 0
	err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_chunk").Select("id", "name").
		ChunkByID(context.Background(), 10, "id", func(rows *sql.Rows) bool {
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
// rows.Err).
func TestChunkReportsAnErrorThatEndedTheRows(t *testing.T) {
	db := chunkTable(t, 500)
	for name, chunk := range map[string]func(*QueryBuilder, context.Context, func(*sql.Rows) bool) error{
		"Chunk": func(qb *QueryBuilder, ctx context.Context, fn func(*sql.Rows) bool) error {
			return qb.Chunk(ctx, 500, fn)
		},
		"ChunkByID": func(qb *QueryBuilder, ctx context.Context, fn func(*sql.Rows) bool) error {
			return qb.ChunkByID(ctx, 500, "id", fn)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			err := chunk(NewQueryBuilder(db).WithDialect(DialectQuestion).Table("tjo_qb_chunk").Select("id"), ctx,
				func(rows *sql.Rows) bool {
					rows.Next()
					cancel()
					time.Sleep(50 * time.Millisecond) // database/sql closes the rows on cancel
					for rows.Next() {
					}
					return false // so no next chunk's query sees the cancel instead
				})
			if err == nil {
				t.Errorf("%s returned nil for rows that ended on %v", name, context.Canceled)
			}
		})
	}
}
