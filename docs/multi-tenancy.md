# Multi-tenancy

A platform serves many customers from one database. The bug that matters is
the forgotten `WHERE organization_id = ?`: one missing clause, and one
customer reads another's orders. tjo scopes the queries instead, from the
request (#171).

- The `tenant` package resolves the tenant a request is for, asks the
  application whether the caller may act for it, and puts it in the
  request's context.
- `database.QueryBuilder` with `WithTenancy` scopes every statement on a
  tenant-owned table to the tenant in its context. Without one, the
  statement fails with `database.ErrNoTenant` before any SQL runs, rather
  than returning every tenant's rows.

## Resolving the tenant

```go
r.Use(tenant.Middleware(tenant.Config{
	Resolve:   tenant.Subdomain("example.com"),
	Authorize: auth.TenantMembers(orgs, accountID),
}))
```

**Resolvers.** A resolver is a plain `func(*http.Request) (string, bool)`, so
an application can write its own. Three come with the package:
- `tenant.Subdomain("example.com")`: `acme.example.com` is `acme`. The port,
  letter case and a trailing dot do not matter. The bare domain and a deeper
  name such as `a.b.example.com` resolve to no tenant.
- `tenant.PathParam("org")`: chi's route parameter. Mount the middleware
  inside the route that declares it, `r.Route("/orgs/{org}", ...)`.
- `tenant.Header("X-Tenant")`: for APIs. The caller sets the header, so it
  is only as good as `Authorize`.

**`Authorize` is required.** Naming a tenant proves nothing, so
`tenant.Middleware` panics without it. Return `nil` to let the request on,
`tenant.ErrUnauthenticated` for 401, and any other error for 403.
`auth.TenantMembers(store, account)` treats tenants as `auth` organizations
and allows members only.

**Without a tenant.** A request that names no tenant goes on with none, and
its tenant-owned queries fail closed. `tenant.Require` answers such a request
with 404, so the routes under it never run unscoped and a probe learns
nothing. A name that is not a valid ID is also 404. A valid ID is at most 191
bytes, with no control characters and no `/`, `\` or `..`.

## Scoping queries

```go
var scope = database.TenantScope{
	Column:  "organization_id",
	Tables:  []string{"orders", "customers", "invoices"},
	Columns: map[string]string{"audit_events": "org_id"}, // another column
}

// A builder for each query, never one shared between requests: Table
// changes the builder it is called on.
func (m *Models) qb() *database.QueryBuilder {
	return database.NewQueryBuilder(m.db).WithDialect(m.dialect).WithTenancy(scope)
}

orders, err := database.All[Order](ctx, m.qb().Table("orders").Where("status", "=", "open"))
```

**Scoped statements.** On a tenant-owned table, with `ctx` from a request
the middleware scoped:
- `Get`, `All`, `One`, `Count`, `Exists`, `Chunk` and `ChunkByID` read only
  the tenant's rows. The tenant's condition stays outside the statement's
  own conditions, so an `OrWhere` cannot widen it.
- An `INNER` or `LEFT JOIN` onto a tenant-owned table carries the condition
  in its `ON`, after the join's own condition in parentheses. A `LEFT JOIN`
  keeps its unmatched rows. A `RIGHT JOIN` returns the right table's rows
  whatever its `ON` says, so there the condition goes in the `WHERE`.
- Both sides of a `UNION` are scoped, including a side built without
  `WithTenancy`.
- `Update`, `Delete`, `SoftDelete`, `Restore` and `ForceDelete` touch only
  the tenant's rows. An update that sets the tenant column is refused with
  `ErrTenantColumn`.
- `Insert`, `InsertGetID`, `InsertGetKey` and `InsertReturning` set the
  tenant column. The caller's map is copied, never changed. Data that names
  another tenant is refused with `ErrTenantMismatch`.

**Carried along.** The tenancy follows the builder through `Table`, `WithTx`,
`Transaction`, `HasMany` and `BelongsTo`.

**`ToSQL`** has no context. On a tenant-owned table it is `ErrNoTenant`
unless the statement says `ForTenant` or `AllTenants`. `ToSQLContext(ctx)`
shows what would run.

## Across tenants

Work that is cross-tenant by nature, such as a platform report or a
backfill, says so:

```go
ctx := tenant.All(ctx, "monthly revenue report")
total, err := m.qb().Table("orders").Count(ctx)

// or for one statement:
n, err := m.qb().Table("orders").AllTenants("backfill #812").Count(ctx)
```

- **The reason is required.** Each use logs `database: cross-tenant query`
  with the table and the reason, so cross-tenant reads show up in the log.
- **Inserting.** An insert across tenants must name the tenant column
  itself.
- **One statement.** `AllTenants` and `ForTenant(id)` apply to the statement
  they are called on. The builder's next `Table` does not keep them.
- **Narrowing.** `tenant.With(ctx, id)` after `tenant.All` narrows back to one
  tenant.

## What is not scoped

- **Raw SQL.** `Raw` and `RawExec` run SQL as written. Raw SQL on a
  tenant-owned table names the tenant itself. No regex over SQL could do that
  reliably, so none pretends to.
- **Other database handles.** Anything not built with `WithTenancy`: a
  `*sql.DB` used directly, and stores with their own SQL (jobs, cache,
  sessions).

Jobs, cache keys and file paths per tenant follow in the next part of #171.
