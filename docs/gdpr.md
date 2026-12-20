# GDPR: data export and erasure

Package `gdpr` answers a person's request to see their data (GDPR articles 15
and 20) and to have it erased (article 17).

- **The data lives in sources, held by a registry.** Each kind of personal data
  is a `Source` that exports and erases one person's rows, and a `Registry`
  holds all of them.
- **Requests run as jobs.** `Jobs` records each request in
  `tjo_gdpr_requests`, so a request survives a restart and leaves a record that
  it was answered.

`gdpr` is opt-in. It adds nothing to the core's dependencies.

## Register the sources

The framework cannot know the columns of your own tables: the `users` table
that `tjo make auth` writes belongs to your application. Register each such
table with `gdpr.NewTable`:

```go
users, err := gdpr.NewTable(db, jobs.DialectPostgres, gdpr.TableConfig{
	Name: "users", Table: "users", Key: "id",
	// Orders and other records point at the user, so the row stays and its
	// personal data goes.
	Erasure: gdpr.Anonymize(func(s gdpr.Subject) map[string]any {
		return map[string]any{
			"first_name": "", "last_name": "", "email": "erased-" + s.ID + "@invalid",
			"password": "!", "totp_secret": "", "totp_enabled": false, "user_active": 0,
		}
	}),
})
tokens, err := gdpr.NewTable(db, jobs.DialectPostgres, gdpr.TableConfig{
	Name: "tokens", Table: "tokens", Key: "user_id", Erasure: gdpr.Delete,
})

registry := gdpr.NewRegistry()
if err := registry.Register(users, tokens /*, the rest */); err != nil {
	return err
}
```

- **Register the table the others hang off first.** Erasure runs the sources in
  reverse order, so the `users` row goes last. If an erasure fails halfway, the
  person is still there for the retry to find.
- **`Name` is the source's file in the export.** It is 1 to 64 characters,
  using only `a-z`, `0-9`, `_` and `-`, and may not be `manifest`. `Register`
  refuses anything else, and refuses a name that is already taken.
- **Every table and column name is checked when the source is made.** A name
  that is not a plain identifier is refused before any SQL is built from it.
- **`Columns` chooses what the export includes.** When it is empty, the export
  holds every column except credentials:
  - `password`, `secret`, `private_key`, `recovery_codes` and `token`;
  - any column whose name starts with `password`, or ends in `_hash`,
    `_secret` or `_token`.
- **The subject's ID is text,** and is bound as it is. It works against an
  integer key on SQLite, PostgreSQL, MySQL and MariaDB. On PostgreSQL, an ID
  that is not a number is an error rather than no rows.

`Source` is an interface, so data that does not live in one table can be added
as a type with `Name`, `Export` and `Erase`. `Erase` must be idempotent: a job
that failed runs it again.

## The framework's own data

The framework ships sources for what it stores itself:

```go
sessions, err := gdpr.Sessions(app.HTTP.Session, "userID")
if err != nil {
	return err
}
authData, err := gdpr.Auth(gdpr.AuthStores{Resets: resets, Identities: identities, Orgs: orgs, Passkeys: passkeys})
if err != nil {
	return err
}
if err := registry.Register(
	sessions,
	authData,
	gdpr.Notifications(notifier),        // a *notify.Notifier
	gdpr.Activity(log, "user", "users"), // an *activity.Log, with the panel's audit trail
); err != nil {
	return err
}
```

- **`gdpr.Sessions(manager, key)`** finds the person's sessions by the user ID
  stored under `key` (`"userID"` for `tjo make auth`).
  - **Erasure signs the person out on every device.**
  - **The export lists each session by the SHA-256 of its token, and when it
    expires.** It never includes the token, which would sign anyone in, or the
    session's values, which hold the CSRF token.
  - **The store must be able to list its sessions.** The SQL and memory stores
    can. `Sessions` refuses one that cannot, because scs would otherwise panic
    in the job.
- **`gdpr.Notifications(notifier)`** covers the database channel. The export
  includes every notification, read or not, and erasure deletes them. They are
  `(*notify.Notifier).All` and `Forget`, which you can also call directly.
- **`gdpr.Activity(log, subjects...)`** covers the activity log
  (`*activity.Log`), which holds the admin panel's audit trail too.
  - **An entry is the person's if its actor is their ID, or their email** when
    `Jobs.Resolve` gives one. The panel's actor is whatever its `Actor`
    returns, and the admin guide's example returns the email.
  - **The export includes the entries the person made,** and the entries about
    their own record in each of `subjects`: the activity subjects and admin
    resources whose ID is the person's ID, such as `"user"` and `"users"`.
  - **Erasure keeps the entries, and removes the person.** The entries the
    person made keep what was done, with `gdpr.Pseudonym` in place of the
    actor. The entries about their record keep what was done and when, without
    the changed values, which held their old email or name.
  - **The log is kept for accountability,** which is a legitimate interest.
    `admin.Audit` writes to the same log, so this one source covers the
    panel's entries too. If you must delete the entries instead, register a
    `gdpr.NewTable` on `tjo_activity` with `gdpr.Delete`.
  - **The log uses** `(*activity.Log).ByActor`, `About`, `ReplaceActor` and
    `Redact`. `gdpr.Jobs`, `gdpr.Registry` and `gdpr.Activity` attach
    `tenant.All` automatically when given an unscoped context, so a
    `TenantOwned()` activity log or tenanted admin audit trail exports and
    erases the person across every tenant without extra wiring. When calling
    those methods directly with a single-tenant context (`tenant.With`), only
    that tenant's entries are read or updated.
