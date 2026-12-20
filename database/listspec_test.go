package database_test

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/database"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/tenant"
)

func TestListSpecValidationAndRejections(t *testing.T) {
	spec := database.ListSpec{
		Sort: []string{"created_at", "total", "id"},
		Filters: map[string]database.Filter{
			"status":     database.Eq,
			"kind":       database.OneOf("standard", "express"),
			"tag":        database.In.Max(3),
			"total":      database.RangeInt,
			"weight":     database.RangeFloat,
			"created_at": database.RangeTime,
			"sku":        database.Prefix,
			"note":       database.Contains,
			"paid":       database.Bool,
			"priority":   database.Int,
		},
		Default:        "-created_at,id",
		DefaultPerPage: 20,
		MaxPerPage:     50,
		Ignore:         []string{"cursor", "utm_*", "_"},
	}

	base := func() *database.QueryBuilder {
		return database.NewQueryBuilder(nil).Table("orders")
	}

	rejectCases := []struct {
		name      string
		rawQuery  string
		wantParam string
	}{
		{name: "unlisted filter column", rawQuery: "password=secret", wantParam: "password"},
		{name: "bracket operator injection in key", rawQuery: "status[$ne]=paid", wantParam: "status[$ne]"},
		{name: "dot operator injection in key", rawQuery: "total.gte=100", wantParam: "total.gte"},
		{name: "plain key passed to range filter", rawQuery: "total=100", wantParam: "total"},
		{name: "SQL injection in sort", rawQuery: "sort=created_at%3BDROP+TABLE+orders", wantParam: "sort"},
		{name: "unlisted sort column", rawQuery: "sort=-secret_notes", wantParam: "sort"},
		{name: "empty sort direction token", rawQuery: "sort=-", wantParam: "sort"},
		{name: "trailing comma in sort", rawQuery: "sort=total,", wantParam: "sort"},
		{name: "duplicate sort param", rawQuery: "sort=total&sort=id", wantParam: "sort"},
		{name: "operator injection in RangeInt value", rawQuery: "total_min=100+OR+1=1", wantParam: "total_min"},
		{name: "date value passed to RangeInt", rawQuery: "total_min=2026-01-02", wantParam: "total_min"},
		{name: "inverted RangeInt bounds", rawQuery: "total_min=500&total_max=100", wantParam: "total_min"},
		{name: "NaN in RangeFloat", rawQuery: "weight_min=NaN", wantParam: "weight_min"},
		{name: "hex float in RangeFloat", rawQuery: "weight_min=0x1p2", wantParam: "weight_min"},
		{name: "bad timestamp in RangeTime", rawQuery: "created_at_min=not-a-date", wantParam: "created_at_min"},
		{name: "inverted RangeTime bounds", rawQuery: "created_at_min=2026-05-01&created_at_max=2026-04-01", wantParam: "created_at_min"},
		{name: "bad bool value", rawQuery: "paid=yes", wantParam: "paid"},
		{name: "operator injection in Int value", rawQuery: "priority=1+OR+1=1", wantParam: "priority"},
		{name: "disallowed OneOf value", rawQuery: "kind=overnight", wantParam: "kind"},
		{name: "In exceeds max cap", rawQuery: "tag=a&tag=b&tag=c&tag=d", wantParam: "tag"},
		{name: "NUL byte in Eq value", rawQuery: "status=paid%00x", wantParam: "status"},
		{name: "invalid UTF-8 in Eq value", rawQuery: "status=%ff%fe", wantParam: "status"},
		{name: "per_page exceeds MaxPerPage", rawQuery: "per_page=51", wantParam: "per_page"},
		{name: "per_page zero", rawQuery: "per_page=0", wantParam: "per_page"},
		{name: "per_page SQL injection", rawQuery: "per_page=10+OR+1=1", wantParam: "per_page"},
		{name: "page zero", rawQuery: "page=0", wantParam: "page"},
		{name: "page negative", rawQuery: "page=-2", wantParam: "page"},
		{name: "multiple values for Eq", rawQuery: "status=paid&status=pending", wantParam: "status"},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			q, err := url.ParseQuery(tc.rawQuery)
			if err != nil {
				t.Fatalf("ParseQuery(%q): %v", tc.rawQuery, err)
			}
			_, err = spec.Apply(base(), q)
			if err == nil {
				t.Fatalf("Apply(%q) succeeded, want *ListSpecError", tc.rawQuery)
			}
			if !errors.Is(err, database.ErrInvalidListParam) {
				t.Fatalf("errors.Is(err, ErrInvalidListParam) = false for %v", err)
			}
			var le *database.ListSpecError
			if !errors.As(err, &le) {
				t.Fatalf("err = %T (%v), want *database.ListSpecError", err, err)
			}
			if le.Param != tc.wantParam {
				t.Errorf("Param = %q, want %q (err=%v)", le.Param, tc.wantParam, err)
			}
			st, code, msg := le.HTTPProblem()
			if st != 400 || code != "INVALID_LIST_PARAM" || msg == "" {
				t.Errorf("HTTPProblem() = (%d, %q, %q), want (400, INVALID_LIST_PARAM, non-empty)", st, code, msg)
			}
		})
	}

	t.Run("per_page exceeding max includes cap in message", func(t *testing.T) {
		_, err := spec.Apply(base(), url.Values{"per_page": {"500"}})
		var le *database.ListSpecError
		if !errors.As(err, &le) || !strings.Contains(le.Message, "50") {
			t.Fatalf("err = %v, want message naming max 50", err)
		}
	})

	t.Run("ignored exact and prefix params are accepted", func(t *testing.T) {
		q := url.Values{
			"cursor":     {"abc"},
			"utm_source": {"newsletter"},
			"utm_medium": {"email"},
			"_":          {"123456"},
			"status":     {"paid"},
		}
		qb, err := spec.Apply(base(), q)
		if err != nil {
			t.Fatalf("Apply with ignored params: %v", err)
		}
		sqlStr, params, err := qb.ToSQL()
		if err != nil {
			t.Fatalf("ToSQL: %v", err)
		}
		if !strings.Contains(sqlStr, "WHERE (status = ?)") || !strings.Contains(sqlStr, "ORDER BY created_at DESC, id ASC") {
			t.Errorf("unexpected SQL: %s", sqlStr)
		}
		if len(params) != 1 || params[0] != "paid" {
			t.Errorf("params = %v, want [paid]", params)
		}
	})

	t.Run("spec rejects misconfigured colliding filter names", func(t *testing.T) {
		bad := database.ListSpec{
			Filters: map[string]database.Filter{
				"total":     database.RangeInt,
				"total_min": database.Int,
			},
		}
		if _, err := bad.Apply(base(), url.Values{}); err == nil {
			t.Fatal("expected collision error between total Range and total_min filter")
		}
	})

	t.Run("spec rejects invalid SQL identifier in Sort", func(t *testing.T) {
		bad := database.ListSpec{
			Sort: []string{"created_at; DROP TABLE orders"},
		}
		if _, err := bad.Apply(base(), url.Values{}); err == nil {
			t.Fatal("expected invalid identifier error for Sort allowlist")
		}
	})
}

