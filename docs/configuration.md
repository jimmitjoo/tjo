# Configuration Reference

Tjo uses environment variables for configuration. All settings are loaded at startup and validated before the application starts.

## Quick Start

Create a `.env` file in your project root:

```env
APP_NAME=myapp
DEBUG=true
PORT=4000
KEY=your-32-character-encryption-key
```

---

## Application Settings

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `APP_NAME` | Application name (used in logs, emails) | - | No |
| `APP_URL` | Full application URL | - | No |
| `DEBUG` | Enable debug mode | `false` | No |
| `KEY` | 32-character encryption key; signs activation and password-reset links | - | Yes, unless `DEBUG=true` |
| `RENDERER` | Template engine (`go`, standard `html/template`) | `go` | No |
| `CACHE` | Cache driver: `redis`, `database` (SQLite/PostgreSQL/MySQL), `badger` (needs `badgercache.NewModule()`), or empty | - | No |

### Generating an Encryption Key

```bash
tjo make key
```

---

## Server Settings

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `PORT` | HTTP server port | `4000` | No |
| `SERVER_NAME` | Server hostname | - | No |
| `SECURE` | Enable HTTPS | `true` | No |

### Example

```env
PORT=8080
SERVER_NAME=api.example.com
SECURE=true
```

---

## Database Settings

Tjo supports PostgreSQL, MySQL/MariaDB, and SQLite.

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `DATABASE_TYPE` | Database type: `postgres`, `mysql`, `mariadb`, `sqlite` | - | If using DB |
| `DATABASE_HOST` | Database server hostname | - | If using DB |
| `DATABASE_PORT` | Database server port | `5432` | No |
| `DATABASE_USER` | Database username | - | If using DB |
| `DATABASE_PASS` | Database password | - | If using DB |
| `DATABASE_NAME` | Database name | - | If using DB |
| `DATABASE_SSL_MODE` | SSL mode for PostgreSQL | `disable` | No |
| `DATABASE_TABLE_PREFIX` | Table name prefix | - | No |

### PostgreSQL Example

```env
DATABASE_TYPE=postgres
DATABASE_HOST=localhost
DATABASE_PORT=5432
DATABASE_USER=myapp
DATABASE_PASS=secret
DATABASE_NAME=myapp_db
DATABASE_SSL_MODE=disable
```

### MySQL/MariaDB Example

```env
DATABASE_TYPE=mysql
DATABASE_HOST=localhost
DATABASE_PORT=3306
DATABASE_USER=myapp
DATABASE_PASS=secret
DATABASE_NAME=myapp_db
```

### SQLite Example

```env
DATABASE_TYPE=sqlite
DATABASE_NAME=app.db
```

SQLite databases are stored in the `data/` directory by default.

`OpenDB` adds four settings to a SQLite DSN, each unless the DSN sets it
itself:
- a five-second `busy_timeout`;
- `foreign_keys(1)`;
- `_time_format=sqlite`;
- `_timezone=UTC`.

