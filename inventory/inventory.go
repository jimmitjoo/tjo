// Package inventory reserves stock without overselling under concurrent
// checkouts, on PostgreSQL, MySQL/MariaDB and SQLite.
//
// A checkout reserves its items for a while; payment commits the reservation
// (the stock is sold), cancellation releases it, and ReleaseExpired, run every
// minute by the scheduler, returns what was never paid for. Every step is a
// conditional update, so the database, not the application, decides who got
// the last item.
//
//	store := inventory.New(db, jobs.DialectPostgres)
//	err := store.ReserveTx(ctx, tx, order.ID, []inventory.Item{{SKU: "shirt-m", Quantity: 1}}, 15*time.Minute)
//	// ... on payment:
//	err = store.Commit(ctx, order.ID) // ErrReservationReleased: refund, the stock went back
//
// See docs/inventory.md.
package inventory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/sqlerr"
	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/jobs"
)

var (
	// ErrInsufficientStock is returned when an item cannot be reserved. The
	// error is a *ShortError naming the item.
	ErrInsufficientStock = errors.New("inventory: insufficient stock")
	// ErrNoReservation is returned for a reference that reserved nothing.
	ErrNoReservation = errors.New("inventory: no reservation")
	// ErrReservationReleased is returned by Commit when the reservation was
	// released (cancelled or expired) before payment arrived: the stock went
	// back, so the order cannot be fulfilled from it. Refund, or reserve again.
	ErrReservationReleased = errors.New("inventory: reservation already released")
	// ErrAlreadyCommitted is returned by Release for a reservation that was
	// sold: releasing it would put sold stock back.
	ErrAlreadyCommitted = errors.New("inventory: reservation already committed")
)

// ShortError names the item that could not be reserved.
type ShortError struct{ SKU string }

func (e *ShortError) Error() string        { return "inventory: insufficient stock of " + e.SKU }
func (e *ShortError) Is(target error) bool { return target == ErrInsufficientStock }

// Item is a quantity of one SKU.
type Item struct {
	SKU      string
	Quantity int64
}

// Store holds stock levels and reservations in tjo_inventory and
// tjo_inventory_reservations.
type Store struct {
	db      *sql.DB
	dialect jobs.Dialect
	now     func() time.Time
}

// New returns a store for db in dialect.
func New(db *sql.DB, dialect jobs.Dialect) *Store {
	return &Store{db: db, dialect: dialect, now: time.Now}
}

// SetClock sets the clock expiry is measured by (the application's clock, so
// tjotest.Travel moves reservations toward expiry). Nil is time.Now, as an
// application's Clock is outside tests, so SetClock(app.Clock) is safe in
// production (#316).
func (s *Store) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	s.now = now
}

