# Authorization (`authz`)

Tjo ships a standalone authorization package (`github.com/jimmitjoo/tjo/authz`)
with zero third-party dependencies and no import of the root `tjo` package.
Handlers, API routes, HTML templates and the admin panel all evaluate the same
`authz.Gate` without global state, reflection magic or circular imports.

## Core principles

- **Fail closed**: unregistered abilities deny (`authz.ErrUnauthenticated` for
  guests, `authz.ErrDenied` for signed-in users). Programmer mistakes at
  registration (empty ability name or nil rule) panic immediately at startup.
- **Two ways to register**: `gate.Define(ability, rule)` for named abilities,
  and `authz.PolicyFor[T](gate, name, fn)` for one typed policy per model.
- **Guest-friendly rules**: rules receive a zero `authz.Actor` for guests so
  public pages ("anyone may view a published post") can be expressed directly,
  while `actor.IsAuthenticated()` / `actor.HasRole(...)` refuse guests.
- **Standard `net/http` and chi**: middleware wraps plain `http.Handler`.
- **Auditable denials**: `Gate.Authorize` and `Gate.Require` log every denial
  through `log/slog` at `WARN` level. `Gate.Allows` (used in UI checks like
  templates) evaluates silently.

## Defining gates and policies

Create one `*authz.Gate` during application startup and register your rules:

```go
gate := authz.New()
gate.LoginURL = "/login" // optional: redirect unauthenticated browser requests

// Super-admin shortcut (only runs for authenticated actors).
gate.Before(func(ctx context.Context, actor authz.Actor, ability string, subject any) (bool, bool) {
	if actor.HasRole("superadmin") {
		return true, true
	}
	return false, false
})

// Named gate (abilities without a typed model subject).
gate.Define("access-billing", func(ctx context.Context, actor authz.Actor, _ any) bool {
	return actor.HasScope(string(auth.PermManageBilling))
})

// Typed per-model policy (optional name "orders" also routes admin queries here).
authz.PolicyFor(gate, "orders", func(ctx context.Context, actor authz.Actor, ability string, order Order) bool {
	switch ability {
	case "view":
		return order.Public || (actor.IsAuthenticated() && order.OwnerID == actor.ID)
	case "edit", "update":
		return actor.IsAuthenticated() && (order.OwnerID == actor.ID || actor.HasRole("owner", "admin"))
	case "delete":
		return actor.HasRole("owner")
	default:
		return false
	}
})
```

Lookup order when evaluating `(ability, subject)`:

1. `Before` hooks (authenticated actors only).
2. The policy matching `subject` (`authz.Resource.Name`, or the concrete type of `subject`).
3. The named gate registered via `gate.Define(ability, rule)`.
4. Otherwise deny (`ErrUnauthenticated` for guests, `ErrDenied` for signed-in actors).

## Connecting `auth` organizations and scopes

Use `auth.ActorForOrganization` or `auth.ActorMiddleware` to resolve live
membership, role and granted `auth.Permissions` into an `authz.Actor`:

```go
r.Use(gate.Attach)
r.Use(auth.ActorMiddleware(orgStore, auth.DefaultPermissions(), func(r *http.Request) (string, string, error) {
	orgID := app.HTTP.Session.GetString(r.Context(), "organizationID")
	userID := app.HTTP.Session.GetString(r.Context(), "userID")
	return orgID, userID, nil
}))
```

Membership is resolved on every request rather than cached in the session, so
removing a member from an organization revokes access immediately. If `who`
returns an error, `ActorMiddleware` logs it with `slog.Error` and continues as
a guest so protected routes still deny.

## Guarding routes and handlers

Use `gate.Require` as chi / `net/http` middleware:

```go
r.With(gate.Require("edit", func(r *http.Request) (any, error) {
	return orders.FindByID(r.Context(), chi.URLParam(r, "id"))
})).Post("/orders/{id}", h.UpdateOrder)
```

Default denial responses (override with `gate.OnDeny`):

- API / JSON (`Accept: application/json` or `X-Requested-With: XMLHttpRequest`):
  `401 Unauthorized` on `ErrUnauthenticated`, `403 Forbidden` on `ErrDenied`.
- Browser requests: `303 See Other` redirect to `gate.LoginURL` on
  `ErrUnauthenticated` (when `LoginURL` is set), otherwise `403 Forbidden`.

Inside a handler, check or enforce directly via the context:

```go
if err := authz.Authorize(r.Context(), "edit", post); err != nil {
	http.Error(w, "forbidden", http.StatusForbidden)
	return
}
```

## Templates (`can`)

`render.Render` registers a request-scoped `can` function in every HTML
template, reading the `authz.Gate` and `authz.Actor` from `r.Context()` (or
falling back to `app.HTTP.Render.Gate` when set):

```html
{{ if can "edit" .Data.Post }}
    <a href="/posts/{{ .Data.Post.ID }}/edit">Edit</a>
{{ end }}

{{ if can "access-billing" }}
    <a href="/billing">Billing</a>
{{ end }}
```

## Sharing policies with the admin panel

Pass `admin.PolicyAuthorizer(gate, resolve)` as the panel's `Authorizer`:

```go
panel := admin.New(admin.Config{
	DB:     app.Data.DB.Pool,
	Driver: app.Config.Database.Type,
	Authorizer: admin.PolicyAuthorizer(gate, func(ctx admin.Context) (authz.Actor, error) {
		orgID := app.HTTP.Session.GetString(ctx, "organizationID")
		userID := app.HTTP.Session.GetString(ctx, "userID")
		return auth.ActorForOrganization(ctx, orgStore, auth.DefaultPermissions(), orgID, userID)
	}),
})
```

Unauthenticated visitors still receive `404 Not Found` (keeping the admin panel
invisible), while authenticated users denied by policy receive `403 Forbidden`.
Per-field checks expose the field name through `authz.FieldFrom(ctx)` (and
`authz.Resource.Field`); see [field permissions](admin.md#field-permissions)
for which screens ask, and why lists ask without a record.

A question about a record carries it as the policy's own type: the panel
fills `authz.Resource.Record` with a pointer to a value of the resource's
`Model`, read from the row, and puts the row as a map in `Resource.Row`. A
policy registered with `authz.PolicyFor[T]` is given that record; register it
for `*T` to be given `nil` when there is no record. A `Resource` whose
`Record` is set but is not a `T` is refused without calling the policy: it
used to be judged as the zero `T`, which let every rule that refuses some
records ("not if it is published") allow them.

## Generating a policy

```bash
tjo make policy Order
```

This creates plain Go files owned by your application:

- `policies/order_policy.go` with `OrderPolicy` ready for `authz.PolicyFor`
- `policies/order_policy_test.go` testing allow/deny behavior through a chi router
