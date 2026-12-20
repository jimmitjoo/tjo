package admin_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/activity"
	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/database"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/tenant"
)

type tenantArticle struct {
	ID       int64  `db:"id"`
	TenantID string `db:"tenant_id"`
	Title    string `db:"title"`
}

// Fail-first regression (#603): a RequestTenant back-office panel stamps its
// tenant on writes, isolates Audit.Recent / Audit.ForTenant / edit-form
// history to that tenant, fails closed on unscoped Audit reads when
// TenantOwned, and sees create/update/action/delete edits made to its records
// by a CrossTenant operator panel.
func TestAdminTenancyAuditIsolationAndCrossTenantStamping(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		db := e.Open(t)

		var createArticles string
		switch e.Kind {
		case testdb.KindPostgres:
			createArticles = `CREATE TABLE articles (id BIGSERIAL PRIMARY KEY, tenant_id VARCHAR(191) NOT NULL, title VARCHAR(191) NOT NULL)`
		case testdb.KindMySQL:
			createArticles = `CREATE TABLE articles (id BIGINT AUTO_INCREMENT PRIMARY KEY, tenant_id VARCHAR(191) NOT NULL, title VARCHAR(191) NOT NULL)`
		default:
			createArticles = `CREATE TABLE articles (id INTEGER PRIMARY KEY AUTOINCREMENT, tenant_id VARCHAR(191) NOT NULL, title VARCHAR(191) NOT NULL)`
		}
		if _, err := db.ExecContext(ctx, createArticles); err != nil {
			t.Fatalf("create articles: %v", err)
		}

		table := fmt.Sprintf("tjo_adm_ten_%d", time.Now().UnixNano()%1_000_000_000)
		driver := auditActivityDriver(e.Kind)
		sharedAudit := admin.NewAudit(db, driver).WithTable(table).TenantOwned()
		if err := sharedAudit.Migrate(ctx); err != nil {
			t.Fatalf("sharedAudit.Migrate: %v", err)
		}

		scope := database.TenantScope{
			Column: "tenant_id",
			Tables: []string{"articles"},
		}

		pingAction := admin.RowAction{
			Name:  "ping",
			Label: "Ping",
			Bulk:  true,
			Run:   func(admin.Context, string, map[string]any) error { return nil },
		}
		stampBulk := admin.BulkAction{
			Name:  "stamp",
			Label: "Stamp",
			Run:   func(admin.Context, []string) error { return nil },
		}

		backOffice := admin.New(admin.Config{
			DB:         db,
			Driver:     driver,
			Authorizer: admin.AllowAll,
			Actor:      func(admin.Context) string { return "tenant-user" },
			Audit:      sharedAudit,
			Tenancy:    &scope,
			TenantMode: admin.RequestTenant,
		})
		backOffice.Register(admin.Resource{
			Model:       tenantArticle{},
			Table:       "articles",
			RowActions:  []admin.RowAction{pingAction},
			BulkActions: []admin.BulkAction{stampBulk},
		})
		backHandler := backOffice.Handler("/admin")

		opsPanel := admin.New(admin.Config{
			DB:         db,
			Driver:     driver,
			Authorizer: admin.AllowAll,
			Actor:      func(admin.Context) string { return "support-op" },
			Audit:      sharedAudit,
			Tenancy:    &scope,
			TenantMode: admin.CrossTenant("customer support"),
		})
		opsPanel.Register(admin.Resource{
			Model:       tenantArticle{},
			Table:       "articles",
			RowActions:  []admin.RowAction{pingAction},
			BulkActions: []admin.BulkAction{stampBulk},
		})
		opsHandler := opsPanel.Handler("/ops")

		postAs := func(h http.Handler, tenantID, path string, form url.Values) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			if tenantID != "" {
				req = req.WithContext(tenant.With(req.Context(), tenantID))
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec
		}
		getAs := func(h http.Handler, tenantID, path string) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			if tenantID != "" {
				req = req.WithContext(tenant.With(req.Context(), tenantID))
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec
		}

		// Tenant A creates an article through its RequestTenant panel.
		if rec := postAs(backHandler, "acme", "/r/articles", url.Values{"title": {"Acme Post"}}); rec.Code != http.StatusSeeOther {
			t.Fatalf("create as acme = %d: %s", rec.Code, rec.Body.String())
		}
		// Tenant B creates an article through its RequestTenant panel.
		if rec := postAs(backHandler, "beta", "/r/articles", url.Values{"title": {"Beta Post"}}); rec.Code != http.StatusSeeOther {
			t.Fatalf("create as beta = %d: %s", rec.Code, rec.Body.String())
		}

		var acmeID int64
		if err := db.QueryRowContext(ctx, auditRebind(e.Kind, `SELECT id FROM articles WHERE tenant_id = ?`), "acme").Scan(&acmeID); err != nil {
			t.Fatalf("select acme id: %v", err)
		}

		// Operator edits acme's article, runs a row action, creates a second acme article, and deletes it via CrossTenant.
		if rec := postAs(opsHandler, "", fmt.Sprintf("/r/articles/%d", acmeID), url.Values{
			"tenant_id": {"acme"},
			"title":     {"Acme Fixed By Support"},
		}); rec.Code != http.StatusSeeOther {
			t.Fatalf("CrossTenant update = %d: %s", rec.Code, rec.Body.String())
		}
		if rec := postAs(opsHandler, "", fmt.Sprintf("/r/articles/%d/run/ping", acmeID), nil); rec.Code != http.StatusSeeOther {
			t.Fatalf("CrossTenant row action = %d: %s", rec.Code, rec.Body.String())
		}
		if rec := postAs(opsHandler, "", "/r/articles", url.Values{
			"tenant_id": {"acme"},
			"title":     {"Acme Temp By Support"},
		}); rec.Code != http.StatusSeeOther {
			t.Fatalf("CrossTenant create = %d: %s", rec.Code, rec.Body.String())
		}
		var tempID int64
		if err := db.QueryRowContext(ctx, auditRebind(e.Kind, `SELECT id FROM articles WHERE title = ?`), "Acme Temp By Support").Scan(&tempID); err != nil {
			t.Fatalf("select temp id: %v", err)
		}
		if rec := postAs(opsHandler, "", fmt.Sprintf("/r/articles/%d/delete", tempID), nil); rec.Code != http.StatusSeeOther {
			t.Fatalf("CrossTenant delete = %d: %s", rec.Code, rec.Body.String())
		}

		// Acme's back-office trail sees its own create + all 4 operator writes (update, action, create, delete), and ZERO of beta's entries.
		ctxA := tenant.With(ctx, "acme")
		ctxB := tenant.With(ctx, "beta")
		acmeTrail, err := sharedAudit.Recent(ctxA, 20)
		if err != nil {
			t.Fatalf("Recent(acme): %v", err)
		}
		if len(acmeTrail) != 5 {
			t.Fatalf("acme trail len = %d, want 5 (1 tenant create + 4 CrossTenant ops): %+v", len(acmeTrail), acmeTrail)
		}
		for _, entry := range acmeTrail {
			if entry.Tenant != "acme" {
				t.Errorf("acme trail returned tenant %q", entry.Tenant)
			}
		}

		betaTrail, err := sharedAudit.Recent(ctxB, 20)
		if err != nil {
			t.Fatalf("Recent(beta): %v", err)
		}
		if len(betaTrail) != 1 || betaTrail[0].Tenant != "beta" || betaTrail[0].Action != admin.ActionCreate {
			t.Fatalf("beta trail = %+v, want 1 beta create entry", betaTrail)
		}

		// Edit form history on acme's article includes the operator's edit and does not leak beta or NULL rows.
		// Insert a legacy NULL row with the same record_id to prove it stays hidden from acme's history.
		if err := sharedAudit.Record(tenant.All(ctx, "legacy-test"), admin.Entry{
			Actor:    "legacy-secret-actor",
			Action:   admin.ActionUpdate,
			Resource: "articles",
			RecordID: fmt.Sprint(acmeID),
			Changes:  map[string]any{"title": []any{"old", "legacy-secret-title"}},
		}); err != nil {
			t.Fatalf("record legacy NULL row: %v", err)
		}
		editPage := getAs(backHandler, "acme", fmt.Sprintf("/r/articles/%d", acmeID))
		if editPage.Code != http.StatusOK {
			t.Fatalf("GET acme edit = %d: %s", editPage.Code, editPage.Body.String())
		}
		body := editPage.Body.String()
		if !strings.Contains(body, "support-op") {
			t.Errorf("acme edit history missing CrossTenant support-op edit:\n%s", body)
		}
		if strings.Contains(body, "legacy-secret-actor") || strings.Contains(body, "Beta Post") {
			t.Errorf("acme edit history leaked unscoped or other-tenant entry:\n%s", body)
		}

		// Default audit created by a tenanted panel is TenantOwned and fails closed on unscoped reads.
		defaultPanel := admin.New(admin.Config{
			DB:         db,
			Driver:     driver,
			Authorizer: admin.AllowAll,
			Tenancy:    &scope,
			TenantMode: admin.RequestTenant,
		})
		if _, err := defaultPanel.Audit().Recent(ctx, 10); !errors.Is(err, activity.ErrNoTenant) {
			t.Errorf("default tenanted panel Audit.Recent(unscoped) = %v, want ErrNoTenant", err)
		}

		// Explicit ForTenant refuses cross-tenant context and works under tenant.All.
		if _, err := sharedAudit.ForTenant(ctxA, "beta", 10); !errors.Is(err, activity.ErrTenantMismatch) {
			t.Errorf("ForTenant(ctxA, beta) = %v, want ErrTenantMismatch", err)
		}
		betaByAll, err := sharedAudit.ForTenant(tenant.All(ctx, "platform-audit"), "beta", 10)
		if err != nil {
			t.Fatalf("ForTenant(All, beta): %v", err)
		}
		if len(betaByAll) != 1 || betaByAll[0].Tenant != "beta" {
			t.Fatalf("ForTenant(All, beta) = %+v, want 1 beta entry", betaByAll)
		}

		// CrossTenant bulk actions and bulk delete stamp each selected row with its own tenant.
		var betaID int64
		if err := db.QueryRowContext(ctx, auditRebind(e.Kind, `SELECT id FROM articles WHERE tenant_id = ?`), "beta").Scan(&betaID); err != nil {
			t.Fatalf("select beta id: %v", err)
		}
		bothIDs := []string{fmt.Sprint(acmeID), fmt.Sprint(betaID)}
		if rec := postAs(opsHandler, "", "/bulk/articles", url.Values{"action": {"stamp"}, "ids": bothIDs}); rec.Code != http.StatusSeeOther {
			t.Fatalf("CrossTenant bulk stamp = %d: %s", rec.Code, rec.Body.String())
		}
		if rec := postAs(opsHandler, "", "/bulk/articles", url.Values{"action": {"ping"}, "ids": bothIDs}); rec.Code != http.StatusSeeOther {
			t.Fatalf("CrossTenant bulk row ping = %d: %s", rec.Code, rec.Body.String())
		}
		// Create two disposable rows (one per tenant) for CrossTenant bulk delete.
		if rec := postAs(opsHandler, "", "/r/articles", url.Values{"tenant_id": {"acme"}, "title": {"Acme Bulk Del"}}); rec.Code != http.StatusSeeOther {
			t.Fatalf("create acme bulk del = %d: %s", rec.Code, rec.Body.String())
		}
		if rec := postAs(opsHandler, "", "/r/articles", url.Values{"tenant_id": {"beta"}, "title": {"Beta Bulk Del"}}); rec.Code != http.StatusSeeOther {
			t.Fatalf("create beta bulk del = %d: %s", rec.Code, rec.Body.String())
		}
		var acmeDelID, betaDelID int64
		if err := db.QueryRowContext(ctx, auditRebind(e.Kind, `SELECT id FROM articles WHERE title = ?`), "Acme Bulk Del").Scan(&acmeDelID); err != nil {
			t.Fatalf("select acmeDelID: %v", err)
		}
		if err := db.QueryRowContext(ctx, auditRebind(e.Kind, `SELECT id FROM articles WHERE title = ?`), "Beta Bulk Del").Scan(&betaDelID); err != nil {
			t.Fatalf("select betaDelID: %v", err)
		}
		if rec := postAs(opsHandler, "", "/bulk/articles", url.Values{"action": {"delete"}, "ids": {fmt.Sprint(acmeDelID), fmt.Sprint(betaDelID)}}); rec.Code != http.StatusSeeOther {
			t.Fatalf("CrossTenant bulk delete = %d: %s", rec.Code, rec.Body.String())
		}

		// RequestTenant export stamps the request's tenant; CrossTenant export leaves Tenant empty.
		if rec := postAs(backHandler, "acme", "/export/articles", nil); rec.Code != http.StatusOK {
			t.Fatalf("RequestTenant export = %d: %s", rec.Code, rec.Body.String())
		}
		if rec := postAs(opsHandler, "", "/export/articles", nil); rec.Code != http.StatusOK {
			t.Fatalf("CrossTenant export = %d: %s", rec.Code, rec.Body.String())
		}

		// Verify counts:
		// acme: 5 earlier + stamp + bulk ping + create bulk-del + bulk delete + RequestTenant export = 10.
		// beta: 1 earlier + stamp + bulk ping + create bulk-del + bulk delete = 5 (no CrossTenant export!).
		acmeAfter, err := sharedAudit.Recent(ctxA, 50)
		if err != nil {
			t.Fatalf("Recent(acme) after bulk/export: %v", err)
		}
		if len(acmeAfter) != 10 {
			t.Fatalf("acme after bulk/export len = %d, want 10: %+v", len(acmeAfter), acmeAfter)
		}
		for _, entry := range acmeAfter {
			if entry.Tenant != "acme" {
				t.Errorf("acme after bulk/export got tenant %q", entry.Tenant)
			}
		}

		betaAfter, err := sharedAudit.Recent(ctxB, 50)
		if err != nil {
			t.Fatalf("Recent(beta) after bulk/export: %v", err)
		}
		if len(betaAfter) != 5 {
			t.Fatalf("beta after bulk/export len = %d, want 5: %+v", len(betaAfter), betaAfter)
		}
		for _, entry := range betaAfter {
			if entry.Tenant != "beta" {
				t.Errorf("beta after bulk/export got tenant %q", entry.Tenant)
			}
		}

		// CrossTenant export is present with empty Tenant under tenant.All.
		allEntries, err := sharedAudit.Recent(tenant.All(ctx, "verify-export"), 50)
		if err != nil {
			t.Fatalf("Recent(All): %v", err)
		}
		foundCrossExport := false
		for _, entry := range allEntries {
			if entry.Action == admin.ActionExport && entry.Actor == "support-op" && entry.Tenant == "" {
				foundCrossExport = true
				break
			}
		}
		if !foundCrossExport {
			t.Errorf("CrossTenant export entry with empty Tenant not found in Recent(All): %+v", allEntries)
		}

		// CopyFrom on a TenantOwned audit fails closed on unscoped ctx and succeeds under tenant.All.
		legacyTable := fmt.Sprintf("tjo_leg_ten_%d", time.Now().UnixNano()%1_000_000_000)
		if _, err := db.ExecContext(ctx, `CREATE TABLE `+legacyTable+` (
			id INTEGER PRIMARY KEY,
			at VARCHAR(64) NOT NULL,
			actor VARCHAR(191) NOT NULL,
			action VARCHAR(64) NOT NULL,
			resource VARCHAR(191) NOT NULL,
			record_id VARCHAR(191) NOT NULL,
			changes TEXT NOT NULL
		)`); err != nil {
			t.Fatalf("create legacy table: %v", err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO `+legacyTable+` (id, at, actor, action, resource, record_id, changes) VALUES (1, '2026-12-20T09:00:00Z', 'old-op', 'update', 'articles', '99', '{}')`); err != nil {
			t.Fatalf("insert legacy row: %v", err)
		}
		if _, err := sharedAudit.CopyFrom(ctx, legacyTable); !errors.Is(err, activity.ErrNoTenant) {
			t.Errorf("CopyFrom(unscoped) on TenantOwned = %v, want ErrNoTenant", err)
		}
		moved, err := sharedAudit.CopyFrom(tenant.All(ctx, "legacy-upgrade"), legacyTable)
		if err != nil {
			t.Fatalf("CopyFrom(All): %v", err)
		}
		if moved != 1 {
			t.Errorf("CopyFrom(All) moved = %d, want 1", moved)
		}
	})
}
