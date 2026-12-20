# Scheduling

Recurring tasks are defined in Go on `app.Schedule` (package `scheduler`).
On a single instance they run on a standard cron schedule; across multiple
application instances they coordinate through `cache.Locker` (Redis or the SQL
cache driver, `CACHE=database`) so nightly jobs do not run once per server.

## Defining tasks

Register tasks after `tjo.New(...)` and before `app.ListenAndServe()`.
`ListenAndServe` starts `app.Schedule`, and `Shutdown` stops it before draining
jobs and closing the database or Redis pool.

```go
if err := app.Schedule.Add("prune-sessions", "0 * * * *", func(ctx context.Context) error {
    return pruneExpiredSessions(ctx, app.Data.DB.Pool)
}, scheduler.OnOneInstance(), scheduler.WithoutOverlapping()); err != nil {
    return err
}
```

Standard 5-field cron expressions (`0 2 * * *`, `*/15 * * * *`) and descriptors
(`@hourly`, `@daily`, `@every 5m`) are accepted. All schedules are evaluated in
**UTC** (unlike the legacy local-time `app.Background.Scheduler`), so instances
in different server timezones compute identical tick slots. `@every` intervals
are aligned to UTC epoch multiples (for example `@every 5m` fires at `:00`,
`:05`, `:10`), so instances booted at different times agree on the same slot.
An expression with a `CRON_TZ=` or `TZ=` prefix for another zone is refused:
in a zone with summer time, a tick in the hour the clocks go back would fire
twice. Write the time in UTC instead (`CRON_TZ=UTC` is accepted).
Pass `scheduler.WithSeconds()` when constructing a standalone `scheduler.New(...)`
to enable 6-field second-precision expressions.

Tasks receive a `context.Context` and should honor cancellation: `Stop` cancels
it during shutdown so tasks wind down promptly before the database pool closes,
and `WithoutOverlapping()` cancels it with `cache.ErrLockNotHeld` if the
overlap lock is lost.

Errors returned by the task function, as well as recovered panics, are logged
via `log/slog` and recorded on the task's status without stopping future ticks.

## Running on one instance

`scheduler.OnOneInstance()` acquires a tick-slot lock keyed by
`(taskName, scheduledUnixSecond)` in `cache.Locker`:

- Only one instance wins each scheduled tick.
- The slot lock is extended while the task runs and is not released when the
  task finishes; it expires after the slot TTL (5 minutes by default,
  configurable via `scheduler.WithSlotTTL`). The task's start timestamp is also
  persisted before `fn` runs so a peer restarting while the task is still in
  flight does not treat the active slot as missed.
- **Fail closed:** `Add` and `Dispatch` return `scheduler.ErrNoLocker` if
  `OnOneInstance()` is requested without a `cache.Locker` configured
  (`CACHE=redis` or `CACHE=database`). A multi-instance deployment will never
  silently fall back to running a singleton task on every server.

## Preventing overlap

`scheduler.WithoutOverlapping()` skips a new tick while an earlier run of the
same task is still executing:

- Enforced in-process and, when a `cache.Locker` is configured, across
  instances via a distributed overlap lock.
- While the task runs, the scheduler extends the overlap lock automatically
  before its TTL (5 minutes by default; override per scheduler with
  `scheduler.WithOverlapTTL` or per task with `scheduler.WithTaskOverlapTTL`).
- If the overlap lock is lost or cannot be extended before the safety margin
  prior to expiry, the task's `ctx` is cancelled with `cache.ErrLockNotHeld`
  so the task stops before another instance can acquire the lock. Tasks using
  `WithoutOverlapping()` must honor `ctx`.
- The overlap lock is released as soon as the task returns, including after a
  panic. If a process crashes outright, the lock expires after its TTL.

## Dispatching onto the job queue

Use `Dispatch` to enqueue a durable job on `app.Background.Jobs` instead of
running work inline inside the scheduler:

```go
if err := app.Schedule.Dispatch("nightly-billing", "0 2 * * *", func() *jobs.Job {
    return jobs.NewJob("billing.nightly", "default", nil)
}, scheduler.OnOneInstance()); err != nil {
    return err
}
```

Combined with `OnOneInstance()`, exactly one job is enqueued per tick and
executed by the worker pool with full retries, lease fencing and ops visibility.
`Dispatch` returns `scheduler.ErrNoEnqueuer` if no job enqueuer is configured.

## The older cron methods run on every instance

Two older methods schedule with a cron inside the process, with no lock:

- `app.Background.ScheduleCron(name, expr, fn)` calls `fn` on every instance,
  in the server's local time. It is deprecated (#498): use `app.Schedule.Add`,
  which takes the same five-field expression in UTC, with `OnOneInstance()`
  to run each tick once.
- `app.Background.Jobs.ScheduleCron(expr, jobType, queue, payload)` enqueues a
  job on every instance and tick. With a queue the instances share, three
  instances run a nightly job three times. It is deprecated (#363).

For work that must happen once per tick, use `app.Schedule` with
`OnOneInstance()`, as in `Dispatch` above. It needs a shared cache
(`CACHE=database` or `CACHE=redis`), and without one `Dispatch` returns
`scheduler.ErrNoLocker` rather than schedule a job that would run on every
instance, so check the error. A `Jobs.ScheduleCron` expression has six fields,
seconds first, and `app.Schedule` takes five, so drop the seconds:

```go
// Before: every instance enqueues one, at local midnight.
app.Background.Jobs.ScheduleCron("0 0 0 * * *", "cleanup", "maintenance", payload)

// After: one job per tick across instances, at midnight UTC.
if err := app.Schedule.Dispatch("cleanup", "0 0 * * *", func() *jobs.Job {
    return jobs.NewJob("cleanup", "maintenance", payload)
}, scheduler.OnOneInstance()); err != nil {
    return err
}
```

## Missed runs after downtime

When a shared cache store is configured (`CACHE=database` or `CACHE=redis`),
each completed run persists its timestamp. At startup, the scheduler uses the
**process start time** as the exact boundary:

- `scheduler.MissedSkip` (default): skip any ticks that fell while the process
  was down and wait for the next tick strictly after startup.
- `scheduler.MissedRunOnce`: if one or more ticks fell between the last
  persisted run and process start time, run the task **once** at startup using
  the most recent missed tick as its `OnOneInstance()` slot, then resume normal
  ticks after startup.

```go
app.Schedule.Add("daily-digest", "0 7 * * *", sendDigest,
    scheduler.OnOneInstance(),
    scheduler.OnMissedRun(scheduler.MissedRunOnce),
)
```

- A brand-new deployment with no previous run never triggers a catch-up run.
- Two instances restarting together after downtime compute the same missed slot,
  so `OnOneInstance()` still runs the catch-up only once.

## Ops dashboard

`app.Background.CronStatus()` includes every task registered on `app.Schedule`
(alongside legacy `ScheduleCron` jobs) with its cron `Schedule`, `LastRun`,
`NextRun`, `Duration`, `Runs`, `Failures` and `LastError`. When backed by a
shared cache store, cluster-wide run history is merged so any instance serving
`/admin/ops` shows the latest run even when another instance executed it.

```go
panel.AddPage(ops.Page(ops.Config{
    Cron: ops.CronFunc(func() []ops.CronRun {
        runs := app.Background.CronStatus()
        out := make([]ops.CronRun, 0, len(runs))
        for _, r := range runs {
            out = append(out, ops.CronRun(r))
        }
        return out
    }),
}))
```