// Migrate creates the tables, skipping what exists, so an application whose
// database role may only read and write rows still starts once they are
// there. Expiry is stored as Unix milliseconds, so it compares the same on
// every database whatever its time zone handling.
func (s *Store) Migrate(ctx context.Context) error {
	key, collation := "VARCHAR(191)", ""
	if s.dialect == jobs.DialectMySQL {
		// Exact, so SKUs and references compare as on the other databases:
		// "shirt-M", "shirt-m" and "shirt-M " are different products (#444).
		var err error
		if collation, err = sqlkeys.Collation(ctx, s.db); err != nil {
			return fmt.Errorf("inventory: migrate: %w", err)
		}
		key = sqlkeys.Type(collation, 191)
	}
	expiryIndex := ""
	if s.dialect == jobs.DialectMySQL {
		expiryIndex = ", INDEX tjo_inventory_reservations_expiry (state, expires_at)"
	}
	objects := []struct{ name, ddl string }{
		{"tjo_inventory", `CREATE TABLE tjo_inventory (
			sku ` + key + ` NOT NULL PRIMARY KEY,
			on_hand BIGINT NOT NULL,
			reserved BIGINT NOT NULL DEFAULT 0,
			CONSTRAINT tjo_inventory_bounds CHECK (reserved >= 0 AND reserved <= on_hand))`},
		{"tjo_inventory_reservations", `CREATE TABLE tjo_inventory_reservations (
			reference ` + key + ` NOT NULL,
			sku ` + key + ` NOT NULL,
			quantity BIGINT NOT NULL,
			state VARCHAR(16) NOT NULL,
			expires_at BIGINT NOT NULL,
			PRIMARY KEY (reference, sku)` + expiryIndex + `)`},
	}
	if s.dialect != jobs.DialectMySQL {
		objects = append(objects, struct{ name, ddl string }{"tjo_inventory_reservations_expiry",
			`CREATE INDEX tjo_inventory_reservations_expiry ON tjo_inventory_reservations (state, expires_at)`})
	}
	create := func(q pglock.Querier) error {
		for _, o := range objects {
			// Another instance may be creating it at the same moment: looking
			// and creating are tried again when they lose to its DDL (#508).
			if err := sqlerr.Ensure(ctx, q, o.name, o.ddl, func() (bool, error) { return s.exists(ctx, q, o.name) }); err != nil {
				return fmt.Errorf("inventory: migrate: %w", err)
			}
		}
		return nil
	}
	if s.dialect == jobs.DialectMySQL {
		if err := create(s.db); err != nil {
			return err
		}
		// Tables made before #444 are said how to convert, never converted.
		return sqlkeys.Advise(ctx, s.db, "inventory", collation,
			sqlkeys.Table{Name: "tjo_inventory", Columns: []sqlkeys.Column{{Name: "sku", Size: 191}}},
			sqlkeys.Table{Name: "tjo_inventory_reservations", Columns: []sqlkeys.Column{{Name: "reference", Size: 191}, {Name: "sku", Size: 191}}})
	}
	if s.dialect != jobs.DialectPostgres {
		return create(s.db)
	}
	// Looking again is not enough on PostgreSQL: the loser of the race failed
	// with 42710 and did not find the winner's table (#486). So what is
	// missing is created one instance at a time.
	return pglock.Ensure(ctx, s.db, pglock.InventorySchema, func(q pglock.Querier) bool {
		for _, o := range objects {
			if ok, err := s.exists(ctx, q, o.name); err != nil || !ok {
				return true
			}
		}
		return false
	}, create)
}

// exists reports whether a table or index is in the catalog.
func (s *Store) exists(ctx context.Context, db pglock.Querier, name string) (bool, error) {
	q := `SELECT COUNT(*) FROM sqlite_master WHERE name = ?`
	switch s.dialect {
	case jobs.DialectPostgres:
		q = `SELECT COUNT(*) FROM (SELECT to_regclass($1) AS rel) found WHERE rel IS NOT NULL`
	case jobs.DialectMySQL:
		q = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`
	}
	var n int
	err := db.QueryRowContext(ctx, q, name).Scan(&n)
	return n > 0, err
}

// SetStock sets how many of sku are on hand. It cannot go below what is
// reserved: the table's CHECK refuses it.
func (s *Store) SetStock(ctx context.Context, sku string, onHand int64) error {
	if err := checkKey("sku", sku); err != nil {
		return err
	}
	q := `INSERT INTO tjo_inventory (sku, on_hand, reserved) VALUES (?, ?, 0)
		ON CONFLICT (sku) DO UPDATE SET on_hand = excluded.on_hand`
	if s.dialect == jobs.DialectMySQL {
		q = `INSERT INTO tjo_inventory (sku, on_hand, reserved) VALUES (?, ?, 0)
			ON DUPLICATE KEY UPDATE on_hand = VALUES(on_hand)`
	}
	_, err := s.db.ExecContext(ctx, s.rebind(q), sku, onHand)
	return err
}

// Available is on hand minus reserved; zero for an unknown SKU.
func (s *Store) Available(ctx context.Context, sku string) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT on_hand - reserved FROM tjo_inventory WHERE sku = ?`), sku).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

