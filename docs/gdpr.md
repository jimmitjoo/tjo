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
requests.SetClock(app.Clock) // nil is time.Now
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

## Coming next

The rest of #175 adds:

- **Sources the framework ships:**
  - sessions, which logs the person out everywhere;
  - notifications;
  - the `auth` tables: reset and remember tokens, social identities, passkeys,
    memberships and invitations;
  - the admin audit trail;
  - the activity log.
- **Consent records,** with a cookie consent banner in the skeleton.
