package statemachine_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/statemachine"
)

func dialectOf(e testdb.Engine) jobs.Dialect {
	switch e.Kind {
	case testdb.KindPostgres:
		return jobs.DialectPostgres
	case testdb.KindMySQL:
		return jobs.DialectMySQL
	}
	return jobs.DialectSQLite
}

// storedIDDB opens e with the history table and table, whose rows are given
// as id, state pairs.
func storedIDDB(t *testing.T, e testdb.Engine, table string, rows ...string) (*sql.DB, jobs.Dialect) {
	t.Helper()
	db, d := e.Open(t), dialectOf(e)
	if _, err := db.Exec(table); err != nil {
		t.Fatal(err)
	}
	if err := statemachine.MigrateHistory(context.Background(), db, d); err != nil {
		t.Fatal(err)
	}
	name := strings.Fields(table)[2]
	for i := 0; i < len(rows); i += 2 {
		q := `INSERT INTO ` + name + ` VALUES (?, ?)`
		if d == jobs.DialectPostgres {
			q = `INSERT INTO ` + name + ` VALUES ($1, $2)`
		}
		if _, err := db.Exec(q, rows[i], rows[i+1]); err != nil {
			t.Fatal(err)
		}
	}
	return db, d
}

func historyOf(t *testing.T, db *sql.DB, d jobs.Dialect) []string {
	t.Helper()
	rows, err := db.Query(`SELECT entity_id FROM tjo_state_history WHERE entity = 'order' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func statesOf(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT state FROM ` + table + ` ORDER BY state`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var states []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		states = append(states, s)
	}
	return states
}

// An id that the table's key matches without being equal to it, such as a
// case variant on MySQL's and MariaDB's case-insensitive collations, a
// trailing space under MariaDB's PAD SPACE, or "05" for the integer 5,
// either is refused, or moves the row and is recorded, and handed to the
// hooks, as stored: the history is looked up by the row's real id (#359).
func TestTheHistoryAndHooksHaveTheIDAsStored(t *testing.T) {
	cases := []struct {
		name, table, stored, passed, want string
	}{
		{"case", `CREATE TABLE sm_str (id VARCHAR(64) PRIMARY KEY, state VARCHAR(32) NOT NULL)`, "o-abc", "O-ABC", "o-abc"},
		{"trailing space", `CREATE TABLE sm_str (id VARCHAR(64) PRIMARY KEY, state VARCHAR(32) NOT NULL)`, "o-pad", "o-pad ", "o-pad"},
		{"integer key", `CREATE TABLE sm_int (id INTEGER PRIMARY KEY, state VARCHAR(32) NOT NULL)`, "5", "05", "5"},
	}
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				db, d := storedIDDB(t, e, c.table, c.stored, string(Pending))
				table := strings.Fields(c.table)[2]
				m := statemachine.New(statemachine.Config{Entity: "order", Table: table, Dialect: d}, edges)
				var hooked []string
				m.OnTransition(func(_ context.Context, _ *sql.Tx, tr statemachine.Transition[OrderState]) error {
					hooked = append(hooked, tr.ID)
					return nil
				})

				err := transition(db, m, c.passed, Pending, Paid)
				states, history := statesOf(t, db, table), historyOf(t, db, d)
				switch {
				case errors.Is(err, statemachine.ErrStale):
					if states[0] != string(Pending) || len(history) != 0 || len(hooked) != 0 {
						t.Fatalf("refused, yet state %v, history %q, hooks %q", states, history, hooked)
					}
				case err != nil:
					t.Fatal(err)
				default:
					if states[0] != string(Paid) {
						t.Fatalf("no error, yet the row is %v", states)
					}
					if len(history) != 1 || history[0] != c.want {
						t.Errorf("Transition(%q) moved %q, but the history is under %q, want [%q]", c.passed, c.stored, history, c.want)
					}
					if len(hooked) != 1 || hooked[0] != c.want {
						t.Errorf("Transition(%q) moved %q, but the hook saw %q, want [%q]", c.passed, c.stored, hooked, c.want)
					}
				}
			})
		}
	})
}

// A Config.ID that is not a unique column, and matches more than one row,
// is refused: a transition moves one row and records one history row
// (#359).
func TestAnIDThatMatchesMoreThanOneRowIsRefused(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db, d := storedIDDB(t, e, `CREATE TABLE sm_refs (ref VARCHAR(64) NOT NULL, state VARCHAR(32) NOT NULL)`,
			"r-1", string(Pending), "r-1", string(Pending))
		m := statemachine.New(statemachine.Config{Entity: "order", Table: "sm_refs", ID: "ref", Dialect: d}, edges)
		hooked := 0
		m.OnTransition(func(context.Context, *sql.Tx, statemachine.Transition[OrderState]) error {
			hooked++
			return nil
		})

		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		err = m.Transition(context.Background(), tx, "r-1", Pending, Paid)
		if !errors.Is(err, statemachine.ErrNotUnique) {
			tx.Rollback()
			t.Fatalf("two rows matched: err = %v, want ErrNotUnique", err)
		}
		if d == jobs.DialectMySQL {
			// The locking read finds both rows before anything is written.
			var moved int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM sm_refs WHERE state <> 'pending'`).Scan(&moved); err != nil || moved != 0 {
				t.Errorf("MySQL and MariaDB refuse before the UPDATE, yet %d row(s) moved in the transaction (%v)", moved, err)
			}
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if states := statesOf(t, db, "sm_refs"); len(states) != 2 || states[0] != string(Pending) || states[1] != string(Pending) {
			t.Errorf("after the rollback the rows are %v, want both pending", states)
		}
		if h := historyOf(t, db, d); len(h) != 0 || hooked != 0 {
			t.Errorf("history %q, hooks run %d: want neither", h, hooked)
		}
	})
}