func TestListSpecAcrossEnginesWithTenancyAndOrWhere(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		db := e.Open(t)
		dialect := database.DialectQuestion
		if e.Driver == "pgx" {
			dialect = database.DialectDollar
		}

		ddl := `CREATE TABLE listspec_orders (
			id INTEGER PRIMARY KEY,
			organization_id VARCHAR(64) NOT NULL,
			status VARCHAR(32) NOT NULL,
			total BIGINT NOT NULL,
			sku VARCHAR(64) NOT NULL,
			note VARCHAR(128) NOT NULL,
			paid BOOLEAN NOT NULL,
			created_at TIMESTAMP NOT NULL
		)`
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			t.Fatalf("create table: %v", err)
		}

		t1 := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
		t2 := time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)
		t3 := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

		type row struct {
			id      int
			org     string
			status  string
			total   int64
			sku     string
			note    string
			paid    bool
			created time.Time
		}
		seed := []row{
			{1, "acme", "paid", 1000, "COF_100%", "espresso grinder", true, t1},
			{2, "acme", "paid", 2500, "COF_200", "pour over kettle", true, t2},
			{3, "acme", "pending", 4000, "TEA_300", "green tea", false, t3},
			{4, "globex", "paid", 1500, "COF_100%", "espresso secret", true, t2},
			{5, "globex", "paid", 9999, "COF_999", "globex vip", true, t3},
			{6, "acme", "paid", 9000, "COF_900", "above range cap", true, t3},
		}
		for _, r := range seed {
			qb := database.NewQueryBuilder(db).WithDialect(dialect).Table("listspec_orders")
			if _, err := qb.Insert(ctx, map[string]any{
				"id":              r.id,
				"organization_id": r.org,
				"status":          r.status,
				"total":           r.total,
				"sku":             r.sku,
				"note":            r.note,
				"paid":            r.paid,
				"created_at":      r.created,
			}); err != nil {
				t.Fatalf("seed row %d: %v", r.id, err)
			}
		}

		scope := database.TenantScope{
			Column: "organization_id",
			Tables: []string{"listspec_orders"},
		}
		spec := database.ListSpec{
			Sort: []string{"created_at", "total", "id"},
			Filters: map[string]database.Filter{
				"status":     database.Eq,
				"statuses":   database.In.Column("status"),
				"total":      database.Range,
				"sku":        database.Prefix,
				"note":       database.Contains,
				"paid":       database.Bool,
				"created_at": database.RangeTime,
			},
			Default:        "-total,id",
			DefaultPerPage: 10,
			MaxPerPage:     100,
		}

		type orderRow struct {
			ID    int    `db:"id"`
			OrgID string `db:"organization_id"`
			Total int64  `db:"total"`
		}

		acmeCtx := tenant.With(ctx, "acme")

		t.Run("tenant scope + OrWhere + ListSpec filters never leak another tenant", func(t *testing.T) {
			// Even with a caller OrWhere, tenancy stays outside AND ListSpec
			// filters stay parenthesized so globex rows never leak.
			base := database.NewQueryBuilder(db).
				WithDialect(dialect).
				WithTenancy(scope).
				Table("listspec_orders").
				Where("status", "=", "paid").
				OrWhere("status", "=", "pending")

			q := url.Values{
				"total_min": {"1000"},
				"total_max": {"3000"},
				"paid":      {"true"},
				"sort":      {"-total,id"},
			}
			qb, err := spec.Apply(base, q)
			if err != nil {
				t.Fatalf("Apply: %v", err)
			}
			got, err := database.All[orderRow](acmeCtx, qb)
			if err != nil {
				t.Fatalf("All: %v", err)
			}
			if len(got) != 2 || got[0].ID != 2 || got[1].ID != 1 {
				t.Fatalf("got %+v, want acme orders [2, 1] (no globex leak)", got)
			}
			for _, o := range got {
				if o.OrgID != "acme" {
					t.Fatalf("tenant leak: got org %q", o.OrgID)
				}
			}
		})

		t.Run("Prefix escapes literal % and _ metacharacters", func(t *testing.T) {
			base := database.NewQueryBuilder(db).WithDialect(dialect).WithTenancy(scope).Table("listspec_orders")
			qb, err := spec.Apply(base, url.Values{"sku": {"COF_100%"}})
			if err != nil {
				t.Fatalf("Apply: %v", err)
			}
			got, err := database.All[orderRow](acmeCtx, qb)
			if err != nil {
				t.Fatalf("All: %v", err)
			}
			if len(got) != 1 || got[0].ID != 1 {
				t.Fatalf("Prefix with literal %% and _: got %+v, want only id=1", got)
			}
		})

		t.Run("In with Column override + ApplyFilters Count + pagination", func(t *testing.T) {
			base := database.NewQueryBuilder(db).WithDialect(dialect).WithTenancy(scope).Table("listspec_orders")
			q := url.Values{
				"statuses": {"paid", "pending"},
				"sort":     {"total,id"},
				"page":     {"2"},
				"per_page": {"1"},
			}
			countQB, err := spec.ApplyFilters(base, q)
			if err != nil {
				t.Fatalf("ApplyFilters: %v", err)
			}
			totalCount, err := countQB.Count(acmeCtx)
			if err != nil {
				t.Fatalf("Count: %v", err)
			}
			if totalCount != 4 {
				t.Fatalf("totalCount = %d, want 4 acme rows", totalCount)
			}

			pageQB, err := spec.Apply(base, q)
			if err != nil {
				t.Fatalf("Apply: %v", err)
			}
			got, err := database.All[orderRow](acmeCtx, pageQB)
			if err != nil {
				t.Fatalf("All: %v", err)
			}
			if len(got) != 1 || got[0].ID != 2 {
				t.Fatalf("page 2 per_page 1 got %+v, want [id=2]", got)
			}
		})

		t.Run("RangeTime filters dates cleanly", func(t *testing.T) {
			base := database.NewQueryBuilder(db).WithDialect(dialect).WithTenancy(scope).Table("listspec_orders")
			qb, err := spec.Apply(base, url.Values{
				"created_at_min": {"2026-02-01"},
				"created_at_max": {"2026-02-28"},
			})
			if err != nil {
				t.Fatalf("Apply: %v", err)
			}
			got, err := database.All[orderRow](acmeCtx, qb)
			if err != nil {
				t.Fatalf("All: %v", err)
			}
			if len(got) != 1 || got[0].ID != 2 {
				t.Fatalf("RangeTime got %+v, want [id=2]", got)
			}
		})
	})
}

