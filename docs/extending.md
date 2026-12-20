# Extending Tjo

Tjo is designed for extensibility through Go interfaces. This guide shows how to create custom implementations for each extension point.

## Extension Points Overview

| Interface | Package | Purpose |
|-----------|---------|---------|
| `Cache` | `cache` | Custom caching backends |
| `FS` | `filesystems` | Custom file storage |
| `SMSProvider` | `sms` | Custom SMS providers |
| `JobHandler` | `jobs` | Custom background job handlers |
| `Seeder` | `database` | Custom database seeders |
| `RateLimiter` | `api` | Custom rate limiting strategies |

---

## Custom Cache Implementation

Implement the `cache.Cache` interface to add a new caching backend.

```go
package mycache

import (
    "context"

    "github.com/jimmitjoo/tjo/cache"
)

type MyCache struct {
    // Your cache connection
}

func (c *MyCache) Has(ctx context.Context, key string) (bool, error) {
    // Return true if key exists
}

func (c *MyCache) Get(ctx context.Context, key string) (any, error) {
    // Return cached value, or cache.ErrNotFound when absent or expired
}

func (c *MyCache) Set(ctx context.Context, key string, value any, ttl ...int) error {
    // Store value with optional TTL in seconds
}

func (c *MyCache) Forget(ctx context.Context, key string) error {
    // Delete a single key
}

func (c *MyCache) EmptyByMatch(ctx context.Context, pattern string) error {
    // Delete keys matching pattern
}

func (c *MyCache) Flush(ctx context.Context) error {
    // Clear entire cache
}
```

**Usage:**
```go
app := &tjo.Tjo{}
if err := app.New(rootPath); err != nil {
    return err
}
app.Data.Cache = &mycache.MyCache{}
```

---

## Custom Filesystem

Implement the `filesystems.FS` interface for custom file storage.

```go
package mystorage

import (
    "context"

    "github.com/jimmitjoo/tjo/filesystems"
)

type MyStorage struct {
    // Your storage connection
}

func (s *MyStorage) Put(ctx context.Context, fileName, folder string) error {
    // Upload file to storage
}

func (s *MyStorage) Get(ctx context.Context, destination string, items ...string) error {
    // Download files to destination
}

func (s *MyStorage) List(ctx context.Context, prefix string) ([]filesystems.Listing, error) {
    // List files with given prefix
}

func (s *MyStorage) Delete(ctx context.Context, items []string) error {
    // Delete only the requested keys
}
```

**Usage:**
```go
app := &tjo.Tjo{}
if err := app.New(rootPath); err != nil {
    return err
}
app.Data.Files.Register("mystorage", &mystorage.MyStorage{})

// Access later
fs, ok := app.Data.Files.Get("mystorage")
```

---

## Custom SMS Provider

Implement the `sms.SMSProvider` interface for custom SMS providers.

```go
package mysms

type MyProvider struct {
    APIKey string
}

func (p *MyProvider) Send(to string, message string, unicode bool) error {
    // Send SMS via your provider
}
```

**Usage:**
```go
app := &tjo.Tjo{}
if err := app.New(rootPath); err != nil {
    return err
}
app.Background.SMS = &mysms.MyProvider{
    APIKey: os.Getenv("MY_SMS_API_KEY"),
}
```

---

## Custom Job Handler

Implement the `jobs.JobHandler` interface for background job processing.

```go
package myjobs

import (
    "context"
    "github.com/jimmitjoo/tjo/jobs"
)

type EmailHandler struct {
    // Dependencies
}

func (h *EmailHandler) Handle(ctx context.Context, job *jobs.Job) error {
    // Process the job
    email := job.Payload["email"].(string)
    subject := job.Payload["subject"].(string)

    // Send email...
    return nil
}
```

**Usage:**
```go
app := &tjo.Tjo{}
if err := app.New(rootPath); err != nil {
    return err
}
app.Background.Jobs.RegisterHandler("send_email", &myjobs.EmailHandler{})

// Or use a function:
app.Background.Jobs.RegisterHandlerFunc("notify_user", func(ctx context.Context, job *jobs.Job) error {
    // Handle job
    return nil
})
```

**Enqueueing jobs:**
```go
job := jobs.NewJob("send_email", "", map[string]interface{}{
    "email":   "user@example.com",
    "subject": "Welcome!",
})
err := app.Background.Jobs.Enqueue(job)
```

With a database configured the job is a row in it and survives a restart.
Workers start with the server, so register handlers before `ListenAndServe`.
A program that does not call `ListenAndServe` starts them itself, with
`app.Background.Jobs.Start()`.

What a handler can and cannot rely on, with a database:

- **It may run more than once.** A job is delivered at least once. The worker
  holds a claim on the job and extends it while the handler runs; if the
  worker dies, the job is claimed again after five minutes
  (`SQLQueue.LockTimeout`). Do the irreversible part so that doing it twice is
  harmless: key it on `job.ID`, or use a workflow step.
- **Stop when `ctx` is done.** That is how a handler is told its claim is gone
  (`context.Cause(ctx)` is `jobs.ErrLeaseLost`) or that a shutdown has run out
  of time. In both cases another worker runs the job from the start, and
  nothing this handler returns is recorded.
- **A panic is a failed attempt**, recorded with the panic text.
- **The last attempt is final.** A job whose worker dies during its last
  attempt is marked `failed` and is not run again until someone retries it
  from the ops dashboard. With `MaxAttempts = 1` that is every crash.
- **Numbers in the payload are `float64`**, because the payload is stored as
  JSON. Use `job.GetPayloadInt("n")`, not `job.Payload["n"].(int)`, and put
  integers above 2^53 in as strings: they are rounded otherwise.
