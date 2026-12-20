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
  `*sql.DB` used directly, and stores with their own SQL (cache, sessions).
  The wrappers below cover the cache and files.

## Jobs

A job runs for the tenant it was enqueued for:

```go
// In a request scoped by the middleware: the job takes the tenant from ctx.
err := app.Background.Jobs.EnqueueTx(ctx, tx, jobs.NewJob("invoice.send", "default", payload))

// Without a context, name it:
err := app.Background.Jobs.Enqueue(jobs.NewJob("invoice.send", "default", payload).WithTenant("org_42"))
```

- **Stored with the job.** The tenant is kept in `Job.Tenant` and in the
  `tenant` column of `tjo_jobs`, which `Migrate` adds to an existing table.
  The handler runs under `tenant.With(ctx, job.Tenant)`, so its tenant-owned
  queries are scoped to that tenant.
- **No tenant, no scope.** A job without a tenant runs with none, whatever
  the worker's own context says, and its tenant-owned queries fail closed.
- **Taken from the context.** `EnqueueTx`, `PushTx`, and a batch's `Dispatch`
  and `DispatchTx` take the context's tenant when the job names none.
- **Refused enqueues.** A job naming another tenant than its context's is
  refused with `jobs.ErrTenantMismatch`. An ID that is not valid is refused
  with `jobs.ErrInvalidTenant` on every queue.
- **Across tenants.** Under `tenant.All` a job gets no tenant. A handler that
  works across tenants says `tenant.All` itself, so the reason is logged
  where the work is done.
- **Batches.** A batch's jobs, its `ThenJob`, `CatchJob` and `FinallyJob`,
  and the context of its in-process `Then`, `Catch` and `Finally` callbacks
  all have the dispatch's tenant.

## Cache keys and files

```go
c := tenantcache.New(app.Data.Cache) // keys under the context's tenant

s3, _ := app.Data.Files.Get("s3")
files := tenantfs.New(s3) // paths under tenants/<id>/
```

**`tenantcache.New(cache)`**
- **Keys.** Every key is stored under a hash of the context's tenant ID, so
  the stored key does not spell the tenant. An ID such as `*` is no pattern.
- **`EmptyByMatch` and `Flush`.** They reach only the tenant's keys. On
  `cache.SQLCache`, whose patterns are `path.Match` globs, `Flush` does not
  match a key with a `/` in it.

**`tenantfs.New(fs)`**
- **Paths.** Every path is under `tenants/<id>/`. The paths are the tenant's
  own: `List` returns them without the prefix, and `Get` and `Delete` take
  them that way.
- **Leaving the folder.** An absolute path, a backslash, or a `..` segment is
  refused with `tenantfs.ErrPath`.
- **Optional methods.** The wrapper has `PutExclusive` and `TemporaryURL`
  when the wrapped filesystem has them.

**Without a tenant,** and under `tenant.All`, both return their
`ErrNoTenant` before the wrapped store is reached. Work across tenants uses
the wrapped store itself.

## Generated code

`tjo make model` writes tenant-owned models in plain Go, in the application:

```sh
tjo make model invoice --tenant   # the first one makes the app multi-tenant
tjo make model payment            # after that, a tenant's by default
tjo make model country --shared   # a table that is no tenant's
```

What it writes, and what it checks:
- **The first `--tenant`** writes `data/tenancy.go`, a `database.TenantScope` named `Tenancy` with the column `tenant_id` and the new table. It also changes the `data.NewDB(...)` line in `bootstrap.go` to `data.NewDB(...).WithTenancy(data.Tenancy)`, so every query of every model goes through the scope.
- **After that, every new model is a tenant's** unless it is made `--shared`. A forgotten flag then gives a table that refuses unscoped queries, never one that leaks. The command says which way each table went: `invoices: tenant-owned (data/tenancy.go)` or `countries: shared`.
- **The column comes from `data/tenancy.go`.** An app whose tenant column is `organization_id` sets `Column` there, and later models use it.
- **A tenant's model** has the tenant column with `omitempty`, so on a create the database fills in the tenant in scope. Its `Update` leaves the column out, because a row does not move to another tenant. The migration's commented `CREATE TABLE` has the column and an index that starts with it.
- **An existing table** (#396) is a tenant's only if it has the column. Without it, `make model` stops and says to add the column or pass `--shared`.
- **Before writing anything,** `make model` checks that the app can scope:
  - `data/db.go` has `WithTenancy`. A project made before #171 does not: copy the `tenancy` field, `WithTenancy` and the new `Table` from a project made with this version.
  - `bootstrap.go` has one `data.NewDB(...)` to hand the scope to.

  Without either, a tenant's table would be queried unscoped, so `make model` refuses and says what to add.

`tjo make handler` writes an empty handler with no query of its own. Its routes need `tenant.Middleware` (see [Resolving the tenant](#resolving-the-tenant)), and the models it calls are scoped by `data.Tenancy`.

The admin panel follows in the last part of #171.
