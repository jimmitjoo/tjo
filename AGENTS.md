# AGENTS.md

## One module

`email`, `llm`, `otel`, `sms` and `websocket` are packages of the root module.
They used to be separate modules in a Go workspace, and a root-level
`go test ./...` silently skipped all five: six defects (#25 to #28) and 71
reachable vulnerabilities shipped behind a green build that way. Since v0.15.0
there is one `go.mod`, so the plain commands cover everything:

```bash
go build ./... && go vet ./... && go test -short -race ./...
make vuln
```

A package that only an application opts into stays out of applications that do
not import it: the go command links packages, not modules. `deps_test.go`
holds the core's own closure to that.

## Generate code, do not write it

`tjo make` produces handlers, models, controllers, auth and migrations. Use it.
Generated output is deterministic and compiles; hand-written equivalents drift
from the templates and are how `tjo make auth` came to emit 181 references to a
struct that no longer existed.

```bash
tjo make handler Thing
tjo make controller Widget
tjo make model User
tjo make auth
tjo migrate up
```

The templates live in `cmd/tjo/templates/`. Changing generated code means
changing the template, not the output.

## Testing conventions

- **Every fix ships a regression test that was run against the unfixed code and
  observed to fail.** Not "a test was added" — the test is verified to fail
  first. If you cannot make it fail, you have not understood the bug.
- `-short` skips tests that need Docker or a live service. CI runs `-short`, so
  anything only covered without it is effectively uncovered.
- `-race` is not optional. Several fixed bugs were data races.
- Tests that need a service skip when its environment variable is unset:
  `TJO_TEST_POSTGRES_DSN`, `TJO_TEST_MYSQL_DSN`, `TJO_TEST_S3_ENDPOINT`.
  CI sets the Postgres and MySQL ones for the root module (MySQL 8.4, with
  `parseTime=true&loc=UTC` in the DSN as the framework's own DSN has it).
- No test may call a live third-party API. Two did, asserted only that
  something failed — equally true with no network — and were replaced with
  `httptest`.
- Generated views run under the framework's production CSP (`script-src
  'self'`, `style-src 'self'`): no inline `<script>`, no `on*=` attributes, no
  `javascript:` URLs, no `style=`. curl and httptest cannot see a violation, so
  `scripts/browser-e2e/run.sh <template>` drives each starter plus `make auth`
  in headless Chromium with `DEBUG=false`, and the `starter` CI job fails on any
  CSP violation, console error, or 4xx/5xx page, asset or link (#246, #250).
- Every `docs/*.md` guide with ` ```go ` code blocks must wire its blocks into
  `docs/guides_examples_test.go` (or `docs/examples_test.go`) so CI compiles
  them against the real framework packages (#180).

## Security-sensitive areas

Changes here need a regression test and careful review:

- `security/` — throttling, headers, validation, CSRF configuration
- `session/`, `middleware.go`, `routes.go` — session and CSRF installation
- `cmd/tjo/templates/` — **generated code is in scope for advisories.** A flaw
  in what `tjo make auth` emits is a framework vulnerability; see `.github/SECURITY.md`.
- `internal/jsonstrict` — request body parsing

Two recurring failure modes in this codebase, both of which have shipped:

1. **A control that removes itself when a dependency is missing.** The router
   installed CSRF only `if session != nil`, and session was assigned later, so
   it never ran. Fail closed and return an error instead.
2. **A fix verified at the function it changed rather than through the path a
   request takes.** The rate-limiter fix was correct and was defeated by a
   middleware mounted two lines earlier. Test through the router.

## Changelog fragments

Do not edit `CHANGELOG.md` in a PR. Write the entry to a file of its own,
`changes/<heading>/<issue>.md`, where `<heading>` is `added`, `changed`,
`deprecated`, `removed`, `fixed` or `security`; the file is the list entry
exactly as it will read in the changelog. Every PR adding to the end of the
same heading put the next PR in conflict and kept its CI from starting, so
`make changelog` folds the fragments in at release instead. Format and rules:
`changes/README.md`.

## How we write code

Do it well rather than fast. A change is done when you would defend every line
of it, not when CI is green. The principles, after Linus Torvalds:

- **Data structures first.** Get the types and the tables right and the code
  follows. Code that needs many branches to work around its data is a sign the
  data is wrong.
- **Good taste: remove the special case.** Prefer a shape where the edge case is
  the normal case over an extra `if` for it.
- **Break deliberately, never by accident.** Before v1.0 we break the API when
  that makes it right: v1.0 is when the API stops moving, and a wrong API kept
  for compatibility is kept forever. A breaking change is marked `!` in the
  commit (`feat(api)!:`), says what breaks and gives the upgrade steps in its
  changelog fragment. Breaking an application by accident, or silently, is a
  bug at any version. From v1.0, existing applications do not break.
  [docs/stability.md](docs/stability.md) is the policy, and `make release`
  enforces it.
- **Fix the cause where everyone passes.** Grep every caller; one fix in the
  shared function beats a guard in each caller.
- **Small patches that do one thing.** Split a refactor from a behaviour change,
  and keep each commit reviewable on its own.
- **Short, flat functions.** Deep nesting means the design is wrong, not that
  the function needs comments.
- **Boring over clever.** No abstraction until a second user needs it; the
  standard library before a dependency.
- **Show it.** The test that fails first, the reproduction, the measurement.
  Claims in a PR without evidence do not count.
- **Be direct in review**, about the code and never about the person.

## Money, locks, state and third-party calls: design first

The same classes of defect came back in review after review in v0.20 to v0.22
(#222, #225, #226, #233, #234 needed three to seven rounds each), and each
patch tended to open the next edge case. For a change that moves money, takes a
lock or lease, changes stored state, or calls a payment, mail or other
provider, write the design before the code and put it at the top of the PR:

- **Invariants**: what must always hold (no charge without a plan, stock never
  below zero, one receipt per order).
- **Failure timeline**: what happens if the provider's answer is lost, if the
  process dies between the external call and the commit, during downtime, and
  after restart; and what two concurrent calls on the same row do.
- **Which errors are ambiguous**: see item 3 below.

Get the design reviewed before building on it. A design that holds needs one
or two code rounds; a patch on a patch needs five.

## Failure checklist

Go through this before opening a PR, and as a reviewer go through all of it
and report every finding in the first round, not only the blockers.

1. **After an external side effect, finish the bookkeeping.** Once a payment,
   refund, mail or upload has been sent, record it with
   `context.WithoutCancel` (plus a timeout), not the request's context.
2. **Compare-and-set every state change.** `UPDATE ... WHERE id = ? AND status
   = ?` and check `RowsAffected` (0 means someone else won). On MySQL the
   count is changed rows by default and matched rows with
   `clientFoundRows=true`, so test with both DSNs. Lock rows in a fixed order. Every `BeginTx` helper has `defer tx.Rollback()`.
   A new SQL test goes through `internal/testdb.ForEach`, which runs it on
   every engine, both modes included.
3. **Ambiguous is not permanent.** Timeouts, network errors, 408, 409, 429,
   5xx and provider codes such as Swish RP09 mean "unknown". Never release a
   reservation or mark something failed until the provider has confirmed
   absence, or a settle window has passed.
4. **Four databases.** SQLite, PostgreSQL, MySQL 8.4 and MariaDB 11. No
   `INSERT IGNORE`; a MySQL key column is `internal/sqlkeys` (a NO PAD
   binary collation: `utf8mb4_bin` ignores trailing spaces), never a
   collation written by hand; always check `rows.Err()`; no
   `CREATE INDEX IF NOT EXISTS` (MySQL rejects it).
5. **Strict fakes.** A fake provider checks method, path, API version and
   amounts against the provider's documentation, and the tests make it lose
   answers, time out, answer 5xx and deliver webhooks twice and out of order.
6. **Generated apps run in production mode.** Every starter survives
   `./app migrate` twice, `migrate up/down/up`, and starting without optional
   API keys (the feature answers 503). No inline `<script>`, `on*=` or
   `javascript:` in views: production CSP blocks them. Wire clocks and
   options through a real `tjo.New`, where `app.Clock` is nil, not only
   `tjotest.New`.
7. **Authorize every scoped route.** A route under `/team/{team}/` or a
   tenant scope has router tests for signed out, non-member, and member
   without the role on mutations.
8. **No sleeping in tests.** Synchronize with channels, `clock.Fake` or
   `testing/synctest`. A test that depends on real time flakes in CI.

## Layout

| Path | What |
|---|---|
| `tjo.go`, `routes.go`, `middleware.go` | framework wiring |
| `api/` | REST helpers, versioning, rate limiting |
| `cache/`, `session/` | cache (Redis, SQL, Badger) and session (cookie, Redis, SQL) backends |
| `cmd/tjo/` | the CLI, its templates, and the MCP server |
| `core/` | minimal helpers usable without the framework |
| `database/` | query builder, migrations, seeding |
| `security/` | throttling, headers, validation |
| `admin/` | model-driven CRUD panel |
| `.github/` | CI, `CONTRIBUTING.md`, `SECURITY.md`, issue and PR templates |
| `scripts/` | release, changelog and CI helpers, `run-tests` |
| `ops/` | self-hosted operations dashboard |
| `email/`, `llm/`, `otel/`, `sms/`, `websocket/` | opt-in packages, linked only when imported |

## Conventions

- Everything on GitHub is written in English: issues, pull request titles and
  descriptions, reviews, comments, commit messages and code.
- Comments explain **why**, not what. Several in this codebase record a bug that
  a change prevents — do not delete those when refactoring past them.
- Commit messages describe the defect and the evidence, not the diff.
- Prefer the standard library. v0.9.0 removed four dependencies by replacing
  them with stdlib calls or forty lines.
- Go 1.26 is the language floor (`go.mod`) and the toolchain line. Do not raise
  the floor without a reason that names the feature, or the fix that cannot be
  taken under the current one: it moved from 1.25 because golang.org/x/net,
  golang.org/x/crypto and OpenTelemetry stopped shipping security fixes for it.
