- **The admin panel scopes by tenant (#171)**: `admin.Config` gains `Tenancy` (a `database.TenantScope`) and `TenantMode`, and every query the panel makes goes through one scoped builder.
  - **`admin.CrossTenant(reason)`** is the operator's panel. It sees every tenant under `tenant.All(ctx, "admin: "+reason)`, which the database logs with each statement.
  - **`admin.RequestTenant`** is a customer's back office behind `tenant.Middleware`:
    - it refuses a request scoped to no single tenant with 403;
    - it hides the tenant column from lists, forms, filters and exports, and refuses a form that posts it;
    - it creates for the request's tenant, never moves a row, and offers only the tenant's rows in relation pickers;
    - another tenant's row is a 404 on every path.
  - **A half-configured tenancy** stops the panel from serving.
  - **`database.TenantScope`** gains `ColumnFor(table)` and `Validate(dialect)`.

  See "The admin panel" in docs/multi-tenancy.md.
