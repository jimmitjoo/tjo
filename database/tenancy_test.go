package database

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/tenant"
)

var shopScope = TenantScope{Column: "organization_id", Tables: []string{"orders", "customers"}}

// tenantDB is two tenants' orders and customers, and a table no tenant owns.
// Order 2 belongs to org_1 but names org_2's customer: data that a join must
// not follow across tenants.
func tenantDB(t *testing.T, e testdb.Engine) (*sql.DB, func() *QueryBuilder) {
	t.Helper()
	db, d := e.Open(t), qbDialect(e.Kind)
	for _, s := range []string{
		`CREATE TABLE orders (id INTEGER PRIMARY KEY, organization_id VARCHAR(64) NOT NULL, customer_id INTEGER, total INTEGER NOT NULL, deleted_at TIMESTAMP NULL)`,
		`CREATE TABLE customers (id INTEGER PRIMARY KEY, organization_id VARCHAR(64) NOT NULL, name VARCHAR(64) NOT NULL)`,
		`CREATE TABLE notes (id INTEGER PRIMARY KEY, body VARCHAR(64) NOT NULL)`,
		`INSERT INTO customers (id, organization_id, name) VALUES (1, 'org_1', 'ada'), (2, 'org_2', 'bob')`,
		`INSERT INTO orders (id, organization_id, customer_id, total) VALUES (1, 'org_1', 1, 10), (2, 'org_1', 2, 20), (3, 'org_2', 2, 30)`,
		`INSERT INTO notes (id, body) VALUES (1, 'n')`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return db, func() *QueryBuilder { return NewQueryBuilder(db).WithDialect(d).WithTenancy(shopScope) }
}

func ids(t *testing.T, rows *sql.Rows, err error) []int64 {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []int64
	cols, _ := rows.Columns()
	for rows.Next() {
		dest := make([]any, len(cols))
		var id int64
		dest[0] = &id
		for i := 1; i < len(cols); i++ {
			dest[i] = new(any)
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// Done when (#171): a query on a tenant-owned table, with no condition on the
// tenant, returns only the request's tenant's rows, through the router.
func TestTenantOwnedQueriesThroughTheRouter(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		_, newQB := tenantDB(t, e)
		r := chi.NewRouter()
		r.Use(tenant.Middleware(tenant.Config{Resolve: tenant.Header("X-Tenant"), Authorize: func(*http.Request, string) error { return nil }}))
		r.Get("/orders", func(w http.ResponseWriter, r *http.Request) {
			n, err := newQB().Table("orders").Count(r.Context())
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			fmt.Fprint(w, n)
		})
		for tenantID, want := range map[string]string{"org_1": "2", "org_2": "1", "org_3": "0"} {
			req := httptest.NewRequest("GET", "/orders", nil)
			req.Header.Set("X-Tenant", tenantID)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != 200 || w.Body.String() != want {
				t.Errorf("%s: %d %q, want %s", tenantID, w.Code, w.Body, want)
			}
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/orders", nil))
		if w.Code != 500 || !strings.Contains(w.Body.String(), ErrNoTenant.Error()) {
			t.Errorf("no tenant: %d %q", w.Code, w.Body)
		}
	})
}

func TestTenantScopedReads(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db, newQB := tenantDB(t, e)
		ctx := tenant.With(context.Background(), "org_1")

		if got := getIDs(t, ctx, newQB().Table("orders").Select("id")); !slices.Equal(got, []int64{1, 2}) {
			t.Errorf("Get %v", got)
		}
		// An OrWhere cannot widen the tenant's condition.
		if got := getIDs(t, ctx, newQB().Table("orders").Select("id").Where("total", ">", 0).OrWhere("id", "=", 3)); !slices.Equal(got, []int64{1, 2}) {
			t.Errorf("OrWhere %v", got)
		}
		if n, err := newQB().Table("orders").Count(ctx); err != nil || n != 2 {
			t.Errorf("Count %d %v", n, err)
		}
		if ok, err := newQB().Table("orders").Where("id", "=", 3).Exists(ctx); err != nil || ok {
			t.Errorf("Exists(3) %v %v", ok, err)
		}
		if got := getIDs(t, ctx, newQB().Table("orders").Select("id").Paginate(1, 10)); !slices.Equal(got, []int64{1, 2}) {
			t.Errorf("Paginate %v", got)
		}
		var chunked, byID []int64
		if err := newQB().Table("orders").Select("id").OrderBy("id", "ASC").Chunk(ctx, 1, func(rows *sql.Rows) bool {
			chunked = append(chunked, ids(t, rows, nil)...)
			return true
		}); err != nil {
			t.Fatal(err)
		}
		if err := newQB().Table("orders").Select("id").ChunkByID(ctx, 1, "id", func(rows *sql.Rows) bool {
			byID = append(byID, ids(t, rows, nil)...)
			return true
		}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(chunked, []int64{1, 2}) || !slices.Equal(byID, []int64{1, 2}) {
			t.Errorf("Chunk %v, ChunkByID %v", chunked, byID)
		}
		type order struct {
			ID int64 `db:"id"`
		}
		if all, err := All[order](ctx, newQB().Table("orders").Select("id")); err != nil || len(all) != 2 {
			t.Errorf("All %v %v", all, err)
		}

		// A LEFT JOIN onto a tenant-owned table keeps its own rows and never
		// another tenant's, even with an OR in the ON (the tenant's condition
		// is outside its parentheses), and with a parameter after it.
		rows, err := newQB().Table("orders").Select("orders.id", "customers.name").
			LeftJoin("customers", "orders.customer_id = customers.id OR customers.id = orders.total").
			Where("orders.total", ">", 0).Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for rows.Next() {
			var id int64
			var name sql.NullString
			if err := rows.Scan(&id, &name); err != nil {
				t.Fatal(err)
			}
			names = append(names, fmt.Sprint(id, name.String))
		}
		rows.Close()
		if slices.ContainsFunc(names, func(s string) bool { return strings.Contains(s, "bob") }) || len(names) != 2 {
			t.Errorf("LEFT JOIN %v", names)
		}
		// A RIGHT JOIN returns the right table's rows whatever the ON says, so
		// a tenant-owned right table is scoped in the WHERE.
		if got := getIDs(t, ctx, newQB().Table("customers").Select("orders.id").RightJoin("orders", "customers.id = orders.customer_id")); slices.Contains(got, 3) {
			t.Errorf("RIGHT JOIN %v", got)
		}
		if got := getIDs(t, ctx, newQB().Table("notes").Select("orders.id").RightJoin("orders", "notes.id = orders.id")); !slices.Equal(got, []int64{1, 2}) {
			t.Errorf("RIGHT JOIN from a table no tenant owns: %v", got)
		}
		// Both sides of a UNION are scoped, a side built without tenancy too,
		// and PostgreSQL's placeholders are numbered once across both.
		plain := NewQueryBuilder(db).WithDialect(qbDialect(e.Kind)).Table("orders").Select("id")
		if got := getIDs(t, ctx, newQB().Table("orders").Select("id").Where("id", ">", 0).Union(plain.Where("id", ">", 0))); !slices.Equal(got, []int64{1, 2}) {
			t.Errorf("UNION %v", got)
		}
		if got := getIDs(t, ctx, newQB().HasMany("orders", "customer_id", 2).Select("id")); !slices.Equal(got, []int64{2}) {
			t.Errorf("HasMany %v", got)
		}
		if got := getIDs(t, ctx, newQB().BelongsTo("customers", "customer_id", 2).Select("id")); len(got) != 0 {
			t.Errorf("BelongsTo another tenant's customer: %v", got)
		}
		// A table no tenant owns needs no tenant.
		if n, err := newQB().Table("notes").Count(context.Background()); err != nil || n != 1 {
			t.Errorf("notes %d %v", n, err)
		}
	})
}

func TestTenantScopedWrites(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db, newQB := tenantDB(t, e)
		ctx := tenant.With(context.Background(), "org_1")
		raw := func(q string) string {
			var s string
			if err := db.QueryRow(q).Scan(&s); err != nil {
				t.Fatal(err)
			}
			return strings.TrimSpace(s)
		}

		if _, err := newQB().Table("orders").Where("id", "=", 3).Update(ctx, map[string]any{"total": 99}); err != nil {
			t.Fatal(err)
		}
		if _, err := newQB().Table("orders").Where("id", "=", 3).SoftDelete(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := newQB().Table("orders").Where("id", "=", 3).Delete(ctx); err != nil {
			t.Fatal(err)
		}
		if got := raw(`SELECT CAST(total AS CHAR(8)) FROM orders WHERE id = 3 AND deleted_at IS NULL`); got != "30" {
			t.Errorf("another tenant's order: %s", got)
		}
		if _, err := newQB().Table("orders").Where("id", "=", 1).Update(ctx, map[string]any{"total": 11}); err != nil {
			t.Fatal(err)
		}
		if got := raw(`SELECT CAST(total AS CHAR(8)) FROM orders WHERE id = 1`); got != "11" {
			t.Errorf("own order: %s", got)
		}
		for _, col := range []string{"organization_id", "Organization_ID"} {
			if _, err := newQB().Table("orders").Where("id", "=", 1).Update(ctx, map[string]any{col: "org_2"}); !errors.Is(err, ErrTenantColumn) {
				t.Errorf("Update of %s: %v", col, err)
			}
		}

		data := map[string]any{"id": 4, "customer_id": 1, "total": 5}
		if _, err := newQB().Table("orders").Insert(ctx, data); err != nil {
			t.Fatal(err)
		}
		if len(data) != 3 {
			t.Errorf("Insert changed the caller's map: %v", data)
		}
		if got := raw(`SELECT organization_id FROM orders WHERE id = 4`); got != "org_1" {
			t.Errorf("Insert stamped %q", got)
		}
		if _, err := newQB().Table("orders").Insert(ctx, map[string]any{"id": 5, "total": 1, "ORGANIZATION_ID": "org_2"}); !errors.Is(err, ErrTenantMismatch) {
			t.Errorf("Insert for another tenant: %v", err)
		}
		if _, err := newQB().Table("orders").Insert(ctx, map[string]any{"id": 6, "total": 1, "organization_id": "org_1"}); err != nil {
			t.Errorf("Insert naming its own tenant: %v", err)
		}
		if _, err := newQB().Table("orders").InsertGetID(ctx, map[string]any{"id": 7, "total": 1}); err != nil {
			t.Fatal(err)
		}
		if got := raw(`SELECT organization_id FROM orders WHERE id = 7`); got != "org_1" {
			t.Errorf("InsertGetID stamped %q", got)
		}
	})
}

// No tenant in the context is an error before any SQL runs, for every
// statement on a tenant-owned table.
func TestTenantOwnedFailsClosed(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		_, newQB := tenantDB(t, e)
		for _, ctx := range []context.Context{context.Background(), tenant.With(context.Background(), ""), tenant.All(context.Background(), " ")} {
			_, err1 := newQB().Table("orders").Get(ctx)
			_, err2 := newQB().Table("orders").Count(ctx)
			_, err3 := newQB().Table("orders").Update(ctx, map[string]any{"total": 0})
			_, err4 := newQB().Table("orders").Delete(ctx)
			_, err5 := newQB().Table("orders").Insert(ctx, map[string]any{"id": 9, "total": 0})
			_, err6 := newQB().Table("notes").Join("orders", "notes.id = orders.id").Get(ctx)
			_, _, err7 := newQB().Table("orders").ToSQL()
			for i, err := range []error{err1, err2, err3, err4, err5, err6, err7} {
				if !errors.Is(err, ErrNoTenant) {
					t.Errorf("statement %d: %v", i+1, err)
				}
			}
		}
		if n, _ := newQB().Table("orders").AllTenants("test").Count(context.Background()); n != 3 {
			t.Errorf("rows changed: %d", n)
		}
	})
}

