# Packages

Root module, importable individually.

| Package | What it is for |
|---|---|
| `tjo` | framework wiring: `New`, routing, middleware, `RotateCSRFToken` |
| `auth` | passwords, login, single-use tokens, TOTP, recovery codes, remember-me, passkeys, organizations and roles. Verbs plus store interfaces; owns no table |
| `admin` | model-driven CRUD panel over your structs. Reflection, server-rendered, no build step |
| `ops` | self-hosted dashboard: errors, slow requests, slow queries, queues, cron, health |
| `jobs` | database-backed queue, workers, and durable checkpointed workflows |
| `database` | query builder, migrations, seeding, health checks |
| `session` | session stores: cookie, Redis, SQL |
| `cache` | Redis, SQL and Badger caches (`badgercache` is opt-in) |
| `sse` | server-sent events, and topic broadcast to subscribed streams |
| `security` | throttling, security headers, validation, CSRF configuration |
| `render` | html/template rendering with typed page data |
| `filesystems` | local, S3 and MinIO |
| `urlsigner` | signed URLs |
| `api` | REST helpers, versioning, rate limiting |
| `core` | helpers usable without the framework |

Opt-in packages of the same root module (linked only when imported, so apps that do not import them carry none of their vendor SDKs):

| Package | Vendor weight kept opt-in |
|---|---|
| `email` | mailer SDKs |
| `llm` | OpenAI and Anthropic SDKs |
| `otel` | the OpenTelemetry SDK |
| `sms` | Twilio and Vonage SDKs |
| `websocket` | WebSocket transport dependencies |
| `cache/badgercache` | embedded Badger store |
| `filesystems/s3filesystem`, `miniofilesystem` | AWS S3 and MinIO SDKs |

Because everything lives in one Go module since v0.15.0, a root-level `go test -short -race ./...` covers all of them.

## Choosing between them

- Storing a password, checking one, or issuing anything a browser presents
  later: `auth`. Never hand-rolled.
- A screen for internal staff over existing tables: `admin`.
- "Is it broken and why": `ops`.
- Work that must survive a crash or a deploy: `jobs`, with `Step` if the work
  has stages that must not repeat.
- Pushing a change to a connected browser: `sse`.