- **Finished jobs stay in `tjo_jobs`.** Nothing deletes them; do it on your
  own schedule if the table's size matters to you.

**Workflows** need that database, and are registered as workflows so a queue
that cannot park them refuses them at enqueue rather than losing them at the
first `Sleep`:
```go
app.Background.Jobs.RegisterWorkflow("onboard", func(ctx context.Context, job *jobs.Job) error {
    wf := app.Background.Workflows.For(job)
    if err := jobs.Do(ctx, wf, "welcome", sendWelcome); err != nil {
        return err // including *jobs.Parked: return it unchanged
    }
    if err := wf.Sleep(ctx, "wait", 24*time.Hour); err != nil {
        return err
    }
    return jobs.Do(ctx, wf, "follow-up", sendFollowUp)
})
```

---

## Custom Database Seeder

Implement the `database.Seeder` interface for database seeding.

```go
package seeders

import "database/sql"

type UserSeeder struct{}

func (s *UserSeeder) Run(db *sql.DB) error {
    _, err := db.Exec(`
        INSERT INTO users (email, name) VALUES
        ('admin@example.com', 'Admin'),
        ('user@example.com', 'User')
    `)
    return err
}
```

**Usage:**
```go
import "github.com/jimmitjoo/tjo/database"

registry := database.NewSeederRegistry()
registry.Register("users", &seeders.UserSeeder{})

// Run all seeders
registry.RunAll(db)

// Or run specific seeder
registry.Run(db, "users")
```

---

## Custom Rate Limiter

Implement the `api.RateLimiter` interface for custom rate limiting.

```go
package mylimiter

import (
    "time"
    "github.com/jimmitjoo/tjo/api"
)

type RedisLimiter struct {
    // Redis connection
}

func (l *RedisLimiter) Allow(key string) (bool, *api.RateLimitInfo) {
    // Check if request is allowed
    return true, &api.RateLimitInfo{
        Limit:     100,
        Remaining: 99,
        Reset:     time.Now().Add(time.Minute),
    }
}

func (l *RedisLimiter) Reset(key string) {
    // Reset rate limit for key
}
```

**Usage:** give it to `api.New`. It is used instead of the process-local
`TokenBucket` that `RateLimitPerMin` builds, and every request is keyed by
the client's address:
```go
apiHandler := api.New(&api.APIConfig{
    Version:     "v1",
    RateLimiter: &mylimiter.RedisLimiter{},
})
```

`apiHandler.RateLimiter` can also be assigned after `New`. The middleware
reads it on every request. Assign it before the server starts, and set it to
nil to turn limiting off. Before v0.23.0 an assigned limiter was never used.

### A limit shared by every instance

`TokenBucket` and `SlidingWindow` count in the process. Behind a load
balancer with N instances, a client gets N times the limit, and the count
starts again at every deploy. `api.CacheLimiter` counts on a backend that
every instance shares instead: a `cache.RedisCache`, or a `cache.SQLCache`
(SQLite, PostgreSQL, MySQL or MariaDB).

```go
counter := cache.NewSQLCache(db, cache.DialectPostgres, "app:")
if err := counter.Migrate(ctx); err != nil { // creates tjo_cache_counters
    return err
}
limiter, err := api.NewCacheLimiter(counter, api.CacheLimiterConfig{
    Limit:  100,
    Window: time.Minute,
    Clock:  app.Clock,
    // OnError: api.FailOpen, // the default is FailClosed
})
if err != nil {
    return err
}
apiHandler := api.New(&api.APIConfig{Version: "v1", RateLimiter: limiter})
```

**The window.** The window is fixed and aligned to the clock: 100 a minute
is 100 from :00 to :59. Up to twice the limit can get through around the
boundary of two windows. The counter's key is a hash of the client's key,
never the address or API key itself.

**When the backend fails.** `OnError` decides what happens:
- **`FailClosed`, the zero value,** answers 503 `RATE_LIMIT_UNAVAILABLE`
  with `Retry-After: 1`. It is not a 429, because the client did nothing
  wrong. This is the right choice for login, password reset and anything else
  the limit protects.
- **`FailOpen`** lets the request through without a limit.

Either way the error goes to `Log`, which is `slog.Warn` unless you set it.

**The interfaces.**
- `RateLimitMiddleware` asks a limiter that has
  `AllowContext(ctx, key) (bool, *RateLimitInfo, error)` with the request's
  context. A plain `RateLimiter` still works unchanged.
- `Counter` (`Incr` and `ResetCounter`) is the whole backend contract. Any
  atomic counter of your own works as well.

**Migrating the SQL backend.** A database role that may not create tables
still starts. `Migrate` logs the `CREATE TABLE` for `tjo_cache_counters` and
goes on, and only `Incr` fails until someone runs it once.

---

## Built-in Implementations

Tjo includes these implementations out of the box:

| Interface | Implementations |
|-----------|----------------|
| Cache | `RedisCache`, `SQLCache` (`CACHE=database`), `badgercache.Cache` (with `badgercache.NewModule()`) |
| FS | `S3`, `MinIO` (with `s3filesystem.NewModule()`, `miniofilesystem.NewModule()`) |
| SMSProvider | `Vonage`, `Twilio` |
| RateLimiter | `TokenBucket`, `SlidingWindow`, `CacheLimiter` (on a `cache.RedisCache` or `cache.SQLCache`) |

---

## Best Practices

1. **Use interfaces for testing** - Create mock implementations for unit tests
2. **Handle errors gracefully** - Return meaningful errors from your implementations
3. **Follow naming conventions** - Use descriptive names that match the interface purpose
4. **Document your extensions** - Add godoc comments to exported types and methods