func TestCrossTenantIsExplicitAndLogged(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		_, newQB := tenantDB(t, e)
		var buf bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		t.Cleanup(func() { slog.SetDefault(old) })

		if n, err := newQB().Table("orders").Count(tenant.All(context.Background(), "nightly report")); err != nil || n != 3 {
			t.Errorf("All: %d %v", n, err)
		}
		if !strings.Contains(buf.String(), "cross-tenant") || !strings.Contains(buf.String(), "nightly report") {
			t.Errorf("not logged: %s", buf.String())
		}
		if n, err := newQB().Table("orders").AllTenants("backfill").Count(context.Background()); err != nil || n != 3 {
			t.Errorf("AllTenants: %d %v", n, err)
		}
		if _, err := newQB().Table("orders").AllTenants("").Count(context.Background()); err == nil {
			t.Error("AllTenants without a reason")
		}
		if n, err := newQB().Table("orders").ForTenant("org_2").Count(context.Background()); err != nil || n != 1 {
			t.Errorf("ForTenant: %d %v", n, err)
		}
		// A statement's override does not outlive its Table.
		qb := newQB()
		qb.Table("orders").AllTenants("one statement")
		if _, err := qb.Table("customers").Count(context.Background()); !errors.Is(err, ErrNoTenant) {
			t.Errorf("AllTenants leaked onto the next Table: %v", err)
		}
		// Transaction keeps the tenancy.
		ctx := tenant.With(context.Background(), "org_1")
		err := newQB().Transaction(ctx, func(tx *QueryBuilder) error {
			if n, err := tx.Table("orders").Count(ctx); err != nil || n != 2 {
				t.Errorf("in a transaction: %d %v", n, err)
			}
			if _, err := tx.Table("orders").Count(context.Background()); !errors.Is(err, ErrNoTenant) {
				t.Errorf("in a transaction without a tenant: %v", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestTenantsInParallel(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		_, newQB := tenantDB(t, e)
		var wg sync.WaitGroup
		for i := range 20 {
			id, want := "org_1", int64(2)
			if i%2 == 1 {
				id, want = "org_2", 1
			}
			wg.Go(func() {
				if n, err := newQB().Table("orders").Count(tenant.With(context.Background(), id)); err != nil || n != want {
					t.Errorf("%s: %d %v", id, n, err)
				}
			})
		}
		wg.Wait()
	})
}

func TestTenantScopeIsValidated(t *testing.T) {
	for _, s := range []TenantScope{
		{Column: "org; drop", Tables: []string{"orders"}},
		{Column: "org", Tables: []string{"orders x"}},
		{Tables: []string{"orders"}},
		{Column: "org", Columns: map[string]string{"invoices": ""}},
		{Column: "org", Columns: map[string]string{"invoices": "a b"}},
	} {
		if _, _, err := NewQueryBuilder(nil).WithTenancy(s).Table("orders").ForTenant("t").ToSQL(); err == nil || errors.Is(err, ErrNoTenant) {
			t.Errorf("%+v: %v", s, err)
		}
	}
	// Columns' tables are tenant-owned without being listed twice.
	q, _, err := NewQueryBuilder(nil).WithTenancy(TenantScope{Columns: map[string]string{"invoices": "org"}}).Table("invoices").ToSQLContext(tenant.With(context.Background(), "t"))
	if err != nil || !strings.Contains(q, "invoices.org = ?") {
		t.Errorf("Columns: %q %v", q, err)
	}
}

func getIDs(t *testing.T, ctx context.Context, qb *QueryBuilder) []int64 {
	t.Helper()
	rows, err := qb.Get(ctx)
	return ids(t, rows, err)
}

// A UNION with parameters on both sides is numbered once across them on
// PostgreSQL, with or without tenancy: the side used to restart at $1.
func TestUnionPlaceholdersAreNumberedOnce(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db, _ := tenantDB(t, e)
		d := qbDialect(e.Kind)
		side := NewQueryBuilder(db).WithDialect(d).Table("notes").Select("id").Where("body", "=", "n")
		got := getIDs(t, context.Background(), NewQueryBuilder(db).WithDialect(d).Table("notes").Select("id").Where("id", "=", 1).Union(side))
		if !slices.Equal(got, []int64{1}) {
			t.Errorf("UNION %v", got)
		}
	})
}

// A builder without tenancy that UNIONs a tenant-owned side is still scoped:
// the scope is the statement's, not its left side's (review of #549).
func TestUnscopedLeftUnionsAScopedRight(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db, newQB := tenantDB(t, e)
		plain := func() *QueryBuilder {
			return NewQueryBuilder(db).WithDialect(qbDialect(e.Kind)).Table("notes").Select("id").Where("id", "=", 99)
		}
		if _, err := plain().Union(newQB().Table("orders").Select("id")).Get(context.Background()); !errors.Is(err, ErrNoTenant) {
			t.Errorf("no tenant: %v", err)
		}
		got := getIDs(t, tenant.With(context.Background(), "org_1"), plain().Union(newQB().Table("orders").Select("id")))
		if !slices.Equal(got, []int64{1, 2}) {
			t.Errorf("org_1: %v", got)
		}
	})
}