The last two matter because SQLite has no time type, so `WHERE expiry > ?` and
`ORDER BY created_at` compare text. They make every `time.Time` stored as UTC
text in one format, `database.SQLiteTimeFormat`
(`2006-01-02 15:04:05.999999999+00:00`), whose text order is its time order,
and times read back come back in UTC. The SQLite migration templates default
`created_at` and `updated_at` to the same text. A database written before
v0.24.0 holds its writers' local time text: rewrite it once with
`database.RewriteSQLiteTimes` (see the v0.24.0 Upgrading notes, #389).

---

## Redis Settings

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `REDIS_HOST` | Redis server hostname | `localhost` | If using Redis |
| `REDIS_PORT` | Redis server port | `6379` | No |
| `REDIS_PASSWORD` | Redis password | - | No |
| `REDIS_PREFIX` | Key prefix for namespacing | - | No |

### Example

```env
REDIS_HOST=localhost
REDIS_PORT=6379
REDIS_PASSWORD=secret
REDIS_PREFIX=myapp
```

---

## Session Settings

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `SESSION_TYPE` | Session storage: `cookie`, `redis`, `database` | `cookie` | No |

### Session Types

- **cookie**: In-memory server-side store, session ID in a cookie (default). Data does not survive a restart and is not shared between replicas — fine for a single process, not for more than one.
- **redis**: Server-side sessions in Redis
- **database**: Server-side sessions in database

---

## Cookie Settings

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `COOKIE_NAME` | Session cookie name | `tjo_session` | No |
| `COOKIE_LIFETIME` | Cookie lifetime in minutes | `1440` (24 hours) | No |
| `COOKIE_PERSIST` | Persist cookie across browser sessions | `true` | No |
| `COOKIE_SECURE` | Require HTTPS for cookies | `true` | No |
| `COOKIE_DOMAIN` | Cookie domain scope | - | No |

### Example

```env
COOKIE_NAME=myapp_session
COOKIE_LIFETIME=10080   # 7 days
COOKIE_PERSIST=true
COOKIE_SECURE=true
COOKIE_DOMAIN=.example.com
```

---

## Email Settings (SMTP)

Mail is sent by the email module: pass `email.NewModule()` to `app.New`.
`SMTP_HOST` or `MAILER_API` set without it stops `New` with an error.

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `SMTP_HOST` | SMTP server hostname | - | If sending email |
| `SMTP_PORT` | SMTP server port | `587` | No |
| `SMTP_USERNAME` | SMTP username | - | If required by server |
| `SMTP_PASSWORD` | SMTP password | - | If required by server |
| `SMTP_ENCRYPTION` | Encryption: `tls`, `ssl`, `none` | `tls` | No |
| `MAIL_FROM_ADDRESS` | Default from email | - | If sending email |
| `MAIL_FROM_NAME` | Default from name | - | No |
| `MAIL_DOMAIN` | Email domain | - | No |

### SMTP Example

```env
SMTP_HOST=smtp.mailgun.org
SMTP_PORT=587
SMTP_USERNAME=postmaster@mg.example.com
SMTP_PASSWORD=secret
SMTP_ENCRYPTION=tls
MAIL_FROM_ADDRESS=noreply@example.com
MAIL_FROM_NAME=MyApp
```

### API-Based Email

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `MAILER_API` | API provider name | - | If using API |
| `MAILER_KEY` | API key | - | If using API |
| `MAILER_URL` | API endpoint URL | - | If using API |

---

## File Storage Settings

S3 needs `s3filesystem.NewModule()` passed to `app.New`; `S3_BUCKET` set
without it stops `New` with an error. MinIO needs `miniofilesystem.NewModule()`;
`MINIO_SECRET` set without it logs a warning.

### Amazon S3

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `S3_KEY` | AWS access key ID | - | If using S3 |
| `S3_SECRET` | AWS secret access key | - | If using S3 |
| `S3_REGION` | AWS region | - | If using S3 |
| `S3_BUCKET` | S3 bucket name | - | If using S3 |
| `S3_ENDPOINT` | Custom endpoint (for S3-compatible) | - | No |

### S3 Example

```env
S3_KEY=AKIAIOSFODNN7EXAMPLE
S3_SECRET=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY
S3_REGION=us-east-1
S3_BUCKET=myapp-uploads
```

### MinIO

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `MINIO_ENDPOINT` | MinIO server endpoint | - | If using MinIO |
| `MINIO_ACCESS_KEY` | MinIO access key | - | If using MinIO |
| `MINIO_SECRET` | MinIO secret key | - | If using MinIO |
| `MINIO_REGION` | MinIO region | - | No |
| `MINIO_BUCKET` | MinIO bucket name | - | If using MinIO |
| `MINIO_USE_SSL` | Use SSL for MinIO | `false` | No |

### MinIO Example

```env
MINIO_ENDPOINT=127.0.0.1:9000
MINIO_ACCESS_KEY=minioadmin
MINIO_SECRET=minioadmin
MINIO_USE_SSL=false
MINIO_REGION=us-east-1
MINIO_BUCKET=uploads
```

---

## Logging Settings

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `LOG_LEVEL` | Log level: `trace`, `debug`, `info`, `warn`, `error`, `fatal` | `info` | No |
| `LOG_FORMAT` | Log format: `json`, `text` | `json` | No |

### Example

```env
# Development
LOG_LEVEL=debug
LOG_FORMAT=text

# Production
LOG_LEVEL=info
LOG_FORMAT=json
```

---

## Background Jobs Settings

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `JOB_WORKERS` | Number of worker goroutines | `5` | No |
| `JOB_ENABLE_PERSISTENCE` | Deprecated and ignored | - | No |

With a database configured, `app.Background.Jobs` stores its jobs in it
(`jobs.SQLQueue`, table `tjo_jobs`), so queued jobs survive a restart and
workflows can sleep. `New` creates the tables. Without a database the queue is
in memory, and enqueueing a job registered with `RegisterWorkflow` is an error.

### Example

```env
JOB_WORKERS=10
```

---

## CORS Settings

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `CORS_ALLOWED_ORIGINS` | Comma-separated list of allowed origins | - (block all) | No |

### Example

```env
# Allow specific origins
CORS_ALLOWED_ORIGINS=https://app.example.com,https://admin.example.com

# Development: allow localhost
CORS_ALLOWED_ORIGINS=http://localhost:3000,http://localhost:5173
```

**Security Note:** Leaving `CORS_ALLOWED_ORIGINS` empty blocks all cross-origin requests. This is the safest default.

**Where this is read:** `tjo.New` reads it into `app.HTTP.Security.AllowedOrigins`,
and `CrossOriginProtection` trusts the same origins. Nothing has to be installed
for it to take effect.

## Security Headers

`tjo.New` mounts the security headers (CSP, HSTS over TLS, `X-Frame-Options`,
`nosniff`, `Referrer-Policy`, `Permissions-Policy`) on every application, and
CORS when `CORS_ALLOWED_ORIGINS` names at least one origin. The policy is
`security.ProductionSecurityConfig()`, or `security.DevelopmentSecurityConfig()`
when `DEBUG=true`, with the origins above.

The framework answers CORS only for the origins in that list. A request from
any other origin passes through untouched, so its `OPTIONS` preflight reaches
`api.CORS` or an application's own CORS middleware further in. An API group can
therefore allow more origins than the application as a whole.

Adjust it after `New`, before the server starts. It is read at the first
request:

```go
app.HTTP.Security.ContentSecurityPolicy = "default-src 'self'; img-src 'self' https://cdn.example.com"
```

`app.HTTP.Security.AllowedOrigins` is the one list of trusted origins. CORS
answers from it and `CrossOriginProtection` trusts it, so an origin added there
in code is allowed to preflight and to send the request that follows.

Turning it off is a call, so it cannot happen by leaving a line out:

```go
app.HTTP.DisableSecurityMiddleware()
```

Request bodies are capped at `app.HTTP.Security.MaxRequestBytes`, 32 MiB by
default, which is the largest body the framework itself accepts (an admin panel
upload). Zero turns the cap off. A cap can be tightened further in but not
widened, so lower it for the routes that should take less:

```go
r.With(security.RequestSizeMiddleware(1 << 20)).Post("/webhook", h.Webhook)
```

The 30 second handler timeout in `security.SecureMiddleware` is not part of the
default. `http.TimeoutHandler` cannot flush or hijack, so on the root router it
would break Server-Sent Events and WebSockets. The server's `ReadTimeout`
already bounds how long a client may take to send a request. Mount
`security.TimeoutMiddleware` on the routes that should also be bounded in how
long they take to answer.

---

## OpenTelemetry Settings

Tracing is done by the otel module: pass `otel.NewModule()` to `app.New`.
`OTEL_ENABLED=true` without it stops `New` with an error.

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `OTEL_ENABLED` | Enable OpenTelemetry tracing | `false` | No |
| `OTEL_SERVICE_NAME` | Service name in traces | - | If OTEL enabled |
| `OTEL_SERVICE_VERSION` | Service version | - | No |
| `OTEL_ENVIRONMENT` | Deployment environment | - | No |
| `OTEL_EXPORTER` | Exporter: `otlp`, `none` | `otlp` | No |
| `OTEL_ENDPOINT` | Collector endpoint | - | If OTEL enabled |
| `OTEL_INSECURE` | Disable TLS for exporter | `false` | No |
| `OTEL_SAMPLER` | Sampling strategy: `always`, `never`, `ratio`, `parent` | `always` | No |
| `OTEL_SAMPLE_RATIO` | Sample ratio (0.0-1.0) | `1.0` | No |
| `OTEL_ENABLE_METRICS` | Export metrics over OTLP, with or without tracing (`OTEL_METRICS_ENABLED` is accepted too) | `false` | No |

### Development Example (Jaeger)

```env
OTEL_ENABLED=true
OTEL_SERVICE_NAME=myapp
OTEL_SERVICE_VERSION=1.0.0
OTEL_ENDPOINT=localhost:4317
OTEL_INSECURE=true
OTEL_SAMPLER=always
```

### Production Example

```env
OTEL_ENABLED=true
OTEL_SERVICE_NAME=myapp
OTEL_SERVICE_VERSION=1.2.3
OTEL_ENVIRONMENT=production
OTEL_ENDPOINT=otel-collector.internal:4317
OTEL_INSECURE=false
OTEL_SAMPLER=ratio
OTEL_SAMPLE_RATIO=0.1
```

See [OpenTelemetry Guide](opentelemetry.md) for detailed setup instructions.

---

## SMS Settings

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `SMS_PROVIDER` | SMS provider name | - | If sending SMS |

### Vonage (Nexmo)

| Variable | Description |
|----------|-------------|
| `VONAGE_API_KEY` | Vonage API key |
| `VONAGE_API_SECRET` | Vonage API secret |
| `VONAGE_FROM_NUMBER` | Sender phone number |

### Twilio

| Variable | Description |
|----------|-------------|
| `TWILIO_ACCOUNT_SID` | Twilio account SID |
| `TWILIO_API_KEY` | Twilio API key |
| `TWILIO_API_SECRET` | Twilio API secret |
| `TWILIO_FROM_NUMBER` | Sender phone number |

---

## Complete Example

Here's a complete `.env` file for a production deployment:

```env
# Application
APP_NAME=MyApp
APP_URL=https://myapp.com
DEBUG=false
KEY=a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6
RENDERER=go

# Server
PORT=4000
SERVER_NAME=myapp.com
SECURE=true

# Database (PostgreSQL)
DATABASE_TYPE=postgres
DATABASE_HOST=db.internal
DATABASE_PORT=5432
DATABASE_USER=myapp
DATABASE_PASS=supersecret
DATABASE_NAME=myapp_production
DATABASE_SSL_MODE=require

# Redis (for cache and sessions)
REDIS_HOST=redis.internal
REDIS_PORT=6379
REDIS_PASSWORD=redispassword
REDIS_PREFIX=myapp
CACHE=redis
SESSION_TYPE=redis

# Cookies
COOKIE_NAME=myapp_session
COOKIE_LIFETIME=10080
COOKIE_PERSIST=true
COOKIE_SECURE=true
COOKIE_DOMAIN=.myapp.com

# Email
SMTP_HOST=smtp.sendgrid.net
SMTP_PORT=587
SMTP_USERNAME=apikey
SMTP_PASSWORD=SG.xxxxx
SMTP_ENCRYPTION=tls
MAIL_FROM_ADDRESS=noreply@myapp.com
MAIL_FROM_NAME=MyApp

# File Storage (S3)
S3_KEY=AKIAIOSFODNN7EXAMPLE
S3_SECRET=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY
S3_REGION=us-east-1
S3_BUCKET=myapp-uploads

# Logging
LOG_LEVEL=info
LOG_FORMAT=json

# Background Jobs
JOB_WORKERS=10

# CORS
CORS_ALLOWED_ORIGINS=https://app.myapp.com

# OpenTelemetry
OTEL_ENABLED=true
OTEL_SERVICE_NAME=myapp
OTEL_SERVICE_VERSION=1.0.0
OTEL_ENVIRONMENT=production
OTEL_ENDPOINT=otel-collector.internal:4317
OTEL_SAMPLER=ratio
OTEL_SAMPLE_RATIO=0.1
```

---

## Environment-Specific Configuration

`tjo.New(rootPath)` loads only `<rootPath>/.env` when it exists (and skips
reading `.env` altogether when `tjo.WithEnv` is given). It does **not** automatically
load `.env.local`, `.env.test`, or `.env.production`.

`.env` is optional. When it is missing, the process environment is the whole
configuration, which is what systemd units, containers, and CI provide. `New`
reads `.env` if it is there and creates nothing. To switch configuration by
environment, set variables in the process environment, pass `tjo.WithEnv`, or
load your own file before calling `New`.

## Running From the Binary

Views and migrations can be compiled into the binary. Pass them to `New` as
options; each file system is rooted at the directory itself:

```go
//go:embed views all:migrations
var files embed.FS

views, _ := fs.Sub(files, "views")
migrations, _ := fs.Sub(files, "migrations")
app, err := tjo.New(rootPath, tjo.WithViews(views), tjo.WithMigrations(migrations))
```

Without them, `New` reads `RootPath/views` and `RootPath/migrations` from disk.
The skeleton embeds both, so a deploy is the binary, its environment and
`public/`; `tjo deploy` stops copying a directory once a `//go:embed` directive
in the project names it. `all:` keeps a `.gitkeep`, without which an empty
`migrations/` cannot be embedded.

### Seeing a migration before it runs

`tjo migrate status` prints the database's version, says when it is dirty (a
migration failed part way and needs force), and lists every migration file as
applied or pending.

