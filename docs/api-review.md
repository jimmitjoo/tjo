# Public API Review (Pre-v1.0)

Status: **Phase 1 inventory and decision list (part of #178)**. No public symbols
are removed or renamed in this phase. Once Jimmie and the team sign off on each
decision below, Phase 2 executes the approved removals and signature changes
with upgrade notes and `tjo upgrade` rules, and v1.0 turns on compatibility
checks in CI.

## Methodology and Reproduction

This inventory was generated programmatically on `main` (`d27a87a`) using
`scripts/apireview`, a zero-dependency tool built on Go's standard library
(`go/types`, `go/importer`, `go/parser`, `go/ast`). It excludes `internal/...`,
`cmd/...`, `docs/...`, `evals/...`, and `scripts/...`.

```bash
# Reproduce the inventory and audit findings
make api-inventory

# Capture a JSON API baseline snapshot and diff against it
go run ./scripts/apireview -snapshot /tmp/api-baseline.json
go run ./scripts/apireview -diff /tmp/api-baseline.json
```

Total exported surface on `main` (`d27a87a`): **56 public packages**, **3,938
exported symbols** (types, functions, methods, interface methods, struct fields,
constants, and variables), and **8 `// Deprecated:` symbols**.

## Package Surface Summary

| Package | Types | Funcs | Methods | Vars/Consts | Deprecated | Phase 1 Status |
|---|---:|---:|---:|---:|---:|---|
| `.` (`tjo`) | 22 | 14 | 82 | 17 | 4 | Review (deprecated + pre-New fields + SMS/Migrate ctx) |
| `activity` | 4 | 4 | 8 | 1 | 0 | Keep |
| `admin` | 26 | 9 | 24 | 40 | 0 | Keep (DTO/config structs) |
| `api` | 38 | 73 | 41 | 11 | 0 | Review (RFC 9457 decision #149/#178) |
| `auth` | 33 | 56 | 60 | 45 | 0 | Keep |
| `authz` | 5 | 9 | 9 | 2 | 0 | Keep |
| `cache` | 9 | 7 | 43 | 6 | 0 | Keep |
| `cache/badgercache` | 2 | 1 | 9 | 0 | 0 | Keep |
| `cache/tenantcache` | 1 | 1 | 6 | 1 | 0 | Keep |
| `clock` | 0 | 2 | 0 | 0 | 0 | Keep |
| `config` | 12 | 2 | 7 | 0 | 0 | Keep |
| `core` | 3 | 10 | 3 | 2 | 0 | Keep |
| `database` | 19 | 24 | 89 | 25 | 0 | Review (Seeder methods missing ctx) |
| `email` | 7 | 6 | 14 | 2 | 0 | Review (`Send`/`SendContext` split + `Mail` struct) |
| `events` | 1 | 5 | 1 | 0 | 0 | Keep |
| `filesystems` | 3 | 0 | 5 | 0 | 0 | Keep |
| `filesystems/localfs` | 2 | 2 | 8 | 0 | 0 | Keep |
| `filesystems/memfs` | 1 | 1 | 7 | 0 | 0 | Keep |
| `filesystems/miniofilesystem` | 3 | 1 | 13 | 0 | 0 | Keep |
| `filesystems/s3filesystem` | 2 | 1 | 9 | 0 | 0 | Keep |
| `filesystems/tenantfs` | 0 | 1 | 0 | 3 | 0 | Keep |
| `flags` | 6 | 4 | 7 | 2 | 0 | Keep |
| `gdpr` | 11 | 4 | 18 | 11 | 0 | Review (`Enqueuer.Enqueue` ctx) |
| `htmx` | 0 | 19 | 0 | 1 | 0 | Keep |
| `httpclient` | 4 | 7 | 4 | 1 | 0 | Keep |
| `i18n` | 5 | 8 | 19 | 3 | 0 | Keep |
| `images` | 9 | 16 | 5 | 9 | 0 | Keep |
| `inventory` | 3 | 1 | 14 | 5 | 0 | Keep |
| `jobs` | 43 | 28 | 159 | 41 | 4 | Review (4 deprecated + `Enqueue` ctx) |
| `llm` | 11 | 6 | 5 | 5 | 0 | Keep |
| `logging` | 15 | 38 | 55 | 9 | 0 | Keep |
| `money` | 2 | 3 | 12 | 8 | 0 | Keep |
| `notify` | 9 | 3 | 10 | 4 | 0 | Keep |
| `ops` | 7 | 4 | 11 | 3 | 0 | Keep |
| `otel` | 15 | 41 | 52 | 13 | 0 | Keep |
| `payments` | 40 | 31 | 106 | 29 | 0 | Keep |
| `pdf` | 5 | 4 | 0 | 2 | 0 | Keep |
| `pubsub` | 4 | 3 | 8 | 1 | 0 | Keep |
| `redact` | 2 | 2 | 5 | 1 | 0 | Keep |
| `render` | 2 | 0 | 2 | 2 | 0 | Review (`Render` struct fields) |
| `sanitize` | 0 | 2 | 0 | 0 | 0 | Keep |
| `scheduler` | 7 | 13 | 7 | 4 | 0 | Review (`Enqueuer.Enqueue` ctx) |
| `search` | 9 | 11 | 11 | 4 | 0 | Keep |
| `security` | 16 | 39 | 27 | 13 | 0 | Review (`Config` vs `SecurityConfig` naming) |
| `session` | 3 | 5 | 5 | 4 | 0 | Review (stringly-typed `Session` fields + `ValidateSession`) |
| `sms` | 9 | 6 | 9 | 2 | 0 | Review (`Send` missing ctx) |
| `sse` | 3 | 1 | 12 | 4 | 0 | Keep |
| `statemachine` | 4 | 2 | 5 | 4 | 0 | Keep |
| `tax` | 9 | 1 | 1 | 1 | 0 | Keep |
| `tenant` | 2 | 10 | 0 | 2 | 0 | Keep |
| `tjotest` | 5 | 4 | 16 | 0 | 0 | Keep |
| `urlsigner` | 1 | 0 | 4 | 2 | 0 | Keep |
| `validate` | 7 | 9 | 7 | 2 | 0 | Keep |
| `vite` | 2 | 1 | 3 | 1 | 0 | Keep |
| `webhook` | 18 | 29 | 20 | 19 | 0 | Keep |
| `websocket` | 10 | 33 | 23 | 2 | 0 | Keep |

---

## 1. Deprecated Symbols (Proposed: Remove Before v1.0)

Every `// Deprecated:` symbol found in the codebase, plus the companion
legacy `BackgroundService` cron helpers that only exist for `ScheduleCron`.

| Package | Symbol | Location | Replacement | Proposed Action |
|---|---|---|---|---|
| `.` (`tjo`) | `LoggingService.Error` (`*log.Logger`) | (gone) | `LoggingService.Logger` / `LoggingService.ErrorLog()` | **Removed in v0.24.0** (#178) |
| `.` (`tjo`) | `LoggingService.Info` (`*log.Logger`) | (gone) | `LoggingService.Logger` | **Removed in v0.24.0** (#178) |
| `.` (`tjo`) | `(*BackgroundService).ScheduleCron` | `services.go:161` | `app.Schedule.Add` | **Remove** |
| `.` (`tjo`) | `(*BackgroundService).UnscheduleCron` | `services.go:257` | `app.Schedule.Remove` | **Remove** |
| `.` (`tjo`) | `(*BackgroundService).GetCronEntry`, `ListCronJobs`, `CronStatus`, `CronRun` (companion legacy cron helpers) | `services.go:271` | `app.Schedule` (`scheduler.Scheduler`) | **Remove** (verify `ops` dashboard uses `app.Schedule` only) |
| `jobs` | `ManagerConfig.EnablePersistence` (`bool`) | (gone) | `jobs.NewSQLQueue` | **Removed in v0.24.0** (#178) |
| `jobs` | `(*JobManager).SetPersistence` | (gone) | `jobs.NewSQLQueue` | **Removed in v0.24.0** (#178) |
| `jobs` | `(*JobManager).ScheduleCron` | `jobs/manager.go:335` | `app.Schedule.Dispatch` with `scheduler.OnOneInstance()` | **Remove** |
| `jobs` | `(*JobManager).UnscheduleCron` | `jobs/manager.go:348` | `app.Schedule.Remove` | **Remove** |

---

## 2. I/O Methods and Functions Missing `context.Context` First

The programmatic audit flagged 55 signatures returning `error` without
`context.Context` first. After inspecting each one, they split cleanly into
**real I/O methods to fix** and **non-I/O / constructor / stdlib methods to
keep**.

### 2a. Real I/O: Proposed Changes

| Package | Symbol(s) | Location | Proposed Action | Rationale |
|---|---|---|---|---|
| `.` (`tjo`), `sms` | `tjo.SMSSender.Send`, `sms.SMSProvider.Send`, `sms.(*Module).Send`, `sms.(*Twilio).Send`, `sms.(*Vonage).Send` | `extensions.go:42`, `sms/sms.go:59,101,256`, `sms/module.go:185` | **Change signature**: `Send(ctx context.Context, to, message string, unicode bool) error` | Matches `tjo.Mailer.Send(ctx, msg)` directly above it in `extensions.go`; allows request cancellation and timeouts on outbound HTTP calls to Twilio/Vonage. |
| `email` | `(*Mail).Send`, `(*Mail).SendContext`, `(*Mail).ChooseAPI`, `(*Mail).SendUsingAPI`, `(*Mail).SendSMTPMessage` | `email/mail.go:84,90,100,262,325` | **Rename/consolidate**: single `Send(ctx context.Context, msg Message) error`; remove `SendContext` split; pass `ctx` into SMTP/API sends (or unexport `ChooseAPI`/`SendUsingAPI`/`SendSMTPMessage`) | Removes the `Send` vs `SendContext` duplication, matching the v0.17 `filesystems.FS` cleanup. |
| `jobs`, `gdpr`, `scheduler` | `(*JobManager).Enqueue`, `EnqueueIn`, `EnqueueAt`; `gdpr.Enqueuer.Enqueue`; `scheduler.Enqueuer.Enqueue` | `jobs/manager.go:239,306,312`, `gdpr/jobs.go:28`, `scheduler/scheduler.go:56` | **Change signature**: add `ctx context.Context` as first parameter (`Enqueue(ctx, job)`) | When backed by `SQLQueue`, enqueuing executes SQL I/O and should respect request cancellation and trace propagation. |
| `database` | `Seeder.Run`, `RunSeeder`, `(*BaseSeeder).BulkInsert`, `TruncateTable`, `DropAndRecreateTable`, `(*Factory).Insert`, `(*SeederRegistry).Run`, `RunAll`, `(*UserSeeder).Run` | `database/seeder.go:32-439` | **Change signature**: add `ctx context.Context` as first parameter | All of these execute SQL statements against `*sql.DB`; matches `database.QueryBuilder` (updated in v0.15.0). |
| `.` (`tjo`), `core` | `(*Tjo).OpenDB`, `Migrate`, `MigrateUp`, `MigrateDownAll`, `MigrateForce`, `Steps`; `core.MigrateUp`, `MigrateDownAll`, `MigrateSteps`, `MigrateForce` | `driver.go`, `migrations.go`, `core/migrations.go` | **Changed in v0.24.0 (Decision C)**: `ctx context.Context` first on all of them, no variant without it; `(*Tjo).Steps` renamed `MigrateSteps` | A cancelled context runs nothing, and one that ends stops between migrations with its error. `tjo migrate` and the generated `main.go` stop on Ctrl-C or SIGTERM. |
| `.` (`tjo`) | `(*Tjo).ListenAndServe` | `tjo.go:372` | **Keep** (optionally add `ListenAndServeContext(ctx)`) | Standard Go naming (`http.Server.ListenAndServe`); already traps `SIGINT`/`SIGTERM` for graceful shutdown. |

### 2b. Non-I/O, Constructors, and Stdlib Interfaces: Keep

- `filesystems/localfs.(*Disk).Close() error`: implements `io.Closer` (**keep**).
- `auth.VerifyPassword`, `auth.VerifyTOTP`, `(*Token).Verify`, `webhook.VerifySignature`: pure CPU/crypto verification with no I/O (**keep**).
- `jobs.GetMetadata`, `jobs.GetPayload`, `(*Job).GetPayloadString/Int/Bool`, `websocket.GetTypedMetadata`, `(*MemoryQueue).RemoveJob`, `(*QueueManager).GetQueue/RemoveQueue`, `(*WorkerPool).GetWorker/RemoveWorker`, `(*Scheduler).Dispatch`: in-memory map/struct accessors or registration helpers (**keep**).
- `websocket.(*Client).Send` / `SendMessage`: non-blocking buffered channel send (**keep**).
- Wiring constructors (`flags.New`, `gdpr.NewRequests`, `gdpr.NewTable`, `payments.NewManager`, `search.NewSQL`, `webhook.NewInbound`, `webhook.NewOutbound`): accept `*sql.DB` and return a configured handle without performing I/O during construction (**keep**; confirm none issue queries inside `New*`).

---

## 3. `bool` Return Values (Errors vs Predicates)

29 exported functions/methods in I/O packages return `bool`. Almost all are
idiomatic Go predicates or comma-ok lookups; only a few warrant changes.

### 3a. Proposed Changes / Review

| Package | Symbol | Location | Proposed Action | Rationale |
|---|---|---|---|---|
| `.` (`tjo`) | `(*BackgroundService).UnscheduleCron(name string) bool` | `services.go:257` | **Remove** | Already deprecated in favor of `app.Schedule.Remove`. |
| `.` (`tjo`) | `(*BackgroundService).GetCronEntry(name string) (cron.EntryID, bool)` | `services.go:271` | **Remove** | Companion to deprecated `ScheduleCron`. |
| `session` | `(*AuthSessionHandler).ValidateSession(r *http.Request) bool` | `session/session.go:272` | **Review** (`keep` as predicate vs return `error`) | Hides why a session failed (expired, fingerprint mismatch, missing). Check callers before changing. |

### 3b. Idiomatic Predicates, Comma-Ok Lookups, and `(T, bool, error)` Triads: Keep

- **Comma-ok lookups**: `(*FileSystemRegistry).Get`, `(*Job).GetPayloadValue`, `websocket.GetClient`, `websocket.GetHub` (**keep**).
- **Pure predicates**: `(*Validation).Valid`, `auth.ConstantTimeEquals`, `auth.EqualHash`, `auth.NeedsRehash`, `auth.Account.Activated`, `auth.Permissions.Allows`, `(*APIError).Retryable`, `(*Job).ShouldRetry`, `payments.PermanentError.Permanent` (and driver implementations), `(*SwishError).ConfirmedNotCreated`, `scheduler.(*Scheduler).Remove` (**keep**).
- **Feature-flag fail-closed predicate**: `flags.Enabled(ctx, name) bool` and `(*Set).Enabled(ctx, name, who) bool` (**keep**; callers needing storage errors already have `(*Set).Rule(ctx, name) (Rule, bool, error)`).
- **Already return `error`**: `database.(*QueryBuilder).Exists(ctx) (bool, error)`, `jobs.(*Job).GetPayloadBool(key) (bool, error)`, `flags.(*Set).Rule(ctx, name) (Rule, bool, error)`, `payments.(*StripeDriver).FindPendingIntent`, `payments.(*SwishDriver).ReconcilePendingRefund` (**keep**).

---

## 4. Exported Struct Fields That Should Be Options or Unexported

The audit flagged 63 structs with dependency fields or 8+ exported fields. Most
are plain data DTOs or declarative configuration structs where exported fields
are idiomatic Go (for example `payments.Intent`, `pdf.Invoice`, `jobs.Job`,
`admin.Resource`, `api.Op`, `config.Config`, `gdpr.Request`, `webhook.Delivery`)
and should be **kept as structs**.

The six structs below mix configuration, pre-initialization hooks, or mutable
runtime dependencies and warrant pre-v1.0 review:

| Package | Struct | Location | Issue Found | Proposed Action |
|---|---|---|---|---|
| `.` (`tjo`) | `Tjo` (19 exported fields) | `tjo.go:43` | `Views`, `Migrations`, `Env`, and `Clock` are "set before `New`" hooks; mutating them after `New` is racy, and leaving `Clock` nil has caused subtle wiring bugs. `EncryptionKey` exposes raw secret material as a mutable field, and `AppName`/`Debug`/`Server` duplicate `Config`. | **Review**: introduce functional `Option`s (`WithViews`, `WithMigrations`, `WithEnv`, `WithClock`) accepted by `New`, and unexport `EncryptionKey` (keep read-only accessor or `Config`). Decide whether `AppName`/`Debug` stay as shortcuts or live only on `Config`. |
| `email` | `Mail` (16 exported fields) | `email/mail.go:24` | Mixes SMTP/API config with mutable runtime channels (`Jobs`, `Results`), `HTTPClient`, and `Timeout` ("read once on first API send; changes after that have no effect"). | **Refactor to constructor + options**: `email.New(cfg email.Config, opts ...email.Option)` with unexported channels/HTTP client state. |
| `session` | `Session` (9 exported fields) | `session/session.go:19` | `CookieLifetime`, `CookiePersist`, and `CookieSecure` are `string` instead of `time.Duration` / `bool`, and `DBPool`/`RedisPool` are exported mutable fields on the same struct. | **Refactor before v1.0**: typed config fields (`time.Duration`, `bool`) and constructor options for store/pool wiring. |
| `render` | `Render` (11 exported fields) | `render/render.go:27` | `Funcs` and `RequestFuncs` are documented as "set before serving" alongside `Session`, `Gate`, `OnError`, and host/port settings. | **Review**: keep struct literal support or add `render.New(opts ...Option)` so post-start mutation cannot race with template rendering. |
| `security` | `Config` (18 fields) vs `SecurityConfig` (17 fields) | `security/config.go:12`, `security/headers.go:14` | Two overlapping top-level config structs with confusingly similar names (`SecurityConfig` is headers + CORS; `Config` is full security config). | **Rename / consolidate**: rename `SecurityConfig` to `HeadersConfig` (or embed cleanly under one `Config`). |
| `.` (`tjo`) vs `validate` | `tjo.Validation` vs `validate.Validator` | `validator.go:25`, `validate/` | Two parallel validation APIs (imperative `tjo.Validation` in root and struct-tag `validate.Validator` in `validate/`). | **Review**: decide whether `tjo.Validation` stays in root for form handlers or is consolidated into `validate/`. |

---

## 5. Cross-Cutting Pre-v1.0 Decisions (Sign-Off Needed)

### Decision A: `api/` Error Format (`success/error` Envelope vs RFC 9457 Problem Details)

**Resolved: Option 2 (RFC 9457 Problem Details, `application/problem+json` and
`application/problem+xml`)**.

Raised in #149 and tracked in #178: package `api` now emits RFC 9457
`api.ProblemDetails` across `WriteProblem`, `WriteProblemFor`, `Error`,
`ErrorFor`, `ValidationErrors`, `ValidationErrorsFor`, `Invalid`, `Handle`,
`api` middleware, `api/openapi.go`, `tjo make ts` (`Problem = ProblemDetails`),
and the `api` starter template. Success responses keep `api.Response` /
`api.Envelope[T]`; `ErrorInfo`, `ErrorResponse`, and `Response.Error` were
removed.

### Decision B: `tjo.New` Functional Options vs Struct Field Hooks

`Tjo.Views`, `Tjo.Migrations`, `Tjo.Env`, and `Tjo.Clock` are currently
exported fields set before calling `app.New(root)`. Moving them to
`tjo.WithViews(...)`, `tjo.WithMigrations(...)`, `tjo.WithEnv(...)`, and
`tjo.WithClock(...)` prevents post-`New` mutation and nil-clock drift, at the
cost of updating `tjotest`, starters, and `docs/configuration.md`.

### Decision C: `tjo.OpenDB` / `tjo.Migrate*` Context Parameter

Decide whether `OpenDB` and `Migrate*` on `*Tjo` take `ctx context.Context` as
their first parameter (full consistency with "context first on every I/O
method") or keep zero-arg `Migrate()` for starter `main.go` brevity alongside a
`MigrateContext(ctx)` variant.

**Decided (#178): context first, no variants without it.** `OpenDB`,
`Migrate`, `MigrateUp`, `MigrateDownAll`, `MigrateForce` and `MigrateSteps`
(renamed from `Steps`) on `*Tjo`, and the four `core.Migrate*` functions, take
`ctx` first. golang-migrate takes no context and its `GracefulStop` races, so
`internal/migratectx` applies one migration at a time and checks `ctx` between
them. `tjo upgrade` inserts `context.TODO()` in calls on a `*tjo.Tjo`.

### Decision D: Request IDs Without chi's `middleware` Package

**Resolved (#596, v0.24.0): tjo gives request IDs itself.** chi's `middleware`
package imports `net/http/pprof`, so tjo no longer uses it. The public surface
gains `tjo.RequestID(ctx)`, which replaces chi's `middleware.GetReqID` on tjo's
routers (it returns `""` there now; `tjo upgrade` has the `request-id` rule).
`activity.WithRequestID` stays the one way for a router of an application's own
to hand its ID to tjo's logging and activity log, so `logging` gets no second
bridge. `TestNoAlwaysLinkedPackageLinksPprof` keeps chi's `middleware` out of
`.`, `api`, `logging`, `ops`, `admin` and `activity`.

---

## 6. Phase 2 Execution Plan and v1.0 Compatibility Gate

1. **Sign-off (this PR)**: Jimmie and reviewers approve or adjust the
   keep/rename/remove tables and Decisions A, B, and C above.
2. **Phase 2 PRs (small, one concern per PR)**:
   - PR 2a: Remove the 8 `// Deprecated:` symbols (plus legacy
     `BackgroundService` cron helpers) with changelog entries and `tjo upgrade`
     checks/rewrites.
   - PR 2b: Context-first signatures on `SMSSender`/`sms`, `email.Mail`,
     `jobs.JobManager.Enqueue*`, and `database.Seeder*` (plus `tjo.Migrate*` if
     approved).
   - PR 2c: Struct/option cleanups (`email.Mail`, `session.Session`,
     `security.SecurityConfig`, and `Tjo` options if approved).
   - PR 2d (if Decision A picks Option 2): RFC 9457 migration across `api/`.
3. **v1.0 CI compatibility gate**:
   - At v1.0.0 tag creation, commit the v1.0 baseline snapshot (or compare
     against the latest v1.x tag using `scripts/apireview -diff` and/or
     `golang.org/x/exp/cmd/apidiff` / `gorelease`).
   - Add a required CI job in `.github/workflows/ci.yml` that fails any PR on
     `main` introducing an incompatible change (`Breaking > 0`) after v1.0.0.
