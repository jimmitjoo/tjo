package statemachine_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/statemachine"
)

type OrderState string

const (
	Pending   OrderState = "pending"
	Paid      OrderState = "paid"
	Fulfilled OrderState = "fulfilled"
	Refunded  OrderState = "refunded"
	Cancelled OrderState = "cancelled"
)

var edges = map[OrderState][]OrderState{
	Pending:   {Paid, Cancelled},
	Paid:      {Fulfilled, Refunded},
	Fulfilled: {Refunded},
}

const ownName = "tjo_statemachine_test"

func eachDB(t *testing.T, fn func(t *testing.T, db *sql.DB, d jobs.Dialect)) {
	t.Run("sqlite", func(t *testing.T) {
		db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "sm.db")+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)")
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(4)
		t.Cleanup(func() { db.Close() })
		setup(t, db, jobs.DialectSQLite, fn)
	})
	if dsn := os.Getenv("TJO_TEST_POSTGRES_DSN"); dsn != "" {
		t.Run("postgres", func(t *testing.T) {
			admin := open(t, "pgx", dsn)
			if _, err := admin.Exec("CREATE SCHEMA IF NOT EXISTS " + ownName); err != nil {
				t.Fatal(err)
			}
			sep := "?"
			if strings.Contains(dsn, "?") {
				sep = "&"
			}
			setup(t, open(t, "pgx", dsn+sep+"search_path="+ownName), jobs.DialectPostgres, fn)
		})
	}
	for _, env := range []string{"TJO_TEST_MYSQL_DSN", "TJO_TEST_MARIADB_DSN"} {
		if dsn := os.Getenv(env); dsn != "" {
			t.Run(env, func(t *testing.T) {
				cfg, err := mysqldriver.ParseDSN(dsn)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := open(t, "mysql", dsn).Exec("CREATE DATABASE IF NOT EXISTS " + ownName); err != nil {
					t.Fatal(err)
				}
				cfg.DBName = ownName
				setup(t, open(t, "mysql", cfg.FormatDSN()), jobs.DialectMySQL, fn)
			})
		}
	}
}