`--dry-run` on `up`, `down` and `reset`, with or without a number of steps,
prints the migrations that run would apply, in order, each under a
`-- <file>` line with its SQL, and changes nothing: it reads
`schema_migrations` with one plain `SELECT`, without the migration lock, and a
database that has none yet is left without one. Its exit code is the answer,
for a pipeline that stops for approval:

| Exit | Meaning |
|---|---|
| 0 | nothing would run |
| 3 | migrations would run: they are printed |
| 4 | the database is dirty: nothing is planned until it is fixed |
| 1 | the state could not be read |

```bash
tjo migrate up --dry-run > plan.sql; status=$?
[ "$status" -eq 3 ] && echo "approve plan.sql, then run tjo migrate up"
```

`tjo mcp`'s `tjo_run_migrations` and `tjo_rollback` take `dry_run: true` for
the same plan, and `tjo_migrate_status` gives the status, so an agent can ask
before it migrates.

### Migrating on the server

`tjo migrate` is the development command: it reads `RootPath/migrations` from
disk, and a deploy of an application that embeds its migrations does not ship
that directory. On the server the binary migrates itself, through
`(*tjo.Tjo).Migrate`:

```go
func main() {
	app := initApplication() // calls app.App.New

	// Ctrl-C or SIGTERM (a deploy that is aborted or times out) stops it
	// between two migrations rather than in the middle of the sequence.
	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := app.App.Migrate(ctx); err != nil {
			log.Fatalf("migrate: %v", err)
		}
		return
	}

	if err := app.App.ListenAndServe(); err != nil {
		log.Fatalf("Server error: %v", err)
	}
}
```

