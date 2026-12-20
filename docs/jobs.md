# Background Jobs, Batches, and Workflows

With a configured database, Tjo wires a database-backed job queue
(`jobs.SQLQueue`) on `app.Background.Jobs`, job batches on
`app.Background.Batches`, and durable checkpointed workflows via
`jobs.Workflows`. There is no separate broker to run, and jobs can be enqueued
atomically inside your application's SQL transactions.

## Registering handlers and enqueuing jobs

Register a handler by job type and enqueue work with `jobs.NewJob`:

```go
package jobsguide

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/jobs"
)

func registerExportJob(app *tjo.Tjo) {
	app.Background.Jobs.RegisterHandlerFunc("reports.export", func(ctx context.Context, j *jobs.Job) error {
		reportID, _ := j.Payload["report_id"].(string)
		if reportID == "" {
			return fmt.Errorf("missing report_id")
		}
		return nil
	})
}
```

## Transactional enqueue (outbox) and unique jobs

Use `EnqueueTx(ctx, tx, job)` to insert a job into `tjo_jobs` inside the same
SQL transaction as your business write: if the transaction rolls back, the job
never runs; if it commits, workers see the job atomically with the committed
row.

Attach `WithUniqueKey(key)` to guarantee at most one active (`pending` or
`running`) job per `(queue, unique_key)`. Duplicate enqueues succeed without
aborting your transaction and set `job.Deduplicated = true`.

```go
func createOrderAndQueueReceipt(ctx context.Context, db *sql.DB, app *tjo.Tjo, orderID string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	job := jobs.NewJob("orders.receipt", "default", map[string]any{
		"order_id": orderID,
	}).WithUniqueKey("receipt:" + orderID)

	if err := app.Background.Jobs.EnqueueTx(ctx, tx, job); err != nil {
		return err
	}
	return tx.Commit()
}
```

## Job batches

`jobs.Batches` tracks groups of jobs in `tjo_job_batches` with atomic progress
counters and durable completion callbacks (`ThenJob`, `CatchJob`, `FinallyJob`)
or in-process callbacks (`Then`, `Catch`, `Finally`). Dispatch a batch inside a
transaction with `DispatchTx`:

```go
func dispatchImportBatch(ctx context.Context, tx *sql.Tx, batches *jobs.Batches, ids []string) (*jobs.Batch, error) {
	builder := batches.New("catalog-import")
	for _, id := range ids {
		builder.Add(jobs.NewJob("catalog.sync", "default", map[string]any{"id": id}))
	}
	builder.FinallyJob(jobs.NewJob("catalog.notify", "default", map[string]any{"done": true}))
	return builder.DispatchTx(ctx, tx)
}
```

> [!IMPORTANT]
> During a rolling deploy from pre-v0.19 workers, drain older workers before
> dispatching job batches so every worker settles `tjo_job_batches` counters.

## Durable checkpointed workflows

`jobs.Workflows` stores per-step JSON checkpoints in the same database as the
queue. When a job retries after a crash or transient failure, completed steps
replay their stored result without executing side effects a second time:

```go
func runProvisionWorkflow(ctx context.Context, workflows *jobs.Workflows, job *jobs.Job) error {
	wf := workflows.For(job)

	accountID, err := jobs.Step(ctx, wf, "create-account", func(ctx context.Context) (string, error) {
		return "acct_123", nil
	})
	if err != nil {
		return err
	}

	_, err = jobs.Step(ctx, wf, "seed-defaults", func(ctx context.Context) (bool, error) {
		_ = accountID
		return true, nil
	})
	return err
}
```

See also [Events](events.md) (`ListenQueued` and `DispatchTx`),
[Scheduling](scheduling.md), and [Admin and ops](admin.md) (queue and batch
panels in the ops dashboard).
