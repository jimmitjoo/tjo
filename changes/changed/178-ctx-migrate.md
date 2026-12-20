- **Breaking: `OpenDB` and every `Migrate*` take a context first (part of #178)**: `(*tjo.Tjo).OpenDB(ctx, dbType, dsn)`, `Migrate(ctx)`, `MigrateUp(ctx, dsn)`, `MigrateDownAll(ctx, dsn)`, `MigrateForce(ctx, dsn)` and `MigrateSteps(ctx, steps, dsn)` (formerly `Steps(steps, dsn)`), and `core.MigrateUp`, `MigrateDownAll`, `MigrateSteps` and `MigrateForce`, with `ctx` first. No variant without a context remains.
  - A context that is already done runs nothing and returns its error. `Migrate` opens no connection and creates no SQLite lock file.
  - One that ends while migrations run stops them before the next migration and returns its error, with the version reached. golang-migrate returns nil when stopped, which would have reported a partial migration as success. The migration that is running finishes, since golang-migrate's drivers take no context.
  - Waiting for another process's SQLite migrate lock ends with the context, where it blocked until the lock was free.
  - `OpenDB` pings with `PingContext(ctx)` and closes the pool when the ping fails, where it leaked it.
  - `tjo migrate` and the generated `main.go` migrate step stop on Ctrl-C or SIGTERM, between migrations.

  **Upgrading:**
  - `tjo upgrade` rewrites calls on a `*tjo.Tjo` mechanically: it inserts `context.TODO()`, renames `Steps` to `MigrateSteps`, and adds the `context` import. Replace `context.TODO()` with the context the caller has.
  - In `main.go`'s migrate step, use `signal.NotifyContext`:

    ```go
    ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
    defer stop()
    if err := app.App.Migrate(ctx); err != nil {
    	log.Fatalf("migrate: %v", err)
    }
    ```
  - Calls to `core.MigrateUp(rootPath, dsn)` and the other `core.Migrate*` functions become `core.MigrateUp(ctx, rootPath, dsn)`, and so on; `tjo upgrade` does not rewrite these.
