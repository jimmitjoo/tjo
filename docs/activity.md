# Activity log and redaction

Two packages answer two questions a platform is asked sooner or later:
"who changed this order, and when?" and "why is there a card number in
our logs?"

- `activity` records who changed what, in the transaction that made the
  change.
- `redact` masks secrets and personal data before they reach a log line or
  a stored change set. The framework's logger uses it by default.

## The activity log

```go
log := activity.New(db, os.Getenv("DATABASE_TYPE"))
if err := log.Migrate(ctx); err != nil { // tjo_activity
	return err
}
```

The application's auth middleware says who is acting:

```go
r.Use(func(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := activity.WithActor(r.Context(), "user:"+userID(r))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
})
```

The handler records in the change's own transaction:

```go
tx, err := db.BeginTx(ctx, nil)
// ... read the order as before, update it ...
err = log.Record(ctx, tx, activity.Entry{
	Action:    "order.cancelled",
	Subject:   "order",
	SubjectID: order.ID,
	Changes:   activity.Diff(before, after), // only the fields that differ
})
if err != nil {
	return err // the change rolls back with it
}
return tx.Commit()
```

- **One transaction.** A change that rolls back leaves no entry. An entry
  that cannot be written fails the change. `Record` refuses a nil
  transaction with `ErrNoExecer` instead of writing outside it. A change
  made without a transaction passes the `*sql.DB`.
- **No retry inside.** `Record` is not retried. On PostgreSQL a failed
  statement aborts the transaction, so the caller retries the whole
  transaction.
- **Actor and request ID.** `Actor` comes from `WithActor` and `RequestID`
  from `WithRequestID` when the entry leaves them empty. `tjo`'s main router
  and `api.New` give every request an ID and set it themselves. They keep an
  incoming `X-Request-Id` of 1 to 128 printable ASCII characters without
  spaces, and make one otherwise. `api.New` mounted in the main router keeps
  the main router's ID. An application with a router of its own calls
  `activity.WithRequestID(ctx, id)` in its middleware, for example with chi's
  `middleware.GetReqID(ctx)` as the ID. `tjo`'s logging middleware reads the
  same ID, so that one call covers the request's log lines too.
- **Redacted changes.** The change set is redacted before it is stored: a
  `password` field is stored as `[REDACTED]`, a card number in a note as
  `[CARD ****4242]`. `WithRedactor` changes the rules, and `redact.Off()`
  stores change sets as they are.
- **Reading.** `log.For(ctx, "order", id, 50)` is the entries about one
  subject, newest first. `log.Recent(ctx, 50)` is the latest entries visible
  under `ctx`, and `log.ForTenant(ctx, tenantID, 50)` reads one tenant's trail.
  Subject IDs are case-sensitive on every engine.
- **Multi-tenancy.** When `ctx` carries a tenant (`tenant.With`), `Record`
  stamps `Entry.Tenant` from `ctx`, and `For`, `Recent`, `ByActor`, `About`,
  `ReplaceActor`, `Redact`, `Prune` and `PrunePrefix` automatically scope to
  that tenant. Call `log.TenantOwned()` on multi-tenant logs so unscoped
  contexts fail closed with `activity.ErrNoTenant` unless `tenant.All` or an
  explicit `Entry.Tenant` is supplied. An explicit `Entry.Tenant` is validated
  with `tenant.Valid` (`ErrInvalidTenant`) and refused with `ErrTenantMismatch`
  if it disagrees with a single-tenant context. `Migrate` adds the `tenant`
  column and `(tenant, at, id)` index in place to existing tables without
  losing rows; legacy rows keep `tenant IS NULL` and are visible only unscoped
  or under `tenant.All`.
- **GDPR completeness.** Because `ByActor`, `About`, `ReplaceActor` and
  `Redact` scope to `tenant.From(ctx)` when a single tenant is set, run
  cross-tenant GDPR exports and erasures unscoped (or under `tenant.All` when
  `TenantOwned()` is enabled) so entries in other tenants are not missed.
- **Keeping.** Nothing prunes the log unless the application calls
  `log.Prune(ctx, age)`, or `log.PrunePrefix(ctx, prefix, age)` (matched
  case-sensitively) when one table is shared by several writers (for example,
  `admin.Audit.Prune` prunes only `"admin."` entries).
- **Admin panel.** `admin.Audit` is backed by `activity.Log` and writes to
  `tjo_activity` under an `"admin."` action prefix (`admin.create`,
  `admin.update`, `admin.delete`, `admin.export`, `admin.run:<name>`). Pass
  `admin.NewAuditOn(db, log)` in `admin.Config.Audit` to share a custom
  `activity.Log` (table, clock or redactor) with the admin panel.

## Redaction

```go
r := redact.New(redact.Options{
	Keys:   []string{"iban"}, // added to the defaults
	Emails: true,             // off by default
})
r.Value("password", p)              // "[REDACTED]"
r.String("paid with 4242 4242 4242 4242") // "paid with [CARD ****4242]"
log := slog.New(r.Handler(myHandler))  // for an application's own handler
```

- **Keys.** A value is redacted whole when a word of its key is sensitive:
  `password`, `passwd`, `secret`, `token`, `authorization`, `cookie`,
  `cvc`, `cvv`, `pan`, `ssn`, `personnummer`, `pin` and a few more, or
  `api key`, `card number`, `private key` or `access key` as two words in a
  row. Keys are split at `.`, `_`, `-` and camelCase, so `user.password`,
  `refresh_token`, `clientSecret` and `X-API-Key` are all redacted, while
  `company`, `session` and `tokens_used` are not.
- **Card numbers.** 13 to 19 digits, grouped or not, that pass Luhn become
  `[CARD ****4242]`. The last four are kept for support. No digit may
  touch the match, so a longer tracking number is left alone.
- **Personnummer and samordningsnummer.** `YYMMDD-NNNN`, `YYMMDD+NNNN`,
  `YYYYMMDDNNNN` and the like become `[PERSONNUMMER]`. A match needs a
  real date (the day plus 60 for a samordningsnummer) and a valid check
  digit, so order numbers and timestamps are left alone.
- **E-mail addresses,** with `Emails`, become `j***@example.com`.

The framework's logger (`logging.New`) redacts every entry with the
defaults: the message, the fields, the user ID, and what packages log
through `log/slog`. `logging.Config.Redact` sets other rules, and
`redact.Off()` turns redaction off.

Redaction is a safety net, not a licence: a value that is not a string
under a harmless key, such as a struct, is logged as it is.
