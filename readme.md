# Tjo

[![CI](https://github.com/jimmitjoo/tjo/actions/workflows/ci.yml/badge.svg)](https://github.com/jimmitjoo/tjo/actions/workflows/ci.yml)
[![OpenSSF Scorecard](https://api.securityscorecards.dev/projects/github.com/jimmitjoo/tjo/badge)](https://scorecard.dev/viewer/?uri=github.com/jimmitjoo/tjo)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/tjo-logo-dark.svg">
  <img alt="Tjo" src="docs/assets/tjo-logo.svg" width="220">
</picture>

A batteries-included Go web framework for applications that handle users, money,
and stored state.

## Why use a framework when an agent can write the app?

An agent can write a working checkout, login flow, or job queue in an afternoon.
What it usually misses are the failure cases that only show up in production: a
lost payment or SMS answer, two webhooks racing on the same order, a strict
production CSP broken by inline handlers, money rounding and VAT rules, or the
differences between SQLite, PostgreSQL, MySQL 8.4, and MariaDB 11.

Tjo solves that plumbing once, tests its SQL on all four databases and every
starter in a real browser, and ships fixes in its packages (auth, sessions,
payments, jobs, and more) to every application through `go get -u`. Code that
`tjo new` and `tjo make` generate into your repository stays yours to own, with
upgrade notes in `CHANGELOG.md` whenever a release calls for a change there.

**When Tjo is not worth it:** if you are building a small prototype, an internal
script, or a stateless service with no auth, payments, or background jobs,
`net/http` and the standard library are simpler and faster to own.

## Installation

Download a prebuilt CLI for macOS, Linux or Windows from the
[latest release](https://github.com/jimmitjoo/tjo/releases/latest), or build
from source:

```bash
go install github.com/jimmitjoo/tjo/cmd/tjo@latest
```

macOS binaries are unsigned, so Gatekeeper will ask before the first run.

## Requirements

- Go 1.26+ (to build applications; not needed to run the CLI)

## Features

- Chi Router - Fast and lightweight HTTP router
- HTTPS from the binary - Let's Encrypt with a required host policy, or your own certificate; off unless configured ([docs](docs/tls.md))
- OpenAPI 3.1 - Described in Go beside the route, no build step, with a test that fails when a handler drifts from its declaration ([docs](docs/openapi.md))
- Query Builder - One way to read and write rows: a context on every query, scanned into your structs with `database.All` and `database.One`, and generated models built on it ([docs](docs/query-builder.md))
- Multi-Database Support - PostgreSQL, MySQL, MariaDB, SQLite (PostgreSQL needs `WithDialect`, see [query builder docs](docs/query-builder.md#database-dialects))
- Internationalisation - CLDR plurals, locale negotiation, right-to-left, and the framework's own strings translatable ([docs](docs/i18n.md))
- Admin Panel - Model-driven CRUD over your own structs, server-rendered, no build step ([docs](docs/admin.md))
- Ops Dashboard - Self-hosted errors, slow queries, job queue, cron and health ([docs](docs/admin.md#the-ops-dashboard))
- Authentication - Passwords, 2FA with recovery codes, remember-me, passkeys, social login, organizations and roles, as a package rather than generated code ([social login docs](docs/social-login.md))
- Authorization - Policy-based resource authorization with `tjo make policy` ([docs](docs/authorization.md))
- Security First - CSRF protection, rate limiting, input validation, XSS prevention, 2FA ([validation docs](docs/validation.md))
- Payments - Stripe, Klarna, and Swish payment intents, captures, refunds, and webhooks ([docs](docs/payments.md))
- Money & Tax - Integer minor-unit money arithmetic with locale formatting, plus EU/Nordic VAT calculation and reverse charge ([money docs](docs/money.md), [tax docs](docs/tax.md))
- Feature Flags - Flags defined in code, stored rules, sticky percentage rollouts per user or tenant ([docs](docs/feature-flags.md))
- GDPR - Data export and erasure requests run as jobs, over a registry of personal-data sources ([docs](docs/gdpr.md))
- Inventory & State Machine - Atomic stock reservations with expiry, and compare-and-set state transitions with audit history ([docs](docs/inventory.md))
- PDF Invoices - Pure-Go PDF invoice and receipt generation ([docs](docs/pdf.md))
- Image Pipeline - Upload, resizing, WebP/JPEG variants, and responsive `srcset` helpers ([docs](docs/images.md))
- Full-Text Search - Portable search across SQLite FTS5, PostgreSQL tsvector, and MySQL ([docs](docs/search.md))
- Webhooks - Inbound signature verification and signed outbound delivery with retries and delivery log ([docs](docs/webhooks.md))
- Notifications - Multi-channel notifications across mail, SMS, in-app, and webhooks ([docs](docs/notifications.md))
- API Idempotency - `Idempotency-Key` middleware backed by SQL or cache ([docs](docs/idempotency.md))
- Outbound HTTP Client - Timeouts, retries, circuit breaker, and SSRF guard ([docs](docs/http-client.md))
- Deterministic Clock - Injectable application clock with `clock.Fake` and `tjotest` time travel ([docs](docs/testing.md))
- Domain Events - Typed event bus with sync and async listeners ([docs](docs/events.md))
- Email System - Multiple provider support with templates ([docs](docs/mail.md))
- Caching - Redis and Badger cache implementations
- Background Jobs - Database-backed queue with cron scheduler and durable, checkpointed workflows ([docs](docs/scheduling.md))
- WebSocket & SSE - Real-time hub pattern and server-sent events with topic broadcast ([docs](docs/realtime.md))
- File Storage - Local disk, S3, MinIO, and in-memory filesystem integrations ([docs](docs/filesystems.md))
- SMS Integration - Multiple SMS provider support ([docs](docs/modules.md))
- Templates - standard `html/template` views with layouts, partials and typed page data
- Logging & Metrics - Structured logging with health monitoring
- OpenTelemetry - Distributed tracing and observability ([docs](docs/opentelemetry.md))
- LLM Integration - Chat, tools, structured output and embeddings over the first-party SDKs ([docs](docs/modules.md#llm-module))
- Vector Search - pgvector and sqlite-vec in the query builder
- Session Management - Secure session handling with multiple stores
- CLI Tools - Project scaffolding and code generation
- AI-Native Development - MCP server for AI assistants

### Building the CLI from a checkout

```bash
git clone https://github.com/jimmitjoo/tjo
cd tjo
make build
```

This creates the `tjo` executable in `dist/tjo`. Add it to your PATH for global access.

### Go Install

```bash
go install github.com/jimmitjoo/tjo/cmd/tjo@latest
```

## Quick Start

### Create a New Project

Choose server-rendered Go templates + htmx (default, no Node required) or Inertia + React + Vite (needs Node 20+):

```bash
tjo new myapp              # Server-rendered templates + htmx (default, no Node)
tjo new myapp -t inertia   # Inertia + React + Vite (needs Node)
```

When run in a terminal without `-t`, `tjo new myapp` asks which frontend you want (Enter picks templates + htmx). Non-interactive runs (CI, scripts, agents) always pick the default without prompting.

```bash
cd myapp
tjo run
```

### Starter Templates

Tjo includes starter templates for common use cases:

```bash
tjo new myapp                      # Default template (html/template + htmx, no Node)
tjo new myapp -t inertia           # Inertia + React + Vite starter (needs Node)
tjo new myapp -t blog              # Blog starter
tjo new myapp -t api               # API-only starter
tjo new myapp -t saas              # SaaS starter with billing
tjo new myapp -t shop              # Shop with catalogue, cart, checkout, payments and admin
```

| Template | Description |
|----------|-------------|
| `default` | Server-rendered web app (`html/template` + htmx, no Node; add auth with `tjo make auth`) |
| `inertia` | Inertia.js + React + Vite single-page app with Go handlers (needs Node; [docs](docs/inertia.md)) |
| `blog` | Blog with posts and author-gated writing and editing |
| `api` | REST API with versioning and JWT auth |
| `saas` | SaaS with teams, Stripe billing and subscriptions |
| `shop` | Shop with catalogue, search, images, cart, checkout, Stripe/Klarna payments, PDF receipts and admin ([docs](docs/shop.md)) |

### Running Your Application

```bash
tjo run              # Start the application
tjo run --watch      # Hot-reload during development (requires air)
tjo run -w           # Short form
```

The CSS needs no Node. `tjo tailwind install` downloads the Tailwind release
tjo pins to `./bin` and checks its SHA-256. `tjo run` then builds
`public/css/styles.css` before it starts the app, and `tjo run -w` keeps
Tailwind watching beside it. An app with `node_modules` can build through npm
instead.

### Project Structure

```
myapp/
├── .env                 # Environment configuration
├── Makefile             # Build and development commands
├── main.go              # Entry point and application wiring
├── routes.go            # Application routes
├── handlers/            # HTTP handlers
├── middleware/          # Custom middleware
├── data/                # Models and database logic
├── migrations/          # Database migrations
├── views/               # HTML and mail templates (views/mail/)
├── resources/           # Frontend source assets (Tailwind CSS)
└── public/              # Static assets
```

## CLI Commands

```bash
tjo new <name>           # Create new project
tjo new <name> -t <tpl>  # Create with starter template
tjo run                  # Run application
tjo run -w               # Run with hot-reload
tjo migrate              # Run migrations up
tjo migrate down         # Rollback last migration
tjo migrate reset        # Reset all migrations
tjo migrate status       # Version, dirty flag, applied and pending
tjo migrate up --dry-run # Print what would run; exit 3 if anything would
tjo make model <name>    # Create model
tjo make handler <name>  # Create handler
tjo make migration <name># Create migration
tjo make mail <name>     # Create email template
tjo make auth            # Setup authentication
tjo make session         # Create session tables
tjo mcp                  # Start MCP server
```

## AI-Native Development (MCP)

Tjo includes an MCP server for AI assistants like Claude Code and Cursor.

### Setup

Add to your MCP config:

```json
{
  "mcpServers": {
    "tjo": {
      "command": "tjo",
      "args": ["mcp"]
    }
  }
}
```

### Available Tools

| Tool | Description |
|------|-------------|
| `tjo_create_project` | Create a new Tjo project |
| `tjo_create_model` | Create a database model |
| `tjo_create_handler` | Create an HTTP handler |
| `tjo_create_migration` | Create a database migration |
| `tjo_create_middleware` | Create middleware |
| `tjo_create_mail` | Create email template |
| `tjo_run_migrations` | Run pending migrations (`dry_run` lists them with their SQL instead) |
| `tjo_rollback` | Rollback migrations (`dry_run` lists them with their SQL instead) |
| `tjo_migrate_status` | The database's migration version, dirty flag, and each migration applied or pending |
| `tjo_setup_auth` | Setup auth with 2FA |
| `tjo_create_session_table` | Create session table |
| `tjo_setup_docker` | Generate Docker config |
| `tjo_module_info` | Get module setup instructions |
| `tjo_routes_list` | List HTTP routes registered in `routes*.go` |
| `tjo_schema_describe` | Describe tables and columns in the live database |
| `tjo_config_describe` | Report configured, recognised, and missing `.env` keys (secrets redacted) |
| `tjo_docs` | Read and search embedded docs for the installed Tjo version |

### Usage

Just ask your AI assistant:

- "Create a User model with name and email"
- "Add a migration to create a posts table"
- "Create a handler for managing products"
- "Setup authentication for my app"

## Opt-in Modules

Import only what you need:

```go
import (
    "log"

    "github.com/jimmitjoo/tjo"
    "github.com/jimmitjoo/tjo/sms"
    "github.com/jimmitjoo/tjo/email"
    "github.com/jimmitjoo/tjo/websocket"
    "github.com/jimmitjoo/tjo/otel"
)

func main() {
    if _, err := tjo.New(rootPath, tjo.WithModules(
        sms.NewModule(),
        email.NewModule(),
        websocket.NewModule(),
        otel.NewModule(
            otel.WithServiceName("my-app"),
            otel.WithOTLPExporter("localhost:4317", true),
        ),
    )); err != nil {
        log.Fatal(err)
    }
}
```

### Module Configuration

```go
// SMS with Twilio
sms.NewModule(sms.WithTwilio(accountSid, apiKey, apiSecret, fromNumber))

// Email with SMTP
email.NewModule(
    email.WithSMTP("smtp.example.com", 587, "user", "pass", "tls"),
    email.WithFrom("noreply@example.com", "My App"),
)

// WebSocket with auth
websocket.NewModule(
    websocket.WithAllowedOrigins([]string{"https://example.com"}),
    websocket.WithAuthenticateConnection(myAuthFunc),
)
```

## Configuration

Configuration via `.env` file:

```env
# Application
APP_NAME=MyApp
DEBUG=true
PORT=4000

# Database
DATABASE_TYPE=postgres
DATABASE_HOST=localhost
DATABASE_PORT=5432
DATABASE_NAME=myapp
DATABASE_USER=postgres
DATABASE_PASS=password

# Cache
CACHE=redis
REDIS_HOST=localhost
REDIS_PORT=6379

# Session
SESSION_TYPE=redis
COOKIE_LIFETIME=1440

# OpenTelemetry (optional)
OTEL_ENABLED=false
OTEL_SERVICE_NAME=my-app
OTEL_ENDPOINT=localhost:4317
```

## Security

- Cross-origin request protection (`net/http.CrossOriginProtection`) and CSRF tokens
- Security headers (CSP, HSTS, frame protection) and CORS on every response, mounted by `tjo.New`
- Rate limiting and throttling, with trusted-proxy-aware client IP resolution
- Input validation and sanitization
- SQL injection prevention
- XSS protection
- Secure password hashing (bcrypt)
- Two-Factor Authentication (TOTP)

To report a vulnerability, see [SECURITY.md](.github/SECURITY.md). Reports go through
GitHub private vulnerability reporting, not public issues.

Four advisories have been published and fixed, all explained in the
[changelog](CHANGELOG.md) with what was measured rather than only what changed.
Generated code is in scope: a flaw in what `tjo make auth` produces is a flaw in
the framework.

`govulncheck` gates every build across the repository, weekly as well as on
every change. Run it yourself:

```bash
make vuln
```

## Authentication

The `auth` package works with `net/http` and your own storage. It declares
interfaces and provides verbs; it never owns a table, so an application that
needs to join on users has one users table rather than two.

```go
// Login. The lookup and the comparison happen unconditionally, in that order,
// so an unknown address costs the same as a known one.
account, err := auth.Authenticate(ctx, store, email, password)

// Password reset. Single-use, database-persisted, bound to a user, and
// consumed atomically.
token, _ := auth.NewResetToken(userID, auth.PurposePasswordReset, time.Hour)
resetStore.Save(ctx, token)          // mail token.PlainText; only the hash is stored

userID, hash, err := auth.ResetPassword(ctx, resetStore, policy, submitted, newPassword)

// Social login. Resolve decides which account a verified identity signs into,
// and never merges on an email -- see docs/social-login.md.
identity, err := google.Finish(ctx, ceremonyState, r)
resolution, err := auth.Resolve(ctx, identities, identity, auth.ResolveOptions{
    CurrentAccountID: signedIn, Accounts: accounts,
})

// Organizations, which is where multi-tenancy lives.
err = auth.Authorize(ctx, orgs, perms, orgID, accountID, auth.PermManageMembers)
qb, err := auth.ScopeTo(ctx, database.NewQueryBuilder(db).Table("invoices"), "organization_id")
invoices, err := database.All[Invoice](ctx, qb.Where("status", "=", "unpaid"))
```

`SQLResetStore` ships for PostgreSQL, MySQL and SQLite because token consumption
has to be atomic, and a SELECT-then-UPDATE implementation loses that race with
somebody else's account as the prize.

## Agent evaluation

Can a coding agent build a working Tjo application? [`evals/`](evals/) measures
it with the compiler as the grader — a task passes if the project builds, vets
and passes its own tests.

```bash
make build
go run ./evals -cli $(pwd)/dist/tjo              # deterministic baseline
go run ./evals -cli $(pwd)/dist/tjo -agent '...' # with a model in the loop
```

The deterministic baseline is 5/5. No generative number has been published yet;
see [evals/README.md](evals/README.md) for why one without a named model, prompt
and date is worse than none.

## Testing your application

`tjotest` builds the real application inside a test and sends requests through
its router, so session, CSRF and every other middleware are on the path:

```go
func TestThing(t *testing.T) {
    app := tjotest.New(t)
    h := &handlers.Handlers{App: app.Tjo}
    app.Router().Get("/thing", h.Thing)

    res := app.Get("/thing")                          // httptest.ResponseRecorder
    res = app.Post("/thing", url.Values{"name": {"x"}}) // with the CSRF token
    _ = app.Mails()                                   // mail sent, captured
}
```

Each app gets its own temporary root, an SQLite database there, the in-memory
session store, and capturing fakes for mail and SMS. Pass the migrations your
application embeds with `tjotest.New(t, tjotest.WithMigrations(...))`
and they run on the fresh database. Each test app reads its configuration from
`Tjo.Env` rather than process globals, so tests may call `t.Parallel()` (unless
the test itself calls `t.Setenv`). `tjo make handler` and `tjo make controller`
generate tests that use it.

What a request passes on its way to the handler:

| | On the path |
|---|---|
| The framework's middleware: request ID, logging, recovery, security headers, CORS, session, cross-origin protection, CSRF | Yes, in production order |
| The application's views | Yes: read from `views/` beside the module's `go.mod`, or from `Views` when an option sets it. A view that fails to render fails the test |
| The application's `routes.go`: its own middleware and routes | No, from a test in `handlers`: `routes()` belongs to package `main`. The test mounts the handler itself |
| The application's migrations | Only when passed through an option. They are not read from disk, because PostgreSQL or MySQL migrations do not run on the test's SQLite |
| `.env`, the real mailer and SMS provider | No |

To put the application's own middleware and routes on the path, test from
package `main` and let `routes()` mount them on the test application's router:

```go
func TestHome(t *testing.T) {
    app := tjotest.New(t)
    a := &application{
        App:        app.Tjo,
        Handlers:   &handlers.Handlers{App: app.Tjo},
        Middleware: &middleware.Middleware{App: app.Tjo},
    }
    a.routes() // before mounting anything else

    res := app.Get("/")
}
```

## Testing the framework

```bash
make test              # Run all tests
make vuln              # Known vulnerabilities reachable from our code
scripts/run-tests -p ./pkg   # Test specific package
scripts/run-tests -c         # With coverage
scripts/run-tests -s         # Skip Docker tests
make cover             # Coverage report
```

Some tests need a service and skip without one:

```bash
# PostgreSQL integration tests (database/postgres_integration_test.go)
docker run -d --name tjo-pg -e POSTGRES_PASSWORD=secret -e POSTGRES_USER=tjo \
  -e POSTGRES_DB=tjotest -p 5432:5432 postgres:16-alpine
TJO_TEST_POSTGRES_DSN='postgres://tjo:secret@localhost:5432/tjotest?sslmode=disable' go test ./database/...
```

## Documentation

- [docs/modules.md](docs/modules.md) - Module guide
- [docs/opentelemetry.md](docs/opentelemetry.md) - OpenTelemetry guide
- [docs/query-builder.md](docs/query-builder.md) - Query builder guide
- [docs/social-login.md](docs/social-login.md) - Social login and the linking policy
- [docs/openapi.md](docs/openapi.md) - Describing an API, and generating OpenAPI 3.1
- [docs/tls.md](docs/tls.md) - Serving HTTPS from the binary, and when not to
- [docs/configuration.md](docs/configuration.md) - Configuration reference
- [docs/stability.md](docs/stability.md) - What a release may break, deprecation, security support and the Go versions
- [Testing the framework](docs/testing-the-framework.md) - running tjo's own tests
- [CLAUDE.md](CLAUDE.md) - AI assistant guide

## Contributing

Pull requests welcome at [github.com/jimmitjoo/tjo](https://github.com/jimmitjoo/tjo/).

## License

MIT License

## For coding agents

- [AGENTS.md](AGENTS.md) — how to work in this repository, and the traps that have shipped defects here
- [llms.txt](llms.txt) — a short orientation, leading with what models get wrong about this framework
- [llms-full.txt](llms-full.txt) — the same with signatures and worked examples
- [skills/tjo](skills/tjo) — an Agent Skills bundle, installable as a Claude Code plugin:

  ```
  /plugin marketplace add jimmitjoo/tjo
  /plugin install tjo@tjo
  ```

- `tjo mcp` — a Model Context Protocol server over stdio: the generators, plus
  introspection over your application's routes, schema and configuration, plus
  the documentation of the version you have installed.

Whether any of this changes what an agent produces is a measurable question and
[evals/README.md](evals/README.md) says how it is measured, including that the
number has not been recorded yet.
