// Package statemachine moves a row through allowed states (an order from
// pending to paid to fulfilled) inside the caller's transaction, with guards,
// hooks for events, and a history table.
//
// The allowed transitions are checked in Go, and the write is a compare and
// set in SQL: UPDATE ... SET state = to WHERE id = ? AND state = from. Two
// payment webhooks arriving together therefore cannot both move the order;
// the second gets ErrStale, or ErrConflict when the transaction read before
// writing and the database aborted it (MariaDB 11 under REPEATABLE READ,
// SQLite WAL with a deferred transaction, or a deadlock/serialization
// failure). Callers should roll back, re-read state, and retry on ErrConflict.
// For transactions that read before calling Transition, open them with
// sql.LevelReadCommitted on MySQL/MariaDB and _txlock=immediate on SQLite.
//
//	orders := statemachine.New(statemachine.Config{Entity: "order", Table: "orders", Dialect: jobs.DialectPostgres},
//		map[OrderState][]OrderState{
//			Pending: {Paid, Cancelled},
//			Paid:    {Fulfilled, Refunded},
//		})
//	err := orders.Transition(ctx, tx, order.ID, Pending, Paid)
//
// See docs/inventory.md for the checkout this is built for.
package statemachine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/sqlerr"
	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/jobs"
)

var (
	// ErrIllegal is returned for a transition the machine does not allow.
	ErrIllegal = errors.New("statemachine: transition not allowed")
	// ErrStale is returned when the row was not in the from state: another
	// transition got there first, or the caller read an old state.
	ErrStale = errors.New("statemachine: state changed")
	// ErrConflict is returned when the database aborts or refuses the write
	// because of a concurrent transaction (for example MariaDB 1020 under
	// REPEATABLE READ, SQLite BUSY after a read, or a deadlock/serialization
	// failure). The error wraps the underlying driver cause. Roll the
	// transaction back, re-read state, and retry: unlike ErrStale, the row
	// may still be in the from state.
	ErrConflict = errors.New("statemachine: concurrent transaction conflict")
	// ErrNotUnique is returned when the id matches more than one row:
	// Config.ID names a column that is not unique. On PostgreSQL and SQLite
	// the rows are already moved in the transaction when this is known, so
	// the caller must roll the transaction back; on MySQL and MariaDB
	// nothing was written. No history is recorded and no hook runs.
	ErrNotUnique = errors.New("statemachine: the id matches more than one row")
)

// Config says where the state lives.
type Config struct {
	Entity  string // recorded in the history: "order"
	Table   string // "orders"
	ID      string // the key column; default "id"
	State   string // the state column; default "state"
	Dialect jobs.Dialect
}

// Transition is one move, as guards and hooks see it.
type Transition[S ~string] struct {
	ID       string
	From, To S
}

// Func is a guard or a hook. It runs inside the transaction: a guard's error
// refuses the transition before anything is written, a hook's error (an
// events.DispatchTx or jobs.EnqueueTx that failed) rolls it back with the
// caller's transaction.
type Func[S ~string] func(ctx context.Context, tx *sql.Tx, t Transition[S]) error

// Machine is a set of allowed transitions on one table.
type Machine[S ~string] struct {
	cfg    Config
	edges  map[S]map[S]bool
	guards map[[2]S][]Func[S]
	hooks  []Func[S]
	now    func() time.Time
}

var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// New returns a machine allowing edges (from -> the states it may move to).
// It panics on a bad identifier or a transition from a state to itself, a
// programming error caught at start: such an update changes nothing, and
// MySQL reports it as no row matched.
func New[S ~string](cfg Config, edges map[S][]S) *Machine[S] {
	if cfg.ID == "" {
		cfg.ID = "id"
	}
	if cfg.State == "" {
		cfg.State = "state"
	}
	for _, name := range []string{cfg.Table, cfg.ID, cfg.State} {
		if !identifier.MatchString(name) {
			panic(fmt.Sprintf("statemachine: %q is not a plain SQL identifier", name))
		}
	}
	m := &Machine[S]{cfg: cfg, edges: map[S]map[S]bool{}, guards: map[[2]S][]Func[S]{}, now: time.Now}
	for from, tos := range edges {
		m.edges[from] = map[S]bool{}
		for _, to := range tos {
			if to == from {
				panic(fmt.Sprintf("statemachine: %s -> %s is not a transition", from, to))
			}
			m.edges[from][to] = true
		}
	}
	return m
}

// SetClock sets the clock the history is stamped with. Nil is time.Now, as
// an application's Clock is outside tests, so SetClock(app.Clock) is safe in
// production (#316).
func (m *Machine[S]) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	m.now = now
}

