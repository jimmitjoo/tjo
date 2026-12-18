# Inventory and order states

Two opt-in packages for checkout:

- `inventory` reserves stock so that concurrent checkouts never sell more
  than there is, on PostgreSQL, MySQL/MariaDB and SQLite.
- `statemachine` moves an order through allowed states (pending, paid,
  fulfilled, refunded, cancelled), with guards, hooks and a history.

They are building blocks, not a schema for your orders. Your `orders` table
is yours. The packages only ask for an ID and a state column.

## Reserving stock

```go
store := inventory.New(app.Data.DB.Pool, jobs.DialectPostgres)
store.SetClock(app.Clock) // optional: tjotest.Travel then moves expiry
if err := store.Migrate(ctx); err != nil {  // tjo_inventory, tjo_inventory_reservations
	return err
}

store.SetStock(ctx, "shirt-m", 10)
```

At checkout, reserve in the same transaction that writes the order, so they
commit or roll back together:

```go
tx, _ := db.BeginTx(ctx, nil)
defer tx.Rollback()
err := store.ReserveTx(ctx, tx, order.ID, []inventory.Item{
	{SKU: "shirt-m", Quantity: 1},
	{SKU: "mug", Quantity: 2},
}, 15*time.Minute)
var short *inventory.ShortError
if errors.As(err, &short) {
	// short.SKU is sold out: tell the customer which item.
}
```

A reservation is all or nothing: one short item reserves nothing. Reserving
the same items for the same reference again is a no-op, so a double click
or a retry holds stock once.

**How it cannot oversell.** Each item is one conditional update,
`UPDATE tjo_inventory SET reserved = reserved + n WHERE sku = ? AND on_hand - reserved >= n`.
The database row lock decides who gets the last item. Nothing is read
first and decided in Go. A `CHECK (reserved >= 0 AND reserved <= on_hand)`
is the backstop. Items are reserved in SKU order, so two carts with the
same items never lock them in opposite orders and deadlock. The tests run
50 concurrent checkouts for 10 items and sell exactly 10 on all four
databases.

## Payment, cancellation and expiry

```go
err := store.CommitTx(ctx, tx, order.ID)  // paid: on hand and reserved both drop
err := store.ReleaseTx(ctx, tx, order.ID) // cancelled: the stock goes back
```

Run the expiry sweep from the scheduler:

```go
app.Schedule.Add("inventory-expiry", "* * * * *", func(ctx context.Context) error {
	_, err := store.ReleaseExpired(ctx)
	return err
}, scheduler.OnOneInstance(), scheduler.WithoutOverlapping())
```

Payment, cancellation and the sweep can race, so the reservation row
decides, not the clock. Each one flips the row from `active` first, and only
the one that flipped it touches stock. In practice:

- **Paid after `expires_at` but before the sweep ran**, for example while
  the scheduler was down: `Commit` succeeds. The stock was still held, so
  nothing is oversold, and a sweep after a restart leaves a committed row
  alone.
- **Paid after the sweep released it:** `Commit` returns
  `inventory.ErrReservationReleased`. The stock went back and may be sold.
  Refund, or reserve again (the same reference may reserve again once it is
  released).
- **A redelivered payment webhook:** a second `Commit` is a no-op.
  `Release` of a sold reservation is `ErrAlreadyCommitted`.

`Reserve`, `Commit` and `Release` (without `Tx`) open their own
transaction and retry it on a deadlock or serialization failure. A rolled-back
attempt left nothing behind, so the retry gives the same result. In your own
transaction, retry the whole transaction the same way.

### Per database

- **PostgreSQL:** the default READ COMMITTED isolation is what this is
  written for. Under SERIALIZABLE, retry on `40001`.
- **MySQL and MariaDB:** reads inside these transactions are locking reads,
  because MariaDB 11 refuses by default to update a row that changed after
  the transaction's first plain read (error 1020).
- **SQLite:** open the database with WAL and a `busy_timeout`, and make
  `ReserveTx` the first write in the transaction, or open transactions with
  `_txlock=immediate`. A transaction that reads first and writes later gets
  `SQLITE_BUSY` at once under contention instead of waiting.

## Order states

```go
type OrderState string

const (
	Pending   OrderState = "pending"
	Paid      OrderState = "paid"
	Fulfilled OrderState = "fulfilled"
	Refunded  OrderState = "refunded"
	Cancelled OrderState = "cancelled"
)

orders := statemachine.New(statemachine.Config{Entity: "order", Table: "orders", Dialect: jobs.DialectPostgres},
	map[OrderState][]OrderState{
		Pending:   {Paid, Cancelled},
		Paid:      {Fulfilled, Refunded},
		Fulfilled: {Refunded},
	})
statemachine.MigrateHistory(ctx, db, jobs.DialectPostgres) // tjo_state_history

orders.Guard(Paid, Fulfilled, func(ctx context.Context, tx *sql.Tx, t statemachine.Transition[OrderState]) error {
	return requireShippingAddress(ctx, tx, t.ID)
})
orders.OnTransition(func(ctx context.Context, tx *sql.Tx, t statemachine.Transition[OrderState]) error {
	return tjoevents.DispatchTx(ctx, tx, app.Events, OrderMoved{ID: t.ID, From: string(t.From), To: string(t.To)})
})
```

A payment webhook then does all of it in one transaction:

```go
tx, _ := db.BeginTx(ctx, nil)
defer tx.Rollback()
if err := orders.Transition(ctx, tx, orderID, Pending, Paid); err != nil {
	return err // statemachine.ErrIllegal, statemachine.ErrStale, or a guard's error
}
if err := store.CommitTx(ctx, tx, orderID); err != nil {
	return err
}
return tx.Commit()
```

- **Not allowed:** `Transition` returns `statemachine.ErrIllegal` and
  writes nothing.
- **Concurrent transitions:** the write is
  `UPDATE orders SET state = to WHERE id = ? AND state = from`, so two
  deliveries of the same webhook cannot both move the order. The second
  gets `statemachine.ErrStale`, which a webhook handler can treat as already
  done.
- **History:** each transition is recorded in `tjo_state_history`
  (entity, ID, from, to, Unix milliseconds) in the same transaction.
- **Self-transitions** (`Paid: {Paid}`) are refused when the machine is
  built: such an update changes nothing, and MySQL reports it as no row
  matched.
