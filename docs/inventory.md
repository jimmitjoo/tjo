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

`SetStock` sets the count on hand, which `OnHand` returns. `Available` is on
hand minus what reservations hold: show it to customers, and `OnHand` in a
form that edits stock, or saving that form unchanged gives away the held
items.

At checkout, reserve in the same transaction that writes the order, so they
commit or roll back together:

```go
// READ COMMITTED: required on MySQL and MariaDB (see Per database), and
// PostgreSQL's default anyway.
tx, _ := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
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

A reservation is all or nothing. On a `*ShortError`, or any other error, roll
the transaction back: the items before the short one were reserved in it.

Each call states the whole cart for that reference:
- Calling again with the same items is a no-op, so a double click or a
  retry holds stock once.
- A changed quantity reserves or gives back the difference.
- An item left out is given back.
- Every held item's expiry is renewed together. A customer back at checkout
  with one more item does not leave the first ones to expire while the order
  is paid for.

**How it cannot oversell.** Each item is one conditional update,
`UPDATE tjo_inventory SET reserved = reserved + n WHERE sku = ? AND on_hand - reserved >= n`.
The database row lock decides who gets the last item. A
`CHECK (reserved >= 0 AND reserved <= on_hand)` is the backstop. Every path
locks the reference's reservation rows first, in (reference, SKU) order, and
stock rows after them in SKU order. A consistent order keeps lock cycles
rare. The ones a database still breaks are retried (see below). The tests run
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
- **Paid after the sweep released it,** or after part of the cart was
  released: `Commit` returns `inventory.ErrReservationReleased` and commits
  nothing. The stock went back and may be sold. Refund, or reserve again
  (the same reference may reserve again once it is released).
- **A redelivered payment webhook:** a second `Commit` is a no-op.
  `Release` of a sold reservation is `ErrAlreadyCommitted`.

`Reserve`, `Commit` and `Release` (without `Tx`) open their own
transaction and retry it on a deadlock, a serialization failure or
`inventory.ErrConflict` (the same reference reserved twice at once). A
rolled-back attempt left nothing behind, so the retry gives the same
result. In your own transaction, retry the whole transaction on the same
errors.

### Per database

- **PostgreSQL:** the default READ COMMITTED isolation is what this is
  written for. Under SERIALIZABLE, retry on `40001`.
- **MySQL and MariaDB:** the package's own transactions run at READ
  COMMITTED. Under the default REPEATABLE READ, locking a reference that has
  no rows yet takes a gap lock, and concurrent checkouts inserting into the
  same gap deadlock in a cycle no retry escapes. MariaDB 11 also refuses
  updates to rows changed since the transaction's snapshot (error 1020).
  Open your own transaction for `ReserveTx` the same way:
  `db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})`.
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
tx, _ := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
defer tx.Rollback()
if err := orders.Transition(ctx, tx, orderID, Pending, Paid); err != nil {
	return err // statemachine.ErrIllegal, ErrStale, ErrConflict, ErrNotUnique, or a guard's error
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
  gets `statemachine.ErrStale` (which a webhook handler can treat as already
  done), or `statemachine.ErrConflict` (wrapping the driver error) when the
  transaction read before writing and the database aborted the write
  (MariaDB 11 `Error 1020` under `REPEATABLE READ`, SQLite `SQLITE_BUSY` on
  a deferred transaction, or a deadlock/serialization failure). On
  `ErrConflict`, roll the transaction back, re-read the row, and retry
  (unlike `ErrStale`, another column or row may have caused the conflict).
  For transactions that read before calling `Transition`, use
  `sql.LevelReadCommitted` on MySQL/MariaDB and `_txlock=immediate` on
  SQLite.
- **History:** each transition is recorded in `tjo_state_history`
  (entity, ID, from, to, Unix milliseconds) in the same transaction.
  - The ID is recorded as the row stores it, and the hooks get it the same
    way. That can differ from the ID you passed: a case variant on MySQL's
    and MariaDB's case-insensitive collations, a trailing space under
    MariaDB's `PAD SPACE`, or `"05"` for the integer key `5`.
  - Guards run before anything is read, so they see the ID as passed.
- **One row:** an ID that matches more than one row (a `Config.ID` that is
  not a unique column) is refused with `statemachine.ErrNotUnique`. Roll the
  transaction back: on PostgreSQL and SQLite the rows have already moved
  inside it.
- **Self-transitions** (`Paid: {Paid}`) are refused when the machine is
  built: such an update changes nothing, and MySQL reports it as no row
  matched.