// OnHand is how many of sku are on hand, reserved ones included: the count
// SetStock sets, and the one a stock form should show for editing. Showing
// Available there instead and saving it unchanged would drop what checkouts
// hold. Zero for an unknown SKU.
func (s *Store) OnHand(ctx context.Context, sku string) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT on_hand FROM tjo_inventory WHERE sku = ?`), sku).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

// Reserve reserves items for ref (an order or cart ID) until ttl has passed,
// all or nothing, in a transaction of its own. Each call states the whole
// cart: items already held are kept (a changed quantity reserves or gives
// back the difference) and their expiry renewed with the rest, items no
// longer in the cart are released, and calling again with the same items is
// a no-op, so a retried checkout holds stock once.
func (s *Store) Reserve(ctx context.Context, ref string, items []Item, ttl time.Duration) error {
	return s.inTx(ctx, func(tx *sql.Tx) error { return s.ReserveTx(ctx, tx, ref, items, ttl) })
}

// ReserveTx is Reserve inside the caller's transaction, so the order and its
// reservation commit or roll back together. On any error, including a
// *ShortError, roll the transaction back: items before the short one were
// reserved in it.
func (s *Store) ReserveTx(ctx context.Context, tx *sql.Tx, ref string, items []Item, ttl time.Duration) error {
	if err := checkKey("reference", ref); err != nil {
		return err
	}
	items, err := normalize(items)
	if err != nil {
		return err
	}
	have, err := s.lockReference(ctx, tx, `reference = ?`, 0, ref)
	if err != nil {
		return err
	}
	expires := s.now().Add(ttl).UnixMilli()
	held := map[string]row{}
	for _, r := range have {
		held[r.SKU] = r
	}

	delta := map[string]int64{} // stock to reserve (+) or give back (-), per SKU
	for _, it := range items {
		r, ok := held[it.SKU]
		delete(held, it.SKU)
		switch {
		case !ok:
			if err := s.insert(ctx, tx, ref, it, expires); err != nil {
				return err
			}
			delta[it.SKU] += it.Quantity
		case r.state == "released":
			if err := s.setRow(ctx, tx, ref, it.SKU, "active", it.Quantity, expires); err != nil {
				return err
			}
			delta[it.SKU] += it.Quantity
		case r.state == "active":
			// Held already: renew, so every item of this cart expires
			// together and none is swept while the rest is paid for, and
			// reserve or give back the difference if the quantity changed.
			if err := s.setRow(ctx, tx, ref, it.SKU, "active", it.Quantity, expires); err != nil {
				return err
			}
			delta[it.SKU] += it.Quantity - r.Quantity
		default:
			return fmt.Errorf("%w: %q", ErrAlreadyCommitted, ref)
		}
	}
	// Rows of an earlier cart that this one leaves out are removed (their
	// stock given back if held), so the reference's rows are this cart and
	// nothing else: Commit can then refuse a cart part of which went back.
	for _, r := range held {
		if r.state == "committed" {
			return fmt.Errorf("%w: %q", ErrAlreadyCommitted, ref)
		}
		if r.state == "active" {
			delta[r.SKU] -= r.Quantity
		}
		if _, err := tx.ExecContext(ctx, s.rebind(
			`DELETE FROM tjo_inventory_reservations WHERE reference = ? AND sku = ?`), ref, r.SKU); err != nil {
			return err
		}
	}
	return s.adjust(ctx, tx, delta, false)
}

// row is a reservation row as locked.
type row struct {
	Item
	reference, state string
	expires          int64
}

// lockReference locks and reads the reservation rows matching where, in
// (reference, sku) order. Every path takes reservation rows in that order
// and stock rows after them in SKU order, which keeps lock cycles rare;
// the ones the database still breaks are retried by inTx. On SQLite the
// first statement is a write, so the transaction takes the write lock now
// and waits for it, rather than failing with SQLITE_BUSY when it writes
// after reading.
//
// limit bounds a sweep's batch; a reference's own rows are read in full, so
// a large cart is never committed in part.
func (s *Store) lockReference(ctx context.Context, tx *sql.Tx, where string, limit int, args ...any) ([]row, error) {
	lock := " FOR UPDATE"
	if s.dialect == jobs.DialectSQLite {
		lock = ""
		if _, err := tx.ExecContext(ctx, `UPDATE tjo_inventory SET on_hand = on_hand WHERE 1 = 0`); err != nil {
			return nil, err
		}
	}
	rows, err := tx.QueryContext(ctx, s.rebind(
		`SELECT reference, sku, quantity, state, expires_at FROM tjo_inventory_reservations WHERE `+where+
			` ORDER BY reference, sku`+limitClause(limit)+lock), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.reference, &r.SKU, &r.Quantity, &r.state, &r.expires); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ErrConflict is a reservation row inserted by another transaction between
// the lock and the insert: the same reference reserving twice at once.
// Reserve retries it, and the retry finds the row; a caller of ReserveTx
// retries its own transaction, as for a deadlock.
var ErrConflict = errors.New("inventory: reference reserved concurrently")

// sweepBatch is how many expired rows one ReleaseExpired transaction takes.
const sweepBatch = 1000

func limitClause(n int) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf(" LIMIT %d", n)
}

func (s *Store) insert(ctx context.Context, tx *sql.Tx, ref string, it Item, expires int64) error {
	q := `INSERT INTO tjo_inventory_reservations (reference, sku, quantity, state, expires_at)
		VALUES (?, ?, ?, 'active', ?)`
	if s.dialect != jobs.DialectMySQL {
		q += ` ON CONFLICT (reference, sku) DO NOTHING`
	}
	// MySQL gets a plain INSERT: with clientFoundRows an ON DUPLICATE KEY
	// no-op still reports a row, and a duplicate key there (1062) fails only
	// the statement, not the transaction.
	n, err := affected(tx.ExecContext(ctx, s.rebind(q), ref, it.SKU, it.Quantity, expires))
	if err != nil {
		if strings.Contains(err.Error(), "Error 1062") {
			return ErrConflict
		}
		return err
	}
	if n == 0 {
		return ErrConflict
	}
	return nil
}

func (s *Store) setRow(ctx context.Context, tx *sql.Tx, ref, sku, state string, qty, expires int64) error {
	_, err := tx.ExecContext(ctx, s.rebind(
		`UPDATE tjo_inventory_reservations SET state = ?, quantity = ?, expires_at = ? WHERE reference = ? AND sku = ?`),
		state, qty, expires, ref, sku)
	return err
}

// adjust changes stock one SKU at a time in SKU order: reserved by delta,
// and on hand too when sold. A reservation is a conditional update, so the
// database refuses it when the stock is not there.
func (s *Store) adjust(ctx context.Context, tx *sql.Tx, delta map[string]int64, sold bool) error {
	skus := make([]string, 0, len(delta))
	for k, d := range delta {
		if d != 0 {
			skus = append(skus, k)
		}
	}
	sort.Strings(skus)
	for _, k := range skus {
		d := delta[k]
		var q string
		var args []any
		switch {
		case d > 0:
			q, args = `UPDATE tjo_inventory SET reserved = reserved + ? WHERE sku = ? AND on_hand - reserved >= ?`, []any{d, k, d}
		case sold:
			q, args = `UPDATE tjo_inventory SET on_hand = on_hand - ?, reserved = reserved - ? WHERE sku = ?`, []any{-d, -d, k}
		default:
			q, args = `UPDATE tjo_inventory SET reserved = reserved - ? WHERE sku = ?`, []any{-d, k}
		}
		n, err := affected(tx.ExecContext(ctx, s.rebind(q), args...))
		if err != nil {
			return err
		}
		if n == 0 && d > 0 {
			return &ShortError{SKU: k}
		}
	}
	return nil
}

// Commit sells what ref reserved: on hand and reserved both go down. It
// succeeds while the reservation is active, even past its expiry if
// ReleaseExpired has not run (the stock is still held, so nothing is
// oversold), and again for a reservation already committed, so a redelivered
// payment webhook is harmless. ErrReservationReleased means some or all of
// the stock went back before payment arrived, and nothing was committed.
func (s *Store) Commit(ctx context.Context, ref string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error { return s.CommitTx(ctx, tx, ref) })
}

// CommitTx is Commit inside the caller's transaction.
func (s *Store) CommitTx(ctx context.Context, tx *sql.Tx, ref string) error {
	return s.settle(ctx, tx, ref, "committed")
}

// Release returns what ref reserved to stock, as when an order is cancelled.
// Releasing twice is harmless; releasing a sold reservation is
// ErrAlreadyCommitted.
func (s *Store) Release(ctx context.Context, ref string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error { return s.ReleaseTx(ctx, tx, ref) })
}

// ReleaseTx is Release inside the caller's transaction.
func (s *Store) ReleaseTx(ctx context.Context, tx *sql.Tx, ref string) error {
	return s.settle(ctx, tx, ref, "released")
}

// settle moves ref's active rows to final ("committed" or "released") and
// adjusts stock for exactly those rows. The rows are locked first, so
// payment, cancellation and the expiry sweep take turns, and each sees what
// the one before it did.
func (s *Store) settle(ctx context.Context, tx *sql.Tx, ref, final string) error {
	rows, err := s.lockReference(ctx, tx, `reference = ?`, 0, ref)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, r := range rows {
		seen[r.state] = true
	}
	switch {
	case len(rows) == 0:
		return fmt.Errorf("%w for %q", ErrNoReservation, ref)
	case final == "committed" && seen["released"]:
		// Part of the cart went back (expired or cancelled) and may be
		// sold to someone else: selling the rest as the whole order would
		// oversell what went back.
		return fmt.Errorf("%w: %q", ErrReservationReleased, ref)
	case final == "released" && seen["committed"]:
		return fmt.Errorf("%w: %q", ErrAlreadyCommitted, ref)
	}
	delta := map[string]int64{}
	for _, r := range rows {
		if r.state != "active" {
			continue
		}
		if err := s.setRow(ctx, tx, ref, r.SKU, final, r.Quantity, r.expires); err != nil {
			return err
		}
		delta[r.SKU] -= r.Quantity
	}
	return s.adjust(ctx, tx, delta, final == "committed") // nothing active: a retry, done before
}

// ReleaseExpired returns the stock of every active reservation past its
// expiry and reports how many rows it released. Run it every minute from the
// scheduler. A reservation paid for while the sweep was not running is
// committed, not active, so a sweep after downtime leaves it alone. Rows are
// released a thousand per transaction.
func (s *Store) ReleaseExpired(ctx context.Context) (int, error) {
	total := 0
	for {
		var batch int
		err := s.inTx(ctx, func(tx *sql.Tx) error {
			rows, err := s.lockReference(ctx, tx, `state = 'active' AND expires_at <= ?`, sweepBatch, s.now().UnixMilli())
			if err != nil {
				return err
			}
			delta := map[string]int64{}
			for _, r := range rows {
				if err := s.setRow(ctx, tx, r.reference, r.SKU, "released", r.Quantity, r.expires); err != nil {
					return err
				}
				delta[r.SKU] -= r.Quantity
			}
			batch = len(rows)
			return s.adjust(ctx, tx, delta, false)
		})
		if err != nil {
			return total, err
		}
		total += batch
		if batch < sweepBatch {
			return total, nil
		}
	}
}

// inTx runs fn in a transaction, retrying a deadlock or serialization
// failure: the whole transaction rolled back, so a retry gives the same
// result as a first attempt without the conflict.
func (s *Store) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		var tx *sql.Tx
		if tx, err = s.db.BeginTx(ctx, s.txOptions()); err != nil {
			return err
		}
		if err = s.attempt(tx, fn); err == nil {
			return nil
		}
		if !retryable(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 10 * time.Millisecond):
		}
	}
	return err
}

// attempt runs fn in tx and commits it. The deferred Rollback is what ends
// the transaction when fn panics: the HTTP recoverer catches the panic, and
// the connection and its row locks were held until the context ended, which
// for a background sweep is never (#316). After a commit it does nothing.
func (s *Store) attempt(tx *sql.Tx, fn func(*sql.Tx) error) error {
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// txOptions is READ COMMITTED on MySQL and MariaDB. Under their default
// REPEATABLE READ, locking a reference that has no rows yet takes a gap lock,
// and concurrent checkouts inserting into the same gap deadlock each other in
// a cycle no retry escapes; MariaDB 11 also refuses updates to rows changed
// since the transaction's snapshot. PostgreSQL reads committed by default and
// SQLite has one writer, so they keep their defaults.
func (s *Store) txOptions() *sql.TxOptions {
	if s.dialect == jobs.DialectMySQL {
		return &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	return nil
}

// retryable reports a reservation row inserted concurrently, or an error a
// database raises to break a conflict rather than because the work was
// wrong (a deadlock, a serialization failure, MariaDB 11's "record changed
// since read", SQLite past busy_timeout).
func retryable(err error) bool {
	return errors.Is(err, ErrConflict) || sqlerr.Transient(err)
}

func normalize(items []Item) ([]Item, error) {
	if len(items) == 0 {
		return nil, errors.New("inventory: no items")
	}
	sum := map[string]int64{}
	for _, it := range items {
		if err := checkKey("sku", it.SKU); err != nil {
			return nil, err
		}
		if it.Quantity <= 0 || it.Quantity > math.MaxInt64-sum[it.SKU] {
			return nil, fmt.Errorf("inventory: quantity %d of %s", it.Quantity, it.SKU)
		}
		sum[it.SKU] += it.Quantity
	}
	out := make([]Item, 0, len(sum))
	for k, q := range sum {
		out = append(out, Item{SKU: k, Quantity: q})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SKU < out[j].SKU })
	return out, nil
}

func checkKey(what, v string) error {
	if v == "" || len(v) > 191 {
		return fmt.Errorf("inventory: %s must be 1 to 191 bytes", what)
	}
	return nil
}

func affected(res sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) rebind(q string) string {
	if s.dialect != jobs.DialectPostgres {
		return q
	}
	var b strings.Builder
	n := 0
	for _, r := range q {
		if r == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