- **`gdpr.Auth(gdpr.AuthStores{...})`** covers the stores of package `auth`.
  Pass only the ones you use (`Resets`, `Identities`, `Orgs` and `Passkeys`);
  a nil store is skipped.
  - **Reset tokens are deleted and not exported,** because they are
    credentials.
  - **Social identities are exported and unlinked.**
  - **Passkeys are exported by credential ID and transports, and revoked.**
    The stored credential is not exported.
  - **Memberships are exported and removed,** except for the last owner of an
    organization. The erasure then fails with `auth.ErrLastOwner`, naming the
    organization, and erases everything else. Once someone else owns the
    organization, the job's retry finishes.
  - **Invitations sent to the person's email, or by them, are exported**
    without their hash. Those sent to the person are deleted. Those sent by the
    person stay, with `gdpr.Pseudonym` as who sent them. The email comes from
    `Jobs.Resolve`.

  The application's own `users` and `tokens` tables are `gdpr.NewTable`
  sources, as above.

`gdpr.Pseudonym(ctx)` is what a source puts in place of the person when it
keeps a record about them:
- in an erasure job, it is `erased:<request id>`, and the same on every retry,
  so only the request row can tell whom it stood for;
- outside a request, it is `erased`.

## Consent records

`gdpr.NewConsents` is the record of what each person agreed to, in
`tjo_consents`:

```go
consents, err := gdpr.NewConsents(db, jobs.DialectPostgres)
if err != nil {
	return err
}
if err := consents.Migrate(ctx); err != nil { // on every start
	return err
}

// Version 2 of the analytics terms, accepted in the cookie banner.
err = consents.Record(ctx, userID, "analytics", 2, true, "banner")

ok, err := consents.Given(ctx, userID, "analytics", 2)
```

- **It is history, and only appended to.** Every answer is a row, and the
  latest row for a purpose is the person's answer. `Current` returns it,
  `History` returns every answer oldest first, and `Given` reports whether the
  latest one grants the purpose.
- **A new version of the terms asks again.** `Given(ctx, id, purpose, 3)` is
  false for someone who agreed to version 2.
- **A purpose and a source are plain names,** as a source's `Name` is:
  `a-z`, `0-9`, `_` and `-`, at most 64 characters. A version is 1 or more.
- **`Consents` is also a `Source`:** register it, and an export includes the
  history.
  - **An erasure keeps the history under `gdpr.Pseudonym`.** The proof that
    consent was given (article 7(1)) is the reason to keep it, which is a
    legitimate interest, so only who gave it goes.
  - **If you must delete the history instead,** register a `gdpr.NewTable` on
    `tjo_consents` keyed by `subject_id`, with `gdpr.Delete`.

## The cookie banner

A new project has the wiring for a cookie banner:
`views/partials/consent.html`, `consent.go` and two lines in `routes.go`. It
asks before the site sets a cookie it does not need to work, such as one for
analytics.

**A new project shows no banner.** It sets no optional cookie, so
`optionalCookies` in `consent.go` is empty, and with nothing to ask every
visitor counts as asked and nothing is allowed. Add a purpose there when the
site starts to set such a cookie, and the banner asks every visitor about it:

```go
var optionalCookies = []string{"analytics"}
```

A handler then checks the answer before it sets the cookie:

```go
if gdpr.Allowed(r.Context(), "analytics") {
	// set the analytics cookie, or render its script tag
}
```

- **The banner is a plain form.** `POST /consent` takes `choice` (`all`,
  `none`, or `custom` with a `purpose` field for each purpose allowed) and
  `return_to`, the page to go back to.
  - **It needs no JavaScript,** and it has no inline script and no `style`
    attribute, so it passes the production CSP.
  - **It carries the CSRF token,** and the handler is mounted behind the
    framework's CSRF check.
  - **Rejecting takes one click,** as accepting does.
- **The answer is a signed cookie,** `tjo_consent`, holding the purposes, the
  version and the time.
  - **The cookie is signed** with a key derived from the application's `KEY`.
    It is `HttpOnly`, `Secure` and `SameSite=Lax`, and lasts 180 days unless
    `MaxAge` says otherwise. The skeleton sets `Insecure` from
    `COOKIE_SECURE`, as the session cookie does, for development over plain
    HTTP.
  - **A cookie that does not verify counts as no answer:** the visitor is
    asked again, and nothing is allowed. So does one that has expired, or one
    that answered an older `Version`.
