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
// tjotest.Travel moves reservations toward expiry).
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// Migrate creates the tables, skipping what exists, so an application whose
// database role may only read and write rows still starts once they are
// there. Expiry is stored as Unix milliseconds, so it compares the same on
// every database whatever its time zone handling.
func (s *Store) Migrate(ctx context.Context) error {
	key := "VARCHAR(191)"
	if s.dialect == jobs.DialectMySQL {
		// Binary, so SKUs and references are case-sensitive as on the other
		// databases: "shirt-M" and "shirt-m" are different products.
		key = "VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"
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
	for _, o := range objects {
		exists, err := s.exists(ctx, o.name)
		if err != nil {
			return fmt.Errorf("inventory: migrate: %w", err)
		}
		if exists {
			continue
		}
		if _, err := s.db.ExecContext(ctx, o.ddl); err != nil {
			// Another instance may have created it between the check and here.
			if again, _ := s.exists(ctx, o.name); again {
				continue
			}
			return fmt.Errorf("inventory: migrate: %w", err)
		}
	}
	return nil
}

// exists reports whether a table or index is in the catalog.
func (s *Store) exists(ctx context.Context, name string) (bool, error) {
	q := `SELECT COUNT(*) FROM sqlite_master WHERE name = ?`
	switch s.dialect {
	case jobs.DialectPostgres:
		q = `SELECT COUNT(*) FROM (SELECT to_regclass($1) AS rel) found WHERE rel IS NOT NULL`
	case jobs.DialectMySQL:
		q = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`
	}
	var n int
	err := s.db.QueryRowContext(ctx, q, name).Scan(&n)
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

// Reserve reserves items for ref (an order or cart ID) until ttl has passed,
// all or nothing, in a transaction of its own. Reserving the same items for
// the same ref again is a no-op, so a retried checkout holds stock once.
func (s *Store) Reserve(ctx context.Context, ref string, items []Item, ttl time.Duration) error {
	return s.inTx(ctx, func(tx *sql.Tx) error { return s.ReserveTx(ctx, tx, ref, items, ttl) })
}

// ReserveTx is Reserve inside the caller's transaction, so the order and its
// reservation commit or roll back together. On SQLite, make this the first
// write of the transaction or open it with _txlock=immediate: a transaction
// that reads first and writes later fails at once with SQLITE_BUSY under
// contention instead of waiting.
func (s *Store) ReserveTx(ctx context.Context, tx *sql.Tx, ref string, items []Item, ttl time.Duration) error {
	if err := checkKey("reference", ref); err != nil {
		return err
	}
	items, err := normalize(items)
	if err != nil {
		return err
	}
	expires := s.now().Add(ttl).UnixMilli()
	for _, it := range items { // in SKU order, so two carts never lock rows in opposite orders
		held, err := s.hold(ctx, tx, ref, it, expires)
		if err != nil || held {
			if err != nil {
				return err
			}
			continue
		}
		res, err := tx.ExecContext(ctx, s.rebind(
			`UPDATE tjo_inventory SET reserved = reserved + ? WHERE sku = ? AND on_hand - reserved >= ?`),
			it.Quantity, it.SKU, it.Quantity)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return &ShortError{SKU: it.SKU}
		}
	}
	return nil
}

// hold writes the reservation row for one item, first in the transaction
// (see ReserveTx). It reports true when ref already held exactly this, so the
// stock must not be counted again.
func (s *Store) hold(ctx context.Context, tx *sql.Tx, ref string, it Item, expires int64) (bool, error) {
	q := `INSERT INTO tjo_inventory_reservations (reference, sku, quantity, state, expires_at)
		VALUES (?, ?, ?, 'active', ?) ON CONFLICT (reference, sku) DO NOTHING`
	if s.dialect == jobs.DialectMySQL {
		// No change on a duplicate, so RowsAffected is 0 there.
		q = `INSERT INTO tjo_inventory_reservations (reference, sku, quantity, state, expires_at)
			VALUES (?, ?, ?, 'active', ?) ON DUPLICATE KEY UPDATE reference = reference`
	}
	if n, err := affected(tx.ExecContext(ctx, s.rebind(q), ref, it.SKU, it.Quantity, expires)); err != nil || n == 1 {
		return false, err
	}
	// The row exists. A released one (cancelled, expired) is taken up again,
	// so an abandoned cart can check out later under the same reference.
	if n, err := affected(tx.ExecContext(ctx, s.rebind(
		`UPDATE tjo_inventory_reservations SET state = 'active', quantity = ?, expires_at = ?
		 WHERE reference = ? AND sku = ? AND state = 'released'`),
		it.Quantity, expires, ref, it.SKU)); err != nil || n == 1 {
		return false, err
	}
	var qty int64
	var state string
	if err := tx.QueryRowContext(ctx, s.rebind(
		`SELECT quantity, state FROM tjo_inventory_reservations WHERE reference = ? AND sku = ?`+s.lockingRead()),
		ref, it.SKU).Scan(&qty, &state); err != nil {
		return false, err
	}
	if state == "active" && qty == it.Quantity {
		return true, nil
	}
	return false, fmt.Errorf("inventory: %q already holds %d of %s (%s)", ref, qty, it.SKU, state)
}

// Commit sells what ref reserved: on hand and reserved both go down. It
// succeeds while the reservation is active, even past its expiry if
// ReleaseExpired has not run (the stock is still held, so nothing is
// oversold), and again for a reservation already committed, so a redelivered
// payment webhook is harmless. ErrReservationReleased means the stock went
// back before payment arrived.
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
// adjusts stock for exactly those rows. Whoever flips a row from active
// first (payment, cancellation or the expiry sweep) is the one that touches
// stock; the others find it no longer active.
func (s *Store) settle(ctx context.Context, tx *sql.Tx, ref, final string) error {
	n, err := affected(tx.ExecContext(ctx, s.rebind(
		`UPDATE tjo_inventory_reservations SET state = 'settling' WHERE reference = ? AND state = 'active'`), ref))
	if err != nil {
		return err
	}
	if n == 0 {
		return s.alreadySettled(ctx, tx, ref, final)
	}
	if err := s.applySettling(ctx, tx, `reference = ? AND state = 'settling'`, []any{ref}, final == "committed"); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, s.rebind(
		`UPDATE tjo_inventory_reservations SET state = ? WHERE reference = ? AND state = 'settling'`), final, ref)
	return err
}

// alreadySettled explains why ref had nothing active.
func (s *Store) alreadySettled(ctx context.Context, tx *sql.Tx, ref, final string) error {
	rows, err := tx.QueryContext(ctx, s.rebind(`SELECT state FROM tjo_inventory_reservations WHERE reference = ?`+s.lockingRead()), ref)
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var st string
		if err := rows.Scan(&st); err != nil {
			return err
		}
		seen[st] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	switch {
	case len(seen) == 0:
		return fmt.Errorf("%w for %q", ErrNoReservation, ref)
	case final == "released" && seen["committed"]:
		// Partly sold (an earlier cart released, a later one sold): what
		// was sold must not be reported as put back.
		return fmt.Errorf("%w: %q", ErrAlreadyCommitted, ref)
	case seen[final]:
		return nil // done before: a retry
	case final == "committed":
		return fmt.Errorf("%w: %q", ErrReservationReleased, ref)
	default:
		return fmt.Errorf("%w: %q", ErrAlreadyCommitted, ref)
	}
}

// applySettling adjusts stock for the rows in the transient states where
// matches, one SKU at a time in SKU order: every path locks stock rows in
// the same order, so none deadlocks against another.
func (s *Store) applySettling(ctx context.Context, tx *sql.Tx, where string, args []any, sold bool) error {
	rows, err := tx.QueryContext(ctx, s.rebind(
		`SELECT sku, SUM(quantity) FROM tjo_inventory_reservations WHERE `+where+` GROUP BY sku ORDER BY sku`+s.lockingRead()), args...)
	if err != nil {
		return err
	}
	var items []Item
	for rows.Next() {
		var it Item
		if err := rows.Scan(&it.SKU, &it.Quantity); err != nil {
			rows.Close()
			return err
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	q := `UPDATE tjo_inventory SET reserved = reserved - ? WHERE sku = ?`
	if sold {
		q = `UPDATE tjo_inventory SET on_hand = on_hand - ?, reserved = reserved - ? WHERE sku = ?`
	}
	for _, it := range items {
		a := []any{it.Quantity, it.SKU}
		if sold {
			a = []any{it.Quantity, it.Quantity, it.SKU}
		}
		if _, err := tx.ExecContext(ctx, s.rebind(q), a...); err != nil {
			return err
		}
	}
	return nil
}

// ReleaseExpired returns the stock of every active reservation past its
// expiry and reports how many rows it released. Run it every minute from the
// scheduler. A reservation paid for while the sweep was not running is
// committed, not active, so a sweep after downtime leaves it alone.
func (s *Store) ReleaseExpired(ctx context.Context) (int, error) {
	var released int
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		n, err := affected(tx.ExecContext(ctx, s.rebind(
			`UPDATE tjo_inventory_reservations SET state = 'expiring' WHERE state = 'active' AND expires_at <= ?`),
			s.now().UnixMilli()))
		if err != nil || n == 0 {
			released = 0
			return err
		}
		if err := s.applySettling(ctx, tx, `state = 'expiring'`, nil, false); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE tjo_inventory_reservations SET state = 'released' WHERE state = 'expiring'`); err != nil {
			return err
		}
		released = int(n)
		return nil
	})
	return released, err
}

