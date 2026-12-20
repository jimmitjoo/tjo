package database

import (
	"context"
	"errors"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/tenant"
)

func TestCountAndExistsAcrossEngines(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		dialect := DialectQuestion
		if e.Driver == "pgx" {
			dialect = DialectDollar
		}
		ctx := context.Background()

		if _, err := db.ExecContext(ctx, `CREATE TABLE tjo_qb_count (
			id INT PRIMARY KEY,
			org VARCHAR(32) NOT NULL,
			status VARCHAR(32) NOT NULL,
			name VARCHAR(50) NOT NULL
		)`); err != nil {
			t.Fatalf("create tjo_qb_count: %v", err)
		}
		if _, err := db.ExecContext(ctx, `CREATE TABLE tjo_qb_count_extra (
			id INT PRIMARY KEY,
			org VARCHAR(32) NOT NULL,
			name VARCHAR(50) NOT NULL
		)`); err != nil {
			t.Fatalf("create tjo_qb_count_extra: %v", err)
		}

		seed := []struct {
			id     int
			org    string
			status string
			name   string
		}{
			{1, "org_1", "paid", "alice"},
			{2, "org_1", "paid", "bob"},
			{3, "org_1", "pending", "carol"},
			{4, "org_2", "paid", "dave"},
			{5, "org_2", "pending", "eve"},
		}
		for _, r := range seed {
			if _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_count").
				Insert(ctx, map[string]any{"id": r.id, "org": r.org, "status": r.status, "name": r.name}); err != nil {
				t.Fatalf("seed main %d: %v", r.id, err)
			}
		}
		extra := []struct {
			id   int
			org  string
			name string
		}{
			{1, "org_1", "alice"},
			{2, "org_1", "frank"},
			{3, "org_2", "grace"},
		}
		for _, r := range extra {
			if _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_count_extra").
				Insert(ctx, map[string]any{"id": r.id, "org": r.org, "name": r.name}); err != nil {
				t.Fatalf("seed extra %d: %v", r.id, err)
			}
		}

		type nameRow struct {
			ID   int    `db:"id"`
			Name string `db:"name"`
		}
		type statusRow struct {
			Status string `db:"status"`
		}

		t.Run("OrderBy alone returns full count", func(t *testing.T) {
			qb := NewQueryBuilder(db).WithDialect(dialect).
				Table("tjo_qb_count").
				OrderBy("name", "ASC")

			n, err := qb.Count(ctx)
			if err != nil || n != 5 {
				t.Fatalf("Count after OrderBy = %d, %v; want 5, nil", n, err)
			}
			ok, err := qb.Exists(ctx)
			if err != nil || !ok {
				t.Fatalf("Exists after OrderBy = %v, %v; want true, nil", ok, err)
			}
		})

		t.Run("Paginate alone returns full count", func(t *testing.T) {
			qb := NewQueryBuilder(db).WithDialect(dialect).
				Table("tjo_qb_count").
				Paginate(2, 2)

			n, err := qb.Count(ctx)
			if err != nil || n != 5 {
				t.Fatalf("Count after Paginate(2, 2) = %d, %v; want 5, nil", n, err)
			}
			ok, err := qb.Exists(ctx)
			if err != nil || !ok {
				t.Fatalf("Exists after Paginate(2, 2) = %v, %v; want true, nil", ok, err)
			}
		})

		t.Run("OrderBy and Paginate return full count and preserve builder", func(t *testing.T) {
			qb := NewQueryBuilder(db).WithDialect(dialect).
				Table("tjo_qb_count").
				Select("id", "name").
				OrderBy("name", "ASC").
				Paginate(2, 2)

			n, err := qb.Count(ctx)
			if err != nil || n != 5 {
				t.Fatalf("Count after OrderBy + Paginate(2, 2) = %d, %v; want 5, nil", n, err)
			}

			ok, err := qb.Exists(ctx)
			if err != nil || !ok {
				t.Fatalf("Exists after OrderBy + Paginate(2, 2) = %v, %v; want true, nil", ok, err)
			}

			// The original builder must still return page 2 ordered by name ASC.
			rows, err := All[nameRow](ctx, qb)
			if err != nil {
				t.Fatalf("All after Count: %v", err)
			}
			if len(rows) != 2 || rows[0].Name != "carol" || rows[1].Name != "dave" {
				t.Fatalf("page 2 after Count = %+v, want [carol dave]", rows)
			}
		})

		t.Run("orderByParams are cleared by Count", func(t *testing.T) {
			qb := NewQueryBuilder(db).WithDialect(dialect).
				Table("tjo_qb_count").
				Where("org", "=", "org_1")
			// Simulate a parameterized ORDER BY (as OrderByVector produces).
			qb.orderBy = append(qb.orderBy, "CASE WHEN name = ? THEN 0 ELSE 1 END")
			qb.orderByParams = append(qb.orderByParams, "bob")

			n, err := qb.Count(ctx)
			if err != nil || n != 3 {
				t.Fatalf("Count with orderByParams = %d, %v; want 3, nil", n, err)
			}
			if len(qb.orderBy) != 1 || len(qb.orderByParams) != 1 {
				t.Fatalf("Count mutated orderBy/orderByParams: %v / %v", qb.orderBy, qb.orderByParams)
			}
		})

		t.Run("failed Count does not mutate original builder", func(t *testing.T) {
			scope := TenantScope{Column: "org", Tables: []string{"tjo_qb_count"}}
			qb := NewQueryBuilder(db).WithDialect(dialect).WithTenancy(scope).
				Table("tjo_qb_count").
				Select("id", "name").
				OrderBy("name", "ASC").
				Paginate(2, 1)

			if _, err := qb.Count(ctx); !errors.Is(err, ErrNoTenant) {
				t.Fatalf("Count without tenant = %v, want ErrNoTenant", err)
			}

			org1Ctx := tenant.With(ctx, "org_1")
			rows, err := All[nameRow](org1Ctx, qb)
			if err != nil {
				t.Fatalf("All after failed Count: %v", err)
			}
			if len(rows) != 1 || rows[0].Name != "bob" {
				t.Fatalf("All after failed Count = %+v, want [bob]", rows)
			}
		})

		t.Run("GROUP BY with Select, OrderBy, Paginate and Having", func(t *testing.T) {
			qb := NewQueryBuilder(db).WithDialect(dialect).
				Table("tjo_qb_count").
				Select("status").
				GroupBy("status").
				OrderBy("status", "ASC").
				Paginate(2, 1)

			n, err := qb.Count(ctx)
			if err != nil || n != 2 {
				t.Fatalf("Count with GROUP BY + Paginate = %d, %v; want 2, nil", n, err)
			}
			ok, err := qb.Exists(ctx)
			if err != nil || !ok {
				t.Fatalf("Exists with GROUP BY = %v, %v; want true, nil", ok, err)
			}
			rows, err := All[statusRow](ctx, qb)
			if err != nil {
				t.Fatalf("All after GROUP BY Count: %v", err)
			}
			if len(rows) != 1 || rows[0].Status != "pending" {
				t.Fatalf("GROUP BY page 2 = %+v, want [pending]", rows)
			}

			// Limit alone (without Offset) on GROUP BY must also be ignored by Count.
			nLim, err := NewQueryBuilder(db).WithDialect(dialect).
				Table("tjo_qb_count").
				Select("status").
				GroupBy("status").
				Limit(1).
				Count(ctx)
			if err != nil || nLim != 2 {
				t.Fatalf("Count with GROUP BY + Limit(1) = %d, %v; want 2, nil", nLim, err)
			}

			// Without Select, GroupBy alone still counts groups on strict engines
			// (PostgreSQL, MySQL ONLY_FULL_GROUP_BY).
			nBare, err := NewQueryBuilder(db).WithDialect(dialect).
				Table("tjo_qb_count").
				GroupBy("status").
				Count(ctx)
			if err != nil || nBare != 2 {
				t.Fatalf("Count with bare GROUP BY = %d, %v; want 2, nil", nBare, err)
			}

			// With HAVING filtering down to 1 group.
			nHaving, err := NewQueryBuilder(db).WithDialect(dialect).
				Table("tjo_qb_count").
				Select("status").
				GroupBy("status").
				Having("COUNT(*)", ">", 2).
				Count(ctx)
			if err != nil || nHaving != 1 {
				t.Fatalf("Count with GROUP BY + HAVING = %d, %v; want 1, nil", nHaving, err)
			}

			// Zero matching groups must return 0, nil (not sql.ErrNoRows).
			nZero, err := NewQueryBuilder(db).WithDialect(dialect).
				Table("tjo_qb_count").
				Select("status").
				Where("status", "=", "nonexistent").
				GroupBy("status").
				Count(ctx)
			if err != nil || nZero != 0 {
				t.Fatalf("Count with 0 groups = %d, %v; want 0, nil", nZero, err)
			}
			okZero, err := NewQueryBuilder(db).WithDialect(dialect).
				Table("tjo_qb_count").
				Select("status").
				Where("status", "=", "nonexistent").
				GroupBy("status").
				Exists(ctx)
			if err != nil || okZero {
				t.Fatalf("Exists with 0 groups = %v, %v; want false, nil", okZero, err)
			}
		})

		t.Run("UNION and UNION ALL with tenancy, filters and pagination", func(t *testing.T) {
			scope := TenantScope{Column: "org", Tables: []string{"tjo_qb_count", "tjo_qb_count_extra"}}
			org1Ctx := tenant.With(ctx, "org_1")

			left := NewQueryBuilder(db).WithDialect(dialect).WithTenancy(scope).
				Table("tjo_qb_count").
				Select("name").
				Where("status", "=", "paid").
				OrderBy("name", "ASC").
				Paginate(2, 2)
			right := NewQueryBuilder(db).WithDialect(dialect).WithTenancy(scope).
				Table("tjo_qb_count_extra").
				Select("name").
				Where("id", ">", 0)

			// Plain UNION (without OrderBy/Paginate) must wrap rather than swap
			// only the left branch's SELECT for COUNT(*).
			plainLeft := NewQueryBuilder(db).WithDialect(dialect).WithTenancy(scope).
				Table("tjo_qb_count").
				Select("name").
				Where("status", "=", "paid")
			nPlainUnion, err := plainLeft.clone().Union(right).Count(org1Ctx)
			if err != nil || nPlainUnion != 3 {
				t.Fatalf("Count with plain UNION + tenancy = %d, %v; want 3, nil", nPlainUnion, err)
			}

			// org_1 paid names: {alice, bob}; org_1 extra names: {alice, frank}.
			// UNION -> 3 distinct names; UNION ALL -> 4 rows.
			nUnion, err := left.clone().Union(right).Count(org1Ctx)
			if err != nil || nUnion != 3 {
				t.Fatalf("Count with UNION + tenancy + Paginate = %d, %v; want 3, nil", nUnion, err)
			}
			nUnionAll, err := left.clone().UnionAll(right).Count(org1Ctx)
			if err != nil || nUnionAll != 4 {
				t.Fatalf("Count with UNION ALL + tenancy + Paginate = %d, %v; want 4, nil", nUnionAll, err)
			}
			ok, err := left.clone().Union(right).Exists(org1Ctx)
			if err != nil || !ok {
				t.Fatalf("Exists with UNION = %v, %v; want true, nil", ok, err)
			}
		})
	})
}