// A WithTenancy that was refused stays refused on every builder made from
// it: it never becomes a builder with no tenancy at all (review of #549).
func TestARefusedTenancyFailsClosedEverywhere(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db, _ := tenantDB(t, e)
		ctx := tenant.With(context.Background(), "org_1")
		bad := func() *QueryBuilder {
			return NewQueryBuilder(db).WithDialect(qbDialect(e.Kind)).WithTenancy(TenantScope{Column: "bad;col", Tables: []string{"orders"}})
		}
		b := bad()
		for i := range 2 {
			if n, err := b.Table("orders").Count(ctx); err == nil {
				t.Errorf("Table #%d: count %d", i+1, n)
			}
		}
		if n, err := bad().HasMany("orders", "customer_id", 2).Count(ctx); err == nil {
			t.Errorf("HasMany: count %d", n)
		}
		if n, err := bad().Table("customers").BelongsTo("orders", "id", 1).Count(ctx); err == nil {
			t.Errorf("BelongsTo: count %d", n)
		}
		err := bad().Transaction(ctx, func(tx *QueryBuilder) error {
			n, err := tx.Table("orders").Count(ctx)
			if err == nil {
				t.Errorf("Transaction: count %d", n)
			}
			return err
		})
		if err == nil {
			t.Error("Transaction ran")
		}
		if _, err := NewQueryBuilder(db).WithDialect(qbDialect(e.Kind)).Table("notes").Union(bad().Table("orders")).Get(ctx); err == nil {
			t.Error("UNION side with a refused tenancy ran")
		}
		// A second Table clears the side's own error, never its tenancy.
		side := bad()
		side.Table("notes")
		side.Table("orders").Select("id")
		if _, err := NewQueryBuilder(db).WithDialect(qbDialect(e.Kind)).Table("notes").Select("id").Union(side).Get(ctx); err == nil {
			t.Error("UNION side with a refused tenancy, after a second Table, ran")
		}
	})
}

// Every spelling of the tenant column in an insert is checked, not the one
// map order visits last (review of #549).
func TestInsertChecksEveryCaseOfTheTenantColumn(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		_, newQB := tenantDB(t, e)
		ctx := tenant.With(context.Background(), "org_1")
		for i := range 40 {
			_, err := newQB().Table("orders").Insert(ctx, map[string]interface{}{"id": 100 + i, "total": 1, "organization_id": "org_1", "Organization_ID": "org_2"})
			if !errors.Is(err, ErrTenantMismatch) {
				t.Fatalf("try %d: %v", i, err)
			}
		}
		all := tenant.All(context.Background(), "backfill")
		if _, err := newQB().Table("orders").Insert(all, map[string]interface{}{"id": 201, "total": 1}); !errors.Is(err, ErrNoTenant) {
			t.Errorf("across tenants without the column: %v", err)
		}
		for _, v := range []interface{}{nil, ""} {
			if _, err := newQB().Table("orders").Insert(all, map[string]interface{}{"id": 200, "total": 1, "organization_id": v}); !errors.Is(err, ErrNoTenant) {
				t.Errorf("across tenants with %#v: %v", v, err)
			}
		}
	})
}