// inTx runs fn in a transaction, retrying a deadlock or serialization
// failure: the whole transaction rolled back, so a retry gives the same
// result as a first attempt without the conflict.
func (s *Store) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		var tx *sql.Tx
		if tx, err = s.db.BeginTx(ctx, nil); err != nil {
			return err
		}
		if err = fn(tx); err == nil {
			if err = tx.Commit(); err == nil {
				return nil
			}
		} else {
			tx.Rollback()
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

// retryable reports a deadlock or serialization failure, which a database
// raises to break a cycle rather than because the work was wrong.
func retryable(err error) bool {
	var st interface{ SQLState() string } // pgconn.PgError
	if errors.As(err, &st) {
		code := st.SQLState()
		return code == "40P01" || code == "40001"
	}
	msg := err.Error()
	return strings.Contains(msg, "Error 1213") || // MySQL deadlock
		strings.Contains(msg, "Error 1020") || // MariaDB 11 snapshot isolation: record changed since read
		strings.Contains(msg, "database is locked") // SQLite past busy_timeout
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

// lockingRead makes a read inside a writing transaction a locking one on
// MySQL and MariaDB. A plain read there fixes the transaction's snapshot, and
// MariaDB 11 (innodb_snapshot_isolation) then refuses to update a stock row
// another checkout changed since (error 1020), which under contention is most
// of them. A locking read takes no snapshot. PostgreSQL reads committed data
// per statement, and SQLite holds the write lock already.
func (s *Store) lockingRead() string {
	if s.dialect == jobs.DialectMySQL {
		return " FOR UPDATE"
	}
	return ""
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