// Guard adds a check that must pass for from -> to.
func (m *Machine[S]) Guard(from, to S, fn Func[S]) {
	m.guards[[2]S{from, to}] = append(m.guards[[2]S{from, to}], fn)
}

// OnTransition adds a hook run after every transition is written, in the
// same transaction: dispatch an event or enqueue a job there.
func (m *Machine[S]) OnTransition(fn Func[S]) { m.hooks = append(m.hooks, fn) }

// Can reports whether from -> to is allowed, guards aside.
func (m *Machine[S]) Can(from, to S) bool { return m.edges[from][to] }

// Transition moves row id from from to to in tx and records it in
// tjo_state_history. On any error, roll tx back.
//
// The history, and the hooks, get the id as the row stores it, which can
// differ from id: a case variant on MySQL's and MariaDB's case-insensitive
// collations, a trailing space under MariaDB's PAD SPACE, or "05" for the
// integer 5 (#359). Guards run before anything is read and see id as given.
// An id that matches more than one row is ErrNotUnique.
func (m *Machine[S]) Transition(ctx context.Context, tx *sql.Tx, id string, from, to S) error {
	t := Transition[S]{ID: id, From: from, To: to}
	if !m.Can(from, to) {
		return fmt.Errorf("%w: %s %s -> %s", ErrIllegal, m.cfg.Entity, from, to)
	}
	for _, g := range m.guards[[2]S{from, to}] {
		if err := g(ctx, tx, t); err != nil {
			return err
		}
	}
	stored, err := m.move(ctx, tx, id, from, to)
	if err != nil {
		return err
	}
	t.ID = stored
	if _, err := tx.ExecContext(ctx, m.rebind(
		`INSERT INTO tjo_state_history (entity, entity_id, from_state, to_state, created_at) VALUES (?, ?, ?, ?, ?)`),
		m.cfg.Entity, stored, string(from), string(to), m.now().UnixMilli()); err != nil {
		if sqlerr.Transient(err) {
			return fmt.Errorf("%w: %w", ErrConflict, err)
		}
		return err
	}
	for _, h := range m.hooks {
		if err := h(ctx, tx, t); err != nil {
			return err
		}
	}
	return nil
}

// move is the compare and set: it moves the one row whose key matches id
// from from to to, and returns its id as stored.
//
// PostgreSQL and SQLite do it in one statement, UPDATE ... RETURNING, so a
// deferred SQLite transaction keeps its conflict behaviour. MariaDB has no
// UPDATE ... RETURNING (MDEV-5092) and MySQL none at all, so there a locking
// read finds and locks the rows first, and the UPDATE with the same
// predicate moves them.
func (m *Machine[S]) move(ctx context.Context, tx *sql.Tx, id string, from, to S) (string, error) {
	update := fmt.Sprintf(`UPDATE %s SET %s = ? WHERE %s = ? AND %s = ?`, m.cfg.Table, m.cfg.State, m.cfg.ID, m.cfg.State)
	stale := func() error { return fmt.Errorf("%w: %s %s is no longer %s", ErrStale, m.cfg.Entity, id, from) }
	notUnique := func() error {
		return fmt.Errorf("%w: %s %s (is %s.%s unique?)", ErrNotUnique, m.cfg.Entity, id, m.cfg.Table, m.cfg.ID)
	}

	if m.cfg.Dialect != jobs.DialectMySQL {
		ids, err := m.storedIDs(ctx, tx, update+fmt.Sprintf(` RETURNING CAST(%s AS TEXT)`, m.cfg.ID), string(to), id, string(from))
		switch {
		case err != nil:
			return "", err
		case len(ids) == 0:
			return "", stale()
		case len(ids) > 1:
			return "", notUnique()
		}
		return ids[0], nil
	}

	ids, err := m.storedIDs(ctx, tx, fmt.Sprintf(`SELECT %s FROM %s WHERE %s = ? AND %s = ? LIMIT 2 FOR UPDATE`,
		m.cfg.ID, m.cfg.Table, m.cfg.ID, m.cfg.State), id, string(from))
	switch {
	case err != nil:
		return "", err
	case len(ids) == 0:
		return "", stale()
	case len(ids) > 1:
		return "", notUnique()
	}
	res, err := tx.ExecContext(ctx, m.rebind(update), string(to), id, string(from))
	if err != nil {
		return "", conflict(err)
	}
	// from != to, so matched and changed rows are the same count with or
	// without clientFoundRows. Under READ COMMITTED a row inserted after the
	// read is not locked by it, so the count is checked again here.
	n, err := res.RowsAffected()
	switch {
	case err != nil:
		return "", err
	case n == 0:
		return "", stale()
	case n > 1:
		return "", notUnique()
	}
	return ids[0], nil
}

