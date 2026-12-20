package database

import (
	"context"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
)

func TestBaseSeederBulkInsertAllDatabases(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		db := e.Open(t)

		if _, err := db.ExecContext(ctx, `
			CREATE TABLE tjo_bulk_seed (
				id INT PRIMARY KEY,
				email VARCHAR(191) NOT NULL UNIQUE,
				name VARCHAR(100) NOT NULL
			)
		`); err != nil {
			t.Fatalf("create table on %s: %v", e.Name, err)
		}

		t.Run("inserts three rows and reads them back", func(t *testing.T) {
			seeder := &BaseSeeder{TableName: "tjo_bulk_seed"}
			rows := []map[string]any{
				{"id": 1, "email": "ada@example.com", "name": "Ada"},
				{"id": 2, "email": "grace@example.com", "name": "Grace"},
				{"id": 3, "email": "linus@example.com", "name": "Linus"},
			}
			if err := seeder.BulkInsert(db, rows); err != nil {
				t.Fatalf("BulkInsert on %s: %v", e.Name, err)
			}

			qRows, err := db.QueryContext(ctx, `SELECT id, email, name FROM tjo_bulk_seed ORDER BY id`)
			if err != nil {
				t.Fatalf("query back on %s: %v", e.Name, err)
			}
			defer qRows.Close()

			type gotRow struct {
				id          int
				email, name string
			}
			var got []gotRow
			for qRows.Next() {
				var r gotRow
				if err := qRows.Scan(&r.id, &r.email, &r.name); err != nil {
					t.Fatal(err)
				}
				got = append(got, r)
			}
			if err := qRows.Err(); err != nil {
				t.Fatal(err)
			}
			if len(got) != 3 || got[0].email != "ada@example.com" || got[1].email != "grace@example.com" || got[2].email != "linus@example.com" {
				t.Fatalf("rows on %s = %+v, want 3 seeded rows", e.Name, got)
			}
		})

		t.Run("rolls back all rows when a later row fails", func(t *testing.T) {
			if _, err := db.ExecContext(ctx, `DELETE FROM tjo_bulk_seed`); err != nil {
				t.Fatal(err)
			}
			seeder := &BaseSeeder{TableName: "tjo_bulk_seed"}
			// Row 3 duplicates row 1's UNIQUE email; rows 1 and 2 must roll back.
			rows := []map[string]any{
				{"id": 10, "email": "dup@example.com", "name": "First"},
				{"id": 11, "email": "mid@example.com", "name": "Second"},
				{"id": 12, "email": "dup@example.com", "name": "Duplicate"},
			}
			if err := seeder.BulkInsert(db, rows); err == nil {
				t.Fatalf("BulkInsert on %s succeeded despite duplicate UNIQUE email", e.Name)
			}

			var count int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tjo_bulk_seed`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 0 {
				t.Fatalf("table on %s has %d leftover rows after failed BulkInsert, want 0 (transaction rollback)", e.Name, count)
			}
		})

		t.Run("factory Insert works on every database", func(t *testing.T) {
			if _, err := db.ExecContext(ctx, `DELETE FROM tjo_bulk_seed`); err != nil {
				t.Fatal(err)
			}
			f := NewFactory().Create(2, map[string]any{
				"id":    func(i int) any { return 20 + i },
				"email": func(i int) any { return []string{"f1@example.com", "f2@example.com"}[i] },
				"name":  NewFaker().Name(),
			})
			if err := f.Insert(db, "tjo_bulk_seed"); err != nil {
				t.Fatalf("Factory.Insert on %s: %v", e.Name, err)
			}
			var count int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tjo_bulk_seed`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 2 {
				t.Fatalf("Factory.Insert on %s left %d rows, want 2", e.Name, count)
			}
		})

		t.Run("explicit Dialect and identifier validation", func(t *testing.T) {
			if _, err := db.ExecContext(ctx, `DELETE FROM tjo_bulk_seed`); err != nil {
				t.Fatal(err)
			}
			dialect := DialectQuestion
			if e.Kind == testdb.KindPostgres {
				dialect = DialectDollar
			}
			err := NewFactory().WithDialect(dialect).CreateOne(map[string]any{
				"id":    30,
				"email": "explicit@example.com",
				"name":  "Explicit",
			}).Insert(db, "tjo_bulk_seed")
			if err != nil {
				t.Fatalf("Factory.WithDialect(%v).Insert on %s: %v", dialect, e.Name, err)
			}

			bad := &BaseSeeder{TableName: "tjo_bulk_seed; DROP TABLE tjo_bulk_seed", Dialect: dialect}
			if err := bad.BulkInsert(db, []map[string]any{{"id": 31}}); err == nil {
				t.Fatalf("BulkInsert accepted invalid table name on %s", e.Name)
			}
			badCol := &BaseSeeder{TableName: "tjo_bulk_seed", Dialect: dialect}
			if err := badCol.BulkInsert(db, []map[string]any{{"id; DROP": 31}}); err == nil {
				t.Fatalf("BulkInsert accepted invalid column name on %s", e.Name)
			}
		})
	})
}