func open(t *testing.T, driver, dsn string) *sql.DB {
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func setup(t *testing.T, db *sql.DB, d jobs.Dialect, fn func(*testing.T, *sql.DB, jobs.Dialect)) {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS sm_orders (id VARCHAR(64) PRIMARY KEY, state VARCHAR(32) NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := statemachine.MigrateHistory(context.Background(), db, d); err != nil {
		t.Fatal(err)
	}
	fn(t, db, d)
}

func newOrder(t *testing.T, db *sql.DB, d jobs.Dialect) string {
	id := fmt.Sprintf("o-%d", time.Now().UnixNano())
	q := `INSERT INTO sm_orders (id, state) VALUES (?, 'pending')`
	if d == jobs.DialectPostgres {
		q = `INSERT INTO sm_orders (id, state) VALUES ($1, 'pending')`
	}
	if _, err := db.Exec(q, id); err != nil {
		t.Fatal(err)
	}
	return id
}

func stateOf(t *testing.T, db *sql.DB, d jobs.Dialect, id string) (OrderState, int) {
	q, h := `SELECT state FROM sm_orders WHERE id = ?`, `SELECT COUNT(*) FROM tjo_state_history WHERE entity = 'order' AND entity_id = ?`
	if d == jobs.DialectPostgres {
		q, h = strings.Replace(q, "?", "$1", 1), strings.Replace(h, "?", "$1", 1)
	}
	var s OrderState
	var n int
	if err := db.QueryRow(q, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(h, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return s, n
}

func machine(d jobs.Dialect) *statemachine.Machine[OrderState] {
	return statemachine.New(statemachine.Config{Entity: "order", Table: "sm_orders", Dialect: d}, edges)
}

func transition(db *sql.DB, m *statemachine.Machine[OrderState], id string, from, to OrderState) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := m.Transition(context.Background(), tx, id, from, to); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func TestAllowedTransitionIsPersistedWithHistory(t *testing.T) {
	eachDB(t, func(t *testing.T, db *sql.DB, d jobs.Dialect) {
		m := machine(d)
		var events []string
		m.OnTransition(func(ctx context.Context, tx *sql.Tx, tr statemachine.Transition[OrderState]) error {
			events = append(events, string(tr.From)+">"+string(tr.To))
			return nil
		})
		id := newOrder(t, db, d)
		if err := transition(db, m, id, Pending, Paid); err != nil {
			t.Fatal(err)
		}
		if err := transition(db, m, id, Paid, Fulfilled); err != nil {
			t.Fatal(err)
		}
		if s, n := stateOf(t, db, d, id); s != Fulfilled || n != 2 {
			t.Fatalf("state %s, history %d", s, n)
		}
		if strings.Join(events, ",") != "pending>paid,paid>fulfilled" {
			t.Fatalf("events = %v", events)
		}
	})
}

// The issue's bar: an illegal transition errors and is not persisted.
func TestIllegalTransitionIsNotPersisted(t *testing.T) {
	eachDB(t, func(t *testing.T, db *sql.DB, d jobs.Dialect) {
		m := machine(d)
		id := newOrder(t, db, d)
		for _, to := range []OrderState{Fulfilled, Refunded, Pending, "shipped"} {
			if err := transition(db, m, id, Pending, to); !errors.Is(err, statemachine.ErrIllegal) {
				t.Errorf("pending -> %s: %v", to, err)
			}
		}
		if s, n := stateOf(t, db, d, id); s != Pending || n != 0 {
			t.Fatalf("state %s, history %d after illegal transitions", s, n)
		}
	})
}

// A guard refusing (an unpaid order cannot be fulfilled, say) stops the
// transition before anything is written.
func TestGuardRefuses(t *testing.T) {
	eachDB(t, func(t *testing.T, db *sql.DB, d jobs.Dialect) {
		m := machine(d)
		refuse := errors.New("not captured")
		m.Guard(Pending, Paid, func(ctx context.Context, tx *sql.Tx, tr statemachine.Transition[OrderState]) error { return refuse })
		id := newOrder(t, db, d)
		if err := transition(db, m, id, Pending, Paid); !errors.Is(err, refuse) {
			t.Fatalf("err = %v", err)
		}
		if s, n := stateOf(t, db, d, id); s != Pending || n != 0 {
			t.Fatalf("state %s, history %d", s, n)
		}
	})
}

// Two payment webhooks for one order arrive together: one moves it, the
// other is told the state moved under it.
func TestConcurrentTransitionsOneWins(t *testing.T) {
	eachDB(t, func(t *testing.T, db *sql.DB, d jobs.Dialect) {
		m := machine(d)
		id := newOrder(t, db, d)
		var wg sync.WaitGroup
		errs := make([]error, 8)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = transition(db, m, id, Pending, Paid)
			}()
		}
		wg.Wait()
		won := 0
		for _, err := range errs {
			switch {
			case err == nil:
				won++
			case errors.Is(err, statemachine.ErrStale):
			default:
				t.Errorf("unexpected: %v", err)
			}
		}
		if s, n := stateOf(t, db, d, id); won != 1 || s != Paid || n != 1 {
			t.Fatalf("won %d, state %s, history %d", won, s, n)
		}
	})
}

func TestSelfLoopsAndBadIdentifiersAreRefusedUpFront(t *testing.T) {
	for name, f := range map[string]func(){
		"self loop": func() {
			statemachine.New(statemachine.Config{Entity: "order", Table: "orders"}, map[OrderState][]OrderState{Paid: {Paid}})
		},
		"bad table": func() {
			statemachine.New(statemachine.Config{Entity: "order", Table: "orders; drop"}, edges)
		},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			f()
		}()
	}
}
