package database

import (
	"context"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/tenant"
)

func TestWhereInEmptySQL(t *testing.T) {
	for _, d := range []Dialect{DialectQuestion, DialectDollar} {
		q, params, err := NewQueryBuilder(nil).WithDialect(d).Table("orders").
			WhereIn("id", nil).ToSQL()
		if err != nil {
			t.Fatalf("dialect %v: %v", d, err)
		}
		if strings.Contains(q, "IN ()") || !strings.Contains(q, "1 = 0") || len(params) != 0 {
			t.Fatalf("dialect %v: got %q (%v), want 1 = 0 with no params", d, q, params)
		}
	}
}

// WhereIn with a nil or empty slice previously emitted "col IN ()", which
// SQLite accepts as false while PostgreSQL, MySQL and MariaDB reject with a
// syntax error (#375).
func TestWhereInEmptyAcrossEngines(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		dialect := DialectQuestion
		if e.Driver == "pgx" {
			dialect = DialectDollar
		}
		ctx := context.Background()

		if _, err := db.ExecContext(ctx, `CREATE TABLE tjo_qb_in (
			id INT PRIMARY KEY,
			org VARCHAR(32) NOT NULL,
			status VARCHAR(32) NOT NULL,
			name VARCHAR(50) NOT NULL
		)`); err != nil {
			t.Fatalf("create table: %v", err)
		}

		seed := []struct {
			id     int
			org    string
			status string
			name   string
		}{
			{1, "org_1", "paid", "alice"},
			{2, "org_1", "pending", "bob"},
			{3, "org_2", "paid", "carol"},
		}
		for _, r := range seed {
			if _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_in").
				Insert(ctx, map[string]any{"id": r.id, "org": r.org, "status": r.status, "name": r.name}); err != nil {
				t.Fatalf("seed row %d: %v", r.id, err)
			}
		}

		type row struct {
			ID   int    `db:"id"`
			Org  string `db:"org"`
			Name string `db:"name"`
		}

		t.Run("nil and empty slices match nothing without error", func(t *testing.T) {
			for name, vals := range map[string][]any{
				"nil":   nil,
				"empty": {},
			} {
				t.Run(name, func(t *testing.T) {
					n, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_in").
						WhereIn("id", vals).Count(ctx)
					if err != nil || n != 0 {
						t.Fatalf("WhereIn(%s) Count = %d, %v; want 0, nil", name, n, err)
					}
					rows, err := All[row](ctx, NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_in").
						WhereIn("id", vals))
					if err != nil || len(rows) != 0 {
						t.Fatalf("WhereIn(%s) All = %+v, %v; want empty, nil", name, rows, err)
					}
				})
			}
		})

		t.Run("Where and OrWhere keep their meaning", func(t *testing.T) {
			n, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_in").
				Where("status", "=", "paid").
				WhereIn("id", nil).
				Count(ctx)
			if err != nil || n != 0 {
				t.Fatalf("Where + WhereIn(nil) = %d, %v; want 0, nil", n, err)
			}

			rows, err := All[row](ctx, NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_in").
				WhereIn("id", nil).
				OrWhere("id", "=", 2))
			if err != nil || len(rows) != 1 || rows[0].ID != 2 {
				t.Fatalf("WhereIn(nil).OrWhere(id=2) = %+v, %v; want [id=2], nil", rows, err)
			}

			rows, err = All[row](ctx, NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_in").
				Where("id", "=", 1).
				OrWhere("status", "=", "pending").
				WhereIn("id", []any{}))
			if err != nil || len(rows) != 1 || rows[0].ID != 1 {
				t.Fatalf("Where(id=1).OrWhere(pending).WhereIn(empty) = %+v, %v; want [id=1], nil", rows, err)
			}
		})

		t.Run("WithTenancy stays enforced with empty WhereIn and OrWhere", func(t *testing.T) {
			scope := TenantScope{Column: "org", Tables: []string{"tjo_qb_in"}}
			org1Ctx := tenant.With(ctx, "org_1")

			n, err := NewQueryBuilder(db).WithDialect(dialect).WithTenancy(scope).
				Table("tjo_qb_in").
				WhereIn("id", nil).
				Count(org1Ctx)
			if err != nil || n != 0 {
				t.Fatalf("scoped WhereIn(nil) = %d, %v; want 0, nil", n, err)
			}

			// Tenancy wraps (1 = 0 OR status = ?) so org_2's paid row (id=3)
			// must never leak.
			rows, err := All[row](org1Ctx, NewQueryBuilder(db).WithDialect(dialect).WithTenancy(scope).
				Table("tjo_qb_in").
				WhereIn("id", nil).
				OrWhere("status", "=", "paid"))
			if err != nil || len(rows) != 1 || rows[0].ID != 1 || rows[0].Org != "org_1" {
				t.Fatalf("scoped WhereIn(nil).OrWhere(paid) = %+v, %v; want [org_1 id=1], nil", rows, err)
			}
		})

		t.Run("invalid column is still rejected when values is empty", func(t *testing.T) {
			if _, _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_in").
				WhereIn("id; DROP TABLE tjo_qb_in", nil).ToSQL(); err == nil {
				t.Fatal("WhereIn with invalid column and nil values returned nil error, want error")
			}
		})

		t.Run("Update and Delete with empty WhereIn affect zero rows", func(t *testing.T) {
			res, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_in").
				WhereIn("id", nil).
				Update(ctx, map[string]any{"name": "changed"})
			if err != nil {
				t.Fatalf("Update with WhereIn(nil): %v", err)
			}
			if aff, _ := res.RowsAffected(); aff != 0 {
				t.Fatalf("Update with WhereIn(nil) affected %d rows, want 0", aff)
			}

			res, err = NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_in").
				WhereIn("id", []any{}).
				Delete(ctx)
			if err != nil {
				t.Fatalf("Delete with WhereIn(empty): %v", err)
			}
			if aff, _ := res.RowsAffected(); aff != 0 {
				t.Fatalf("Delete with WhereIn(empty) affected %d rows, want 0", aff)
			}

			n, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_in").Count(ctx)
			if err != nil || n != 3 {
				t.Fatalf("row count after no-op Update/Delete = %d, %v; want 3, nil", n, err)
			}
		})
	})
}