`Migrate` applies what the configured database has not run yet, from
`Tjo.Migrations`. Nothing pending is not an error, and neither is a
`migrations/` that holds no migration yet, so the step can run on every deploy.
With no database configured it returns an error.

`tjo deploy` does not run this step, because it cannot tell a binary that
understands `migrate` from one that ignores its arguments and starts serving.
Run it from the new release directory, where `.env` and the `data` link are,
after the copy and before the release is activated:

```bash
cd /opt/myapp/releases/<release> && ./myapp migrate
```

A failed health check rolls the binary back and leaves the schema where the new
release put it. Write each migration so that the previous release still runs
against it: add a column in one release, and drop the one it replaces in the
next.

---

## Validation

Tjo validates configuration at startup. Invalid configuration will prevent the application from starting:

```
configuration errors: invalid DATABASE_TYPE: mongodb; OTEL_SERVICE_NAME is required when OTEL_ENABLED=true
```

Malformed values fail the same way. A default applies to a variable that is
*unset*, never to one that is set to something invalid:

```
configuration errors: PORT="80O0" is not a valid integer
```

### Validation Rules

- `PORT`: Must be 1-65535
- `DATABASE_TYPE`: Must be `postgres`, `postgresql`, `pgx`, `mysql`, `mariadb`, `sqlite`, or `sqlite3`
- `SESSION_TYPE`: Must be `cookie`, `redis`, or `database`
- `LOG_LEVEL`: Must be `trace`, `debug`, `info`, `warn`, `error`, or `fatal`
- `LOG_FORMAT`: Must be `json` or `text`
- `JOB_WORKERS`: Must be at least 1
- `KEY`: 16, 24 or 32 characters. `tjo.New` also refuses an empty one unless
  `DEBUG=true`; the CLI does not, so `tjo make key` works in a project without one
- `OTEL_EXPORTER`: Must be `otlp` or `none`
- `OTEL_SAMPLER`: Must be `always`, `never`, `ratio`, or `parent`
- `OTEL_SAMPLE_RATIO`: Must be between 0.0 and 1.0

---

## Programmatic Access

Access configuration in your application:

```go
// Load configuration
cfg, err := config.Load()
if err != nil {
    log.Fatal(err)
}

// Access values
fmt.Println(cfg.App.Name)
fmt.Println(cfg.Server.Port)
fmt.Println(cfg.Database.Type)

// Check if features are enabled
if cfg.Database.IsEnabled() {
    // Connect to database
}

if cfg.OTel.IsEnabled() {
    // Setup tracing
}

if cfg.Storage.IsS3Enabled() {
    // Setup S3 client
}
```