- **Raise `Version` when what the banner says changes,** and every visitor is
  asked again.
- **A purpose the site no longer lists is not allowed,** even by an answer
  that allowed it.
- **`return_to` must be a path on this site.** Anything else, such as
  `//other.example`, `/\other.example`, or a full URL, goes to `/`.
- **For a visitor who is signed in, the answer can also be kept as proof.**
  Set `Consents` and `Subject` in the `gdpr.CookieConfig`:

```go
consent, err := gdpr.NewCookieConsent(gdpr.CookieConfig{
	Purposes: []string{"analytics"},
	Version:  1,
	Secret:   []byte(a.App.EncryptionKey),
	Consents: consents,
	Subject: func(r *http.Request) string {
		if id := a.App.HTTP.Session.GetInt(r.Context(), "userID"); id != 0 {
			return strconv.Itoa(id)
		}
		return ""
	},
})
```

  Each answer then adds one row per purpose to `tjo_consents`, with the source
  `cookie_banner`.
- **Where the banner is not mounted, the layout renders without it.** This
  is the case in a handler's test that builds the app without `routes()`:
  `render` gives `consentAsked`, `consentPurposes` and `consentReturnTo`
  defaults that show no banner.
- **Strictly necessary cookies need no consent,** and have no purpose here. The
  session cookie is one. A site that sets only such cookies needs no banner,
  and the empty `optionalCookies` shows none.

## Export and erase

```go
err := registry.Export(ctx, gdpr.Subject{ID: "42"}, w) // a ZIP
err = registry.Erase(ctx, gdpr.Subject{ID: "42"})
```

- **The export is a ZIP.** It holds one `<source>.json` per source, plus
  `manifest.json`, which names the subject, when the export was made, and its
  files.
- **A source that fails fails the whole export, and nothing is written.** An
  answer to a data-access request that leaves a source out without saying so
  is a wrong answer.
- **An erasure runs every source,** even after one fails. The error names every
  source that failed, and running it again retries them.
- **A subject without an ID is refused.** It is never run against the rows
  whose key is empty.

## As jobs

```go
requests, err := gdpr.NewRequests(db, jobs.DialectPostgres)
requests.SetClock(app.Now) // the application's clock
if err := requests.Migrate(ctx); err != nil { // creates tjo_gdpr_requests
	return err
}

storage, _ := app.Data.Files.Get("s3") // where exports are written
g := &gdpr.Jobs{
	Registry: registry,
	Requests: requests,
	Storage:  storage,
	Resolve: func(ctx context.Context, id string) (gdpr.Subject, error) {
		u, err := models.Users.Get(ctx, id)
		return gdpr.Subject{ID: id, Email: u.Email}, err
	},
}
g.Register(app.Background.Jobs)

// In the handler for "download my data" or "delete my account":
requestID, err := g.Request(ctx, app.Background.Jobs, gdpr.KindExport, userID)
```

- **The job's payload is the request's ID and nothing else.** No personal data
  sits in the job queue.
- **`Resolve` gives the subject when the job runs,** for example the user's
  current email. The request row never holds more than the ID.
- **An export is stored as `gdpr-exports/<request ID>.zip`.** The request's ID
  is 128 random bits, so the key cannot be guessed. A retry writes the same key
  again instead of leaving a second copy behind. Give the person a link with
  `filesystems.TemporaryURLs`, and delete the file when it has served its
  purpose.
- **A request is claimed with a compare-and-set.** Two deliveries of one job do
  not run it twice, and a request that is done does nothing when it is
  delivered again.
- **A request whose worker died is taken over.** It stays `running` until
  `Lease` has passed (15 minutes by default), and then another delivery may
  claim it. If the old worker comes back, its outcome is not recorded over
  the new owner's: it gets `gdpr.ErrLostClaim`.
- **A request whose job cannot be enqueued is recorded as `failed`,** with the
  queue's error, and `Request` returns that error.
- **The outcome is recorded even if the worker is stopping.** `done` with the
  export's key, or `failed` with the error, so the job's retry runs it again.

## What is kept, and why

`tjo_gdpr_requests` keeps one row per request: its kind, the subject's ID,
the status, and the times.

- **The row is the record that the request was answered,** and when.
- **It holds the subject's ID and never an email or a name.**
- **The record that a person asked to be erased outlives the erasure,** as an
  ID. That is a pseudonym, not irreversible unlinking: anyone who can read both
  the ID and your other records can join them.

The same reasoning applies when an erasure anonymizes rather than deletes, such
as the `users` row that orders point at. The record stays, and the person's
data goes. If a table must be deleted outright, register it with
`gdpr.Delete`.
