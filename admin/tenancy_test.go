package admin

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/database"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/tenant"
)

type tnCustomer struct {
	ID       int    `db:"id,omitempty"`
	TenantID string `db:"tenant_id"`
	Name     string `db:"name"`
}

type tnInvoice struct {
	ID         int    `db:"id,omitempty"`
	TenantID   string `db:"tenant_id"`
	CustomerID int    `db:"customer_id" admin:"belongsTo=tn_customers.id:name"`
	RegionID   int    `db:"region_id" admin:"belongsTo=tn_regions.id:name"`
	Note       string `db:"note"`
}

type tnCountry struct {
	ID   int    `db:"id,omitempty"`
	Name string `db:"name"`
}

// tn_regions is tenant-owned and not a resource of the panel: an invoice
// links to it all the same.
var tnScope = database.TenantScope{Column: "tenant_id", Tables: []string{"tn_customers", "tn_invoices", "tn_regions"}}

// tenancyDatabases runs fn on every engine with two tenants' customers and
// invoices, and a shared table of countries.
func tenancyDatabases(t *testing.T, fn func(t *testing.T, db *sql.DB, driver string)) {
	t.Helper()
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		id, text := "INTEGER PRIMARY KEY AUTOINCREMENT", "VARCHAR(191)"
		switch e.Kind {
		case testdb.KindPostgres:
			id = "SERIAL PRIMARY KEY"
		case testdb.KindMySQL:
			id = "INT AUTO_INCREMENT PRIMARY KEY"
		}
		for _, q := range []string{
			`CREATE TABLE tn_customers (id ` + id + `, tenant_id ` + text + ` NOT NULL, name ` + text + ` NOT NULL)`,
			`CREATE TABLE tn_invoices (id ` + id + `, tenant_id ` + text + ` NOT NULL, customer_id INT NOT NULL, region_id INT, note ` + text + ` NOT NULL)`,
			`CREATE TABLE tn_regions (id ` + id + `, tenant_id ` + text + ` NOT NULL, name ` + text + ` NOT NULL)`,
			`CREATE TABLE tn_countries (id ` + id + `, name ` + text + ` NOT NULL)`,
			`INSERT INTO tn_customers (tenant_id, name) VALUES ('a', 'Acme')`,
			`INSERT INTO tn_customers (tenant_id, name) VALUES ('b', 'Bolt')`,
			`INSERT INTO tn_regions (tenant_id, name) VALUES ('a', 'North-of-a')`,
			`INSERT INTO tn_regions (tenant_id, name) VALUES ('b', 'South-of-b')`,
			`INSERT INTO tn_invoices (tenant_id, customer_id, region_id, note) VALUES ('a', 1, 1, 'note-of-a')`,
			`INSERT INTO tn_invoices (tenant_id, customer_id, region_id, note) VALUES ('b', 2, 2, 'note-of-b')`,
			// Rows that name the other tenant's, as data from before the
			// panel was scoped might: a's list must not label them with b's
			// names, and a's customer must not list b's invoice.
			`INSERT INTO tn_invoices (tenant_id, customer_id, region_id, note) VALUES ('a', 2, 2, 'a-on-bolt')`,
			`INSERT INTO tn_invoices (tenant_id, customer_id, region_id, note) VALUES ('b', 1, 1, 'b-on-acme')`,
			`INSERT INTO tn_countries (name) VALUES ('Sweden')`,
		} {
			mustExec(t, db, q)
		}
		driver := map[testdb.Kind]string{testdb.KindSQLite: "sqlite", testdb.KindPostgres: "postgres", testdb.KindMySQL: "mysql"}[e.Kind]
		fn(t, db, driver)
	})
}