func TestListSpecLikeEscaping(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		dialect := database.DialectQuestion
		if e.Driver == "pgx" {
			dialect = database.DialectDollar
		}
		ctx := context.Background()

		ddl := `CREATE TABLE listspec_like (
			id INTEGER PRIMARY KEY,
			label VARCHAR(64) NOT NULL,
			note VARCHAR(64) NOT NULL
		)`
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			t.Fatalf("create table: %v", err)
		}

		rows := []struct {
			id    int
			label string
			note  string
		}{
			{1, "50%", "save 50% now"},
			{2, "500", "save 500 now"},
			{3, "5_", "code 5_ ok"},
			{4, "5a", "code 5a ok"},
			{5, "!", "bang ! here"},
			{6, "a", "bang a here"},
		}
		for _, r := range rows {
			qb := database.NewQueryBuilder(db).WithDialect(dialect).Table("listspec_like")
			if _, err := qb.Insert(ctx, map[string]any{
				"id":    r.id,
				"label": r.label,
				"note":  r.note,
			}); err != nil {
				t.Fatalf("seed row %d: %v", r.id, err)
			}
		}

		spec := database.ListSpec{
			Sort: []string{"id"},
			Filters: map[string]database.Filter{
				"label": database.Prefix,
				"note":  database.Contains,
			},
			Default: "id",
		}

		type likeRow struct {
			ID    int    `db:"id"`
			Label string `db:"label"`
		}

		cases := []struct {
			name   string
			query  url.Values
			wantID int
		}{
			{"prefix literal percent", url.Values{"label": {"50%"}}, 1},
			{"prefix literal underscore", url.Values{"label": {"5_"}}, 3},
			{"prefix literal escape char", url.Values{"label": {"!"}}, 5},
			{"contains literal percent", url.Values{"note": {"50%"}}, 1},
			{"contains literal underscore", url.Values{"note": {"5_"}}, 3},
			{"contains literal escape char", url.Values{"note": {"!"}}, 5},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				base := database.NewQueryBuilder(db).WithDialect(dialect).Table("listspec_like")
				qb, err := spec.Apply(base, tc.query)
				if err != nil {
					t.Fatalf("Apply(%v): %v", tc.query, err)
				}
				got, err := database.All[likeRow](ctx, qb)
				if err != nil {
					t.Fatalf("All(%v): %v", tc.query, err)
				}
				if len(got) != 1 || got[0].ID != tc.wantID {
					t.Fatalf("query %v returned %+v, want only id=%d", tc.query, got, tc.wantID)
				}
			})
		}
	})
}
