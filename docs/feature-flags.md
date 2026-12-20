# Feature flags

Package `flags` turns features on per user, per tenant or for a share of them.
It keeps each user's answer the same from request to request, and from one
instance to the next.

- **A flag is defined in code**, with a default.
- **A rule stored in the database replaces that default.** A rule can give the
  flag to a share of subjects, give it to listed users and tenants, or turn it
  off for everyone with a kill switch that keeps the rest of the rule.

`flags` is opt-in. It adds nothing to the core's dependencies.

## Define, migrate and set a rule

```go
set, err := flags.New(db, jobs.DialectPostgres,
	flags.Flag{Name: "new-checkout", Description: "The new checkout"},
	flags.Flag{Name: "search-v2", Description: "The new search", Default: true},
)
if err != nil {
	return err
}
set.SetClock(app.Clock)
if err := set.Migrate(ctx); err != nil { // creates tjo_flags if it is missing
	return err
}

// Roll the new checkout out to 10 percent of users, and to the QA team.
err = set.SetRule(ctx, "new-checkout", flags.Rule{
	Percent: 10,
	Users:   []string{"u-qa-1", "u-qa-2"},
})
```

A flag name is 1 to 100 characters, using only `a-z`, `0-9`, `-` and `_`. `New`
refuses a name that is not valid or is defined twice. `SetRule` refuses a flag
that is not defined, a percentage outside 0 to 100, and an ID that is empty or
holds a line break.

## Ask in a request

```go
r.Use(set.Middleware(flags.ActorSubject))

r.Get("/checkout", func(w http.ResponseWriter, r *http.Request) {
	if flags.Enabled(r.Context(), "new-checkout") {
		newCheckout(w, r)
		return
	}
	oldCheckout(w, r)
})
```

- **`flags.ActorSubject`** takes the subject from the request's `authz`
  actor: its ID is the user, and its organization is the tenant. Pass your own
  `func(*http.Request) flags.Subject` if you identify users another way.
- **The middleware reads every rule once per request**, on the first
  `flags.Enabled`. Nothing is kept between requests, so a rule you change is
  seen by every instance on its next request. There is no cache to invalidate.
- **Outside the middleware**, `flags.Enabled` is always off.

Outside a request, in a job or a command, ask the set directly. Each call reads
that flag's rule:

```go
if set.Enabled(ctx, "new-checkout", flags.Subject{User: userID}) { ... }
```

## In templates

`flags.TemplateFunc` is a request function for `render.RequestFuncs`. It is bound
to the request being rendered, so a view, its layout and its partials ask as
the handler does, and handlers do not have to put flags in the page data:

```go
app.HTTP.Render.RequestFuncs = map[string]func(*http.Request) any{"flag": flags.TemplateFunc}
```

```html
{{if flag "new-checkout"}}<a href="/checkout/new">Try the new checkout</a>{{end}}
```

It answers under `set.Middleware` like `flags.Enabled`, and is off without it.

## In the admin panel

`flags` does not import `admin`. It exports the table's row and a `Sync` that
gives every defined flag a row to edit:

```go
if err := set.Sync(ctx); err != nil { // after Migrate, at start
	return err
}
panel.Register(admin.Resource{Model: flags.Row{}, Table: "tjo_flags", Name: "flags", PrimaryKey: "name"})
```

- **Sync writes a row only for a flag without one.** The row answers as the
  default does: 100 percent for a flag that is on by default, nobody for one
  that is off. A rule that is there is left alone, so Sync can run on every
  start of every instance.
- **The panel edits rules, and does not create them.** The name is the key,
  and a key is never edited in the panel. A flag that is not defined in code
  would answer nothing anyway. Deleting a row gives the flag its default
  back, until the next Sync writes the row again.
- **The lists are text areas, one ID per line.** What a browser sends (CRLF,
  a trailing line, an emptied list) is read as the same list.
- **A change is seen on the next request,** on every instance. The panel's
  audit trail records who changed what.
- A flag removed from code keeps its row. It answers nothing, and you can
  delete the row in the panel.

## How a rule decides

For a subject `{User, Tenant}`:

1. **No rule stored:** the flag's `Default`.
2. **`Disabled`:** off for everyone, listed users and tenants included.
3. **The user is in `Users`, or the tenant is in `Tenants`:** on.
4. **Otherwise:** on when the subject's bucket is below `Percent`.

The bucket is the subject's user, or its tenant with
`BucketBy: flags.ByTenant`. It is hashed together with the flag's name to a
number from 0 to 99. So:

- **It is sticky.** The same user always lands in the same bucket, on every
  request and every instance.
- **Raising the percentage only adds users.** Everyone who had the flag at 10
  percent still has it at 30 percent.
- **Each flag has buckets of its own.** The same 10 percent do not get every new
  feature first.
- **`ByTenant` treats a tenant as a whole.** Every user of a tenant gets the
  same answer, which is how a B2B feature rolls out one organization at a time.
- **A subject without the key** (an anonymous user, or no tenant with
  `ByTenant`) gets a rollout only at 100 percent.

The hash is FNV-1a over the flag's name, a zero byte and the key, modulo 100.
It is pinned by a test, so stored rollouts keep their users when you upgrade.

## When something is wrong

- **An undefined name is off,** and is logged once. A typo shows up in the log
  instead of silently changing the answer.
- **A database that cannot be read gives every flag its default,** and is
  logged once. So an outage does not turn on a flag that is off by default, and
  it does not turn off a launched feature whose default is on.
  - The consequence: **a kill switch on a flag whose default is on does not
    hold through an outage.** If a feature must stay off while the database is
    down, give it the default `false` and roll it out with `Percent: 100`.
- **A rule edited outside `SetRule`,** in SQL or in a form, is read
  defensively:
  - lists split on CRLF as on LF, with blank lines and surrounding spaces
    dropped, so an empty line never matches an anonymous user;
  - a percentage out of range is read as the nearest end;
  - an unknown `BucketBy` puts nobody in by percentage.

## The table

`tjo_flags` has one row per flag that has a rule:

| Column | Meaning |
|---|---|
| `name` | The flag (binary collation on MySQL and MariaDB, so names compare as on the other databases) |
| `disabled` | A boolean: true turns the flag off for everyone |
| `percent` | 0 to 100, checked by a `CHECK` constraint |
| `bucket_by` | `user` or `tenant` |
| `users`, `tenants` | One ID per line; NULL (an emptied admin text area) is no IDs |
| `updated_at` | When the rule was last set, in Unix milliseconds |

`Migrate` creates the table only when it is missing. On PostgreSQL it does so
under an advisory lock, so instances that start together on a new database all
start. It works the same on SQLite, PostgreSQL, MySQL and MariaDB.
