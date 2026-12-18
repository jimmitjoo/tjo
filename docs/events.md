# Events

One part of the application says that something happened; others react,
without the first calling each of them.

```go
// events/order_paid.go (tjo make event OrderPaid)
type OrderPaid struct {
	OrderID string `json:"order_id"`
}
```

```go
import tjoevents "github.com/jimmitjoo/tjo/events"

// At start, for instance in bootstrap.go:
tjoevents.Listen(app.Events, listeners.OnOrderPaid)                   // in the request
tjoevents.ListenQueued(app.Events, "send-receipt", listeners.Receipt)  // as a job

// Where it happens:
err := tjoevents.Dispatch(ctx, app.Events, events.OrderPaid{OrderID: id})
```

`app.Events` is a `*events.Dispatcher` that tjo creates with the job manager.
It is an ordinary value: there is no global, and a test can make its own with
`events.New(nil)`.

## Synchronous listeners

They run in the dispatching goroutine, in the order they were added. Every
listener runs even when an earlier one fails, and `Dispatch` returns all their
errors joined. A panic in a listener is returned as that listener's error.

## Queued listeners

`ListenQueued` registers a job handler under `events.<name>`, and `Dispatch`
enqueues one job per queued listener with the event JSON-encoded, so the
event's fields must be exported. The job queue retries a failing listener.
`name` identifies the listener across deploys: rename it and jobs already
queued under the old name have nothing to run them.

## Inside a transaction

```go
tx, _ := db.BeginTx(ctx, nil)
// ... write the order ...
err := tjoevents.DispatchTx(ctx, tx, app.Events, events.OrderPaid{OrderID: id})
tx.Commit()
```

Queued listeners are enqueued in `tx` (see `JobManager.EnqueueTx`), so they run
after it commits and never if it rolls back: a receipt is never sent for an
order that was not saved. Synchronous listeners run immediately, inside the
transaction's lifetime; a listener that must not act on uncommitted data
should be queued.

`tjo make listener OrderPaid` writes `listeners/order_paid.go` with
`OnOrderPaid(ctx, events.OrderPaid) error` and the lines that register it.