// storedIDs runs query and returns the ids it yields.
func (m *Machine[S]) storedIDs(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, m.rebind(query), args...)
	if err != nil {
		return nil, conflict(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, conflict(err)
	}
	return ids, nil
}

// conflict marks a transient database error as ErrConflict.
func conflict(err error) error {
	if sqlerr.Transient(err) {
		return fmt.Errorf("%w: %w", ErrConflict, err)
	}
	return err
}

// MigrateHistory creates tjo_state_history, shared by every machine and told
// apart by entity, skipping what exists so a role that may only read and
// write rows still starts. created_at is Unix milliseconds.
func MigrateHistory(ctx context.Context, db *sql.DB, dialect jobs.Dialect) error {
	id, key, index, collation := "INTEGER PRIMARY KEY AUTOINCREMENT", "VARCHAR(191)", "", ""
	switch dialect {
	case jobs.DialectPostgres:
		id = "BIGSERIAL PRIMARY KEY"
	case jobs.DialectMySQL:
		id = "BIGINT AUTO_INCREMENT PRIMARY KEY"
		// IDs are exact everywhere: case, accents and trailing spaces (#444).
		var err error
		if collation, err = sqlkeys.Collation(ctx, db); err != nil {
			return fmt.Errorf("statemachine: migrate: %w", err)
		}
		key = sqlkeys.Type(collation, 191)
		index = ", INDEX tjo_state_history_entity (entity, entity_id)"
	}
	objects := []struct{ name, ddl string }{{"tjo_state_history", `CREATE TABLE tjo_state_history (id ` + id + `,
		entity VARCHAR(64) NOT NULL, entity_id ` + key + ` NOT NULL, from_state VARCHAR(64) NOT NULL,
		to_state VARCHAR(64) NOT NULL, created_at BIGINT NOT NULL` + index + `)`}}
	if dialect != jobs.DialectMySQL {
		objects = append(objects, struct{ name, ddl string }{"tjo_state_history_entity",
			`CREATE INDEX tjo_state_history_entity ON tjo_state_history (entity, entity_id)`})
	}
	exists := func(db pglock.Querier, name string) (bool, error) {
		q := `SELECT COUNT(*) FROM sqlite_master WHERE name = ?`
		switch dialect {
		case jobs.DialectPostgres:
			q = `SELECT COUNT(*) FROM (SELECT to_regclass($1) AS rel) found WHERE rel IS NOT NULL`
		case jobs.DialectMySQL:
			q = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`
		}
		var n int
		err := db.QueryRowContext(ctx, q, name).Scan(&n)
		return n > 0, err
	}
	create := func(q pglock.Querier) error {
		for _, o := range objects {
			// Looking and creating are tried again when they lose to another
			// instance's DDL: MySQL's 1213 (#508).
			if err := sqlerr.Ensure(ctx, q, o.name, o.ddl, func() (bool, error) { return exists(q, o.name) }); err != nil {
				return fmt.Errorf("statemachine: migrate: %w", err)
			}
		}
		return nil
	}
	if dialect == jobs.DialectMySQL {
		if err := create(db); err != nil {
			return err
		}
		// A table made before #444 is said how to convert, never converted.
		return sqlkeys.Advise(ctx, db, "statemachine", collation,
			sqlkeys.Table{Name: "tjo_state_history", Columns: []sqlkeys.Column{{Name: "entity_id", Size: 191}}})
	}
	if dialect != jobs.DialectPostgres {
		return create(db)
	}
	// Looking again is not enough on PostgreSQL: the loser of the race failed
	// with 42710 and did not find the winner's table (#486). So what is
	// missing is created one instance at a time.
	return pglock.Ensure(ctx, db, pglock.StateMachineSchema, func(q pglock.Querier) bool {
		for _, o := range objects {
			if ok, err := exists(q, o.name); err != nil || !ok {
				return true
			}
		}
		return false
	}, create)
}

func (m *Machine[S]) rebind(q string) string {
	if m.cfg.Dialect != jobs.DialectPostgres {
		return q
	}
	out := make([]byte, 0, len(q)+8)
	n := 0
	for i := 0; i < len(q); i++ {
		if q[i] == '?' {
			n++
			out = fmt.Appendf(out, "$%d", n)
			continue
		}
		out = append(out, q[i])
	}
	return string(out)
}
