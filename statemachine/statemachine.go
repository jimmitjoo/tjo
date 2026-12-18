// Package statemachine moves a row through allowed states (an order from
// pending to paid to fulfilled) inside the caller's transaction, with guards,
// hooks for events, and a history table.
//
// The allowed transitions are checked in Go, and the write is a compare and
// set in SQL: UPDATE ... SET state = to WHERE id = ? AND state = from. Two
// payment webhooks arriving together therefore cannot both move the order;
// the second gets ErrStale.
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

	"github.com/jimmitjoo/tjo/jobs"
)

var (
	// ErrIllegal is returned for a transition the machine does not allow.
	ErrIllegal = errors.New("statemachine: transition not allowed")
	// ErrStale is returned when the row was not in the from state: another
	// transition got there first, or the caller read an old state.
	ErrStale = errors.New("statemachine: state changed")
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

// SetClock sets the clock the history is stamped with.
func (m *Machine[S]) SetClock(now func() time.Time) { m.now = now }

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
	res, err := tx.ExecContext(ctx, m.rebind(fmt.Sprintf(
		`UPDATE %s SET %s = ? WHERE %s = ? AND %s = ?`, m.cfg.Table, m.cfg.State, m.cfg.ID, m.cfg.State)),
		string(to), id, string(from))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%w: %s %s is no longer %s", ErrStale, m.cfg.Entity, id, from)
	}
	if _, err := tx.ExecContext(ctx, m.rebind(
		`INSERT INTO tjo_state_history (entity, entity_id, from_state, to_state, created_at) VALUES (?, ?, ?, ?, ?)`),
		m.cfg.Entity, id, string(from), string(to), m.now().UnixMilli()); err != nil {
		return err
	}
	for _, h := range m.hooks {
		if err := h(ctx, tx, t); err != nil {
			return err
		}
	}
	return nil
}

// MigrateHistory creates tjo_state_history, shared by every machine and told
// apart by entity. created_at is Unix milliseconds.
func MigrateHistory(ctx context.Context, db *sql.DB, dialect jobs.Dialect) error {
	var stmts []string
	switch dialect {
	case jobs.DialectPostgres:
		stmts = []string{
			`CREATE TABLE IF NOT EXISTS tjo_state_history (id BIGSERIAL PRIMARY KEY, entity VARCHAR(64) NOT NULL,
				entity_id VARCHAR(191) NOT NULL, from_state VARCHAR(64) NOT NULL, to_state VARCHAR(64) NOT NULL, created_at BIGINT NOT NULL)`,
			`CREATE INDEX IF NOT EXISTS tjo_state_history_entity ON tjo_state_history (entity, entity_id)`,
		}
	case jobs.DialectMySQL:
		stmts = []string{
			`CREATE TABLE IF NOT EXISTS tjo_state_history (id BIGINT AUTO_INCREMENT PRIMARY KEY, entity VARCHAR(64) NOT NULL,
				entity_id VARCHAR(191) NOT NULL, from_state VARCHAR(64) NOT NULL, to_state VARCHAR(64) NOT NULL, created_at BIGINT NOT NULL,
				INDEX tjo_state_history_entity (entity, entity_id))`,
		}
	default:
		stmts = []string{
			`CREATE TABLE IF NOT EXISTS tjo_state_history (id INTEGER PRIMARY KEY AUTOINCREMENT, entity VARCHAR(64) NOT NULL,
				entity_id VARCHAR(191) NOT NULL, from_state VARCHAR(64) NOT NULL, to_state VARCHAR(64) NOT NULL, created_at BIGINT NOT NULL)`,
			`CREATE INDEX IF NOT EXISTS tjo_state_history_entity ON tjo_state_history (entity, entity_id)`,
		}
	}
	for _, q := range stmts {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("statemachine: migrate: %w", err)
		}
	}
	return nil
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
