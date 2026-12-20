package admin

import (
	"errors"
	"net/http"
	"strings"

	"github.com/jimmitjoo/tjo/database"
	"github.com/jimmitjoo/tjo/tenant"
)

// TenantMode says whose rows a panel with Config.Tenancy shows (#171). It is
// CrossTenant or RequestTenant, nothing else.
type TenantMode struct {
	cross   bool
	request bool
	reason  string
}

// CrossTenant is the operator's panel, which sees every tenant's rows.
// Each request runs under tenant.All with "admin: " and reason, which the
// database logs with every statement on a tenant-owned table. That covers
// the panel's own queries and the application's code in its actions and
// pages, which see the same context.
//
// The tenant column is an ordinary field: a create names the tenant, as a
// cross-tenant insert must, and an edit may change it.
func CrossTenant(reason string) *TenantMode {
	return &TenantMode{cross: true, reason: strings.TrimSpace(reason)}
}

// RequestTenant is a customer's back office, which sees the request's tenant
// only. It expects tenant.Middleware upstream, and refuses with 403, before
// any query, a request scoped to no tenant or to every tenant.
//
// The tenant column of a tenant-owned table is hidden: not in a list, a
// form, a filter or an export, and refused when a form is posted with it. A
// create gets the tenant from the request, and a row never moves to another
// tenant. Relation pickers list the tenant's rows only, so a record cannot
// be linked to another tenant's.
var RequestTenant = &TenantMode{request: true}

// configureTenancy checks the panel's tenancy and keeps it, or records why it
// cannot work, so that Handler refuses to serve rather than run unscoped.
func (p *Panel) configureTenancy(cfg Config) {
	switch {
	case cfg.Tenancy == nil && cfg.TenantMode == nil:
		return
	case cfg.Tenancy == nil:
		p.registerErr = errors.New("admin: TenantMode without Tenancy: say which tables are tenant-owned")
		return
	case cfg.TenantMode == nil:
		p.registerErr = errors.New("admin: Tenancy without TenantMode: say whether the panel is admin.CrossTenant(reason) or admin.RequestTenant")
		return
	case !cfg.TenantMode.cross && !cfg.TenantMode.request:
		p.registerErr = errors.New("admin: TenantMode is neither admin.CrossTenant(reason) nor admin.RequestTenant")
		return
	case cfg.TenantMode.cross && cfg.TenantMode.reason == "":
		p.registerErr = errors.New("admin: CrossTenant needs a reason, which is logged with every cross-tenant statement")
		return
	}
	if err := cfg.Tenancy.Validate(p.dialect); err != nil {
		p.registerErr = errors.New("admin: Tenancy: " + err.Error())
		return
	}
	scope := *cfg.Tenancy
	p.tenancy = &scope
	p.tenantMode = cfg.TenantMode
}

// builder starts every query the panel makes, scoped by its tenancy.
func (p *Panel) builder() *database.QueryBuilder {
	qb := database.NewQueryBuilder(p.db).WithDialect(p.dialect)
	if p.tenancy != nil {
		qb = qb.WithTenancy(*p.tenancy)
	}
	return qb
}

// hideTenantColumn hides the tenant column of r in a back office.
func (p *Panel) hideTenantColumn(r *Resource) {
	if p.tenantMode == nil || !p.tenantMode.request {
		return
	}
	column := p.tenancy.ColumnFor(r.Table)
	if column == "" {
		return
	}
	fields := r.Fields()
	for i := range fields {
		if strings.EqualFold(fields[i].Name, column) {
			fields[i].Hidden = true
		}
	}
}

// recordTenant returns the tenant ID stored on a tenant-owned resource's row
// so a CrossTenant operator panel stamps the customer's tenant on the audit
// entry (#603). rows are checked in order (for example updated values before
// the pre-update row). Returns "" for tables outside Tenancy or when no valid
// tenant ID is present.
func recordTenant(tenancy *database.TenantScope, resource *Resource, rows ...map[string]any) string {
	if tenancy == nil || resource == nil {
		return ""
	}
	col := tenancy.ColumnFor(resource.Table)
	if col == "" {
		return ""
	}
	for _, row := range rows {
		if len(row) == 0 {
			continue
		}
		if v, ok := row[col]; ok {
			if id := display(v); tenant.Valid(id) {
				return id
			}
		}
		for k, v := range row {
			if strings.EqualFold(k, col) {
				if id := display(v); tenant.Valid(id) {
					return id
				}
			}
		}
	}
	return ""
}

// withTenantMode puts each request in the panel's tenant scope.
func (p *Panel) withTenantMode(next http.Handler) http.Handler {
	switch {
	case p.tenantMode == nil:
		return next
	case p.tenantMode.cross:
		reason := "admin: " + p.tenantMode.reason
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(tenant.All(r.Context(), reason)))
		})
	default:
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// The stylesheet and scripts are no tenant's, and a refusal
			// page without them is still a refusal.
			if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/_static/") {
				next.ServeHTTP(w, r)
				return
			}
			if _, ok := tenant.From(r.Context()); !ok {
				http.Error(w, "403 forbidden: this panel is a tenant's, and the request is for no single tenant", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