func tenancyPanel(db *sql.DB, driver string, mode *TenantMode) *Panel {
	scope := tnScope
	return New(Config{DB: db, Driver: driver, Authorizer: AllowAll, Tenancy: &scope, TenantMode: mode}).Register(
		Resource{Model: tnCustomer{}, Table: "tn_customers", HasMany: []HasMany{{Table: "tn_invoices", ForeignKey: "customer_id"}}},
		Resource{Model: tnInvoice{}, Table: "tn_invoices", RowActions: []RowAction{{
			Name: "touch",
			Run: func(ctx Context, id string, record map[string]any) error {
				_, err := database.NewQueryBuilder(db).WithDialect(database.DialectFor(driver)).WithTenancy(tnScope).
					Table("tn_invoices").Where("id", "=", id).Update(ctx, map[string]any{"note": "touched"})
				return err
			},
		}}},
		Resource{Model: tnCountry{}, Table: "tn_countries"},
	)
}

// asTenant serves h for the tenant id, as tenant.Middleware upstream would.
func asTenant(h http.Handler, id string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(tenant.With(r.Context(), id)))
	})
}

func tnInvoiceRow(t *testing.T, db *sql.DB, id int) (tenantID, note string, found bool) {
	t.Helper()
	err := db.QueryRow(`SELECT tenant_id, note FROM tn_invoices WHERE id = `+itoa(id)).Scan(&tenantID, &note)
	if err == sql.ErrNoRows {
		return "", "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return tenantID, note, true
}

func tnCount(t *testing.T, db *sql.DB, where string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM tn_invoices WHERE ` + where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func exportBody(t *testing.T, h http.Handler, resource string) (int, string) {
	t.Helper()
	r := httptest.NewRequest("POST", "/export/"+resource, nil)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec.Code, rec.Body.String()
}

// A back office (RequestTenant) shows and touches only the request's
// tenant, on every path the panel has.
func TestARequestTenantPanelReachesOnlyTheRequestsTenant(t *testing.T) {
	tenancyDatabases(t, func(t *testing.T, db *sql.DB, driver string) {
		panel := tenancyPanel(db, driver, RequestTenant)
		if err := panel.Err(); err != nil {
			t.Fatal(err)
		}
		h := asTenant(panel.Handler("/admin"), "a")

		t.Run("list, filter and export", func(t *testing.T) {
			for _, path := range []string{"/r/tn_invoices", "/r/tn_invoices?f_tenant_id=b", "/r/tn_invoices?q=note"} {
				rec := get(t, h, path)
				if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "note-of-a") || strings.Contains(rec.Body.String(), "note-of-b") {
					t.Errorf("%s: %d, a's row shown %v, b's row shown %v", path, rec.Code,
						strings.Contains(rec.Body.String(), "note-of-a"), strings.Contains(rec.Body.String(), "note-of-b"))
				}
			}
			code, body := exportBody(t, h, "tn_invoices")
			if code != http.StatusOK || !strings.Contains(body, "note-of-a") || strings.Contains(body, "note-of-b") {
				t.Errorf("export: %d\n%s", code, body)
			}
			if strings.Contains(body, "tenant_id") || strings.Contains(strings.ToLower(body), "tenant id") {
				t.Errorf("the export has the tenant column:\n%s", body)
			}
		})

		t.Run("the form has no tenant column, and its picker is the tenant's", func(t *testing.T) {
			rec := get(t, h, "/new/tn_invoices")
			body := rec.Body.String()
			if rec.Code != http.StatusOK || strings.Contains(body, `name="tenant_id"`) {
				t.Fatalf("create form: %d, tenant_id field %v", rec.Code, strings.Contains(body, `name="tenant_id"`))
			}
			for name, want := range map[string]bool{"Acme": true, "Bolt": false, "North-of-a": true, "South-of-b": false} {
				if strings.Contains(body, name) != want {
					t.Errorf("the pickers offer %s: %v, want %v", name, !want, want)
				}
			}
			if rec := get(t, h, "/r/tn_invoices/1"); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `name="tenant_id"`) {
				t.Errorf("edit form: %d", rec.Code)
			}
		})

		t.Run("another tenant's rows are not labels or related rows", func(t *testing.T) {
			list := get(t, h, "/r/tn_invoices").Body.String()
			if !strings.Contains(list, "a-on-bolt") || strings.Contains(list, "Bolt") || strings.Contains(list, "South-of-b") {
				t.Errorf("a's list labels a row with b's names: Bolt %v, South-of-b %v", strings.Contains(list, "Bolt"), strings.Contains(list, "South-of-b"))
			}
			acme := get(t, h, "/r/tn_customers/1").Body.String()
			if !strings.Contains(acme, "note-of-a") || strings.Contains(acme, "b-on-acme") {
				t.Errorf("a's customer lists b's invoice: %v", strings.Contains(acme, "b-on-acme"))
			}
		})

		t.Run("another tenant's row is not found", func(t *testing.T) {
			if rec := get(t, h, "/r/tn_invoices/2"); rec.Code != http.StatusNotFound {
				t.Errorf("show: %d, want 404", rec.Code)
			}
			if rec := post(t, h, "/r/tn_invoices/2", url.Values{"customer_id": {"2"}, "note": {"changed"}}); rec.Code != http.StatusNotFound {
				t.Errorf("update: %d, want 404", rec.Code)
			}
			if rec := post(t, h, "/r/tn_invoices/2/delete", nil); rec.Code != http.StatusNotFound {
				t.Errorf("delete: %d, want 404", rec.Code)
			}
			if rec := post(t, h, "/r/tn_invoices/2/run/touch", nil); rec.Code != http.StatusNotFound {
				t.Errorf("row action: %d, want 404", rec.Code)
			}
			post(t, h, "/bulk/tn_invoices", url.Values{"action": {"delete"}, "ids": {"2"}})
			post(t, h, "/bulk/tn_invoices", url.Values{"action": {"touch"}, "ids": {"2"}})
			if tid, note, found := tnInvoiceRow(t, db, 2); !found || tid != "b" || note != "note-of-b" {
				t.Errorf("b's invoice after a's requests: found %v, tenant %q, note %q", found, tid, note)
			}
		})

		t.Run("a create gets the tenant from the request", func(t *testing.T) {
			if rec := post(t, h, "/r/tn_invoices", url.Values{"customer_id": {"1"}, "note": {"new-of-a"}}); rec.Code != http.StatusSeeOther {
				t.Fatalf("create: %d\n%s", rec.Code, rec.Body.String())
			}
			if n := tnCount(t, db, `note = 'new-of-a' AND tenant_id = 'a'`); n != 1 {
				t.Errorf("%d rows of a's new invoice, want 1", n)
			}
		})

		t.Run("a forged tenant column moves nothing and makes nothing", func(t *testing.T) {
			post(t, h, "/r/tn_invoices", url.Values{"customer_id": {"1"}, "note": {"forged"}, "tenant_id": {"b"}})
			if n := tnCount(t, db, `tenant_id = 'b' AND note = 'forged'`); n != 0 {
				t.Errorf("a's create made %d rows for b", n)
			}
			post(t, h, "/r/tn_invoices/1", url.Values{"customer_id": {"1"}, "note": {"note-of-a"}, "tenant_id": {"b"}})
			if tid, _, _ := tnInvoiceRow(t, db, 1); tid != "a" {
				t.Errorf("a's invoice is now %q's", tid)
			}
		})

		t.Run("another tenant's customer cannot be linked", func(t *testing.T) {
			before := tnCount(t, db, `customer_id = 2 AND tenant_id = 'a'`)
			post(t, h, "/r/tn_invoices", url.Values{"customer_id": {"2"}, "note": {"linked-to-b"}})
			post(t, h, "/r/tn_invoices/1", url.Values{"customer_id": {"2"}, "note": {"note-of-a"}})
			if n := tnCount(t, db, `customer_id = 2 AND tenant_id = 'a'`); n != before {
				t.Errorf("%d of a's invoices name b's customer, %d before", n, before)
			}
		})

		t.Run("a shared table needs no scope", func(t *testing.T) {
			if rec := get(t, h, "/r/tn_countries"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Sweden") {
				t.Errorf("countries: %d", rec.Code)
			}
		})

		t.Run("without one tenant the panel refuses", func(t *testing.T) {
			bare := panel.Handler("/admin")
			all := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bare.ServeHTTP(w, r.WithContext(tenant.All(r.Context(), "support")))
			})
			for name, h := range map[string]http.Handler{"no tenant": bare, "every tenant": all} {
				for _, path := range []string{"/r/tn_invoices", "/r/tn_countries", "/"} {
					if rec := get(t, h, path); rec.Code != http.StatusForbidden {
						t.Errorf("%s, %s: %d, want 403", name, path, rec.Code)
					}
				}
				if rec := post(t, h, "/r/tn_invoices/1/delete", nil); rec.Code != http.StatusForbidden {
					t.Errorf("%s, delete: %d, want 403", name, rec.Code)
				}
			}
			if _, _, found := tnInvoiceRow(t, db, 1); !found {
				t.Error("a delete without a tenant deleted the row")
			}
		})
	})
}

// The operator's panel (CrossTenant) sees every tenant, says why in the log,
// and creates for the tenant its form names.
func TestACrossTenantPanelSeesEveryTenant(t *testing.T) {
	tenancyDatabases(t, func(t *testing.T, db *sql.DB, driver string) {
		var logs bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		t.Cleanup(func() { slog.SetDefault(old) })

		panel := tenancyPanel(db, driver, CrossTenant("support desk"))
		if err := panel.Err(); err != nil {
			t.Fatal(err)
		}
		h := panel.Handler("/admin")

		rec := get(t, h, "/r/tn_invoices")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "note-of-a") || !strings.Contains(rec.Body.String(), "note-of-b") {
			t.Fatalf("list: %d\n%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(logs.String(), "admin: support desk") {
			t.Errorf("the reason is not in the log:\n%s", logs.String())
		}
		if code, body := exportBody(t, h, "tn_invoices"); code != http.StatusOK || !strings.Contains(body, "note-of-b") {
			t.Errorf("export: %d\n%s", code, body)
		}
		if rec := get(t, h, "/new/tn_invoices"); !strings.Contains(rec.Body.String(), `name="tenant_id"`) || !strings.Contains(rec.Body.String(), "Bolt") {
			t.Errorf("the operator's create form has no tenant field or not every customer")
		}

		if rec := post(t, h, "/r/tn_invoices", url.Values{"customer_id": {"2"}, "note": {"no-tenant"}}); rec.Code == http.StatusSeeOther {
			t.Error("a create across tenants without a tenant was saved")
		}
		if rec := post(t, h, "/r/tn_invoices", url.Values{"tenant_id": {"b"}, "customer_id": {"2"}, "note": {"for-b"}}); rec.Code != http.StatusSeeOther {
			t.Fatalf("create for b: %d\n%s", rec.Code, rec.Body.String())
		}
		if n := tnCount(t, db, `tenant_id = 'b' AND note = 'for-b'`); n != 1 {
			t.Errorf("%d of b's new invoices, want 1", n)
		}
		if rec := post(t, h, "/r/tn_invoices/2", url.Values{"tenant_id": {"b"}, "customer_id": {"2"}, "note": {"edited"}}); rec.Code != http.StatusSeeOther {
			t.Errorf("edit across tenants: %d\n%s", rec.Code, rec.Body.String())
		}
	})
}

// A panel whose tenancy is half configured refuses to serve, as one with an
// invalid resource does, rather than run unscoped.
func TestAPanelWithHalfATenancyRefusesToServe(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	scope := tnScope
	empty := database.TenantScope{Column: "tenant_id"}
	for name, cfg := range map[string]Config{
		"a tenancy and no mode":     {Tenancy: &scope},
		"a mode and no tenancy":     {TenantMode: RequestTenant},
		"no reason":                 {Tenancy: &scope, TenantMode: CrossTenant("  ")},
		"a tenancy of no table":     {Tenancy: &empty, TenantMode: RequestTenant},
		"a mode that is not chosen": {Tenancy: &scope, TenantMode: &TenantMode{}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg.DB, cfg.Driver, cfg.Authorizer = db, "sqlite", AllowAll
			p := New(cfg)
			if p.Err() == nil {
				t.Fatal("Err() = nil")
			}
			if rec := get(t, p.Handler("/admin"), "/"); rec.Code != http.StatusInternalServerError {
				t.Errorf("Handler: %d, want 500", rec.Code)
			}
		})
	}
	_ = context.Background
}
