package statemachine_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/statemachine"
)

// Regression (#358): concurrent transactions that read before Transition
// (either in a guard or in the caller before calling Transition) must leave
// one winner and classify database conflict aborts (MariaDB 1020, SQLite
// SQLITE_BUSY) as retryable statemachine.ErrConflict wrapping the driver cause
// rather than returning raw driver errors.
func TestConcurrentWithReadingGuardOneWinsRestStaleOrConflict(t *testing.T) {
	eachDB(t, func(t *testing.T, db *sql.DB, d jobs.Dialect) {
		m := machine(d)
		q := `SELECT COUNT(*) FROM sm_orders WHERE id = ?`
		if d == jobs.DialectPostgres {
			q = `SELECT COUNT(*) FROM sm_orders WHERE id = $1`
		}
		start := make(chan struct{})
		var ready sync.WaitGroup
		m.Guard(Pending, Paid, func(ctx context.Context, tx *sql.Tx, tr statemachine.Transition[OrderState]) error {
			var n int
			if err := tx.QueryRowContext(ctx, q, tr.ID).Scan(&n); err != nil {
				return err
			}
			ready.Done()
			<-start // every transaction has read before any writes
			return nil
		})
		id := newOrder(t, db, d)
		const k = 4
		errs := make([]error, k)
		var wg sync.WaitGroup
		ready.Add(k)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = transition(db, m, id, Pending, Paid)
			}()
		}
		ready.Wait()
		close(start)
		wg.Wait()
		won := 0
		for _, err := range errs {
			switch {
			case err == nil:
				won++
			case errors.Is(err, statemachine.ErrStale):
			case errors.Is(err, statemachine.ErrConflict):
				if errors.Is(err, statemachine.ErrStale) {
					t.Errorf("ErrConflict must not also match ErrStale: %v", err)
				}
				if strings.TrimSpace(strings.TrimPrefix(err.Error(), statemachine.ErrConflict.Error())) == "" {
					t.Errorf("ErrConflict lost underlying driver cause: %v", err)
				}
			default:
				t.Errorf("unexpected raw error: %v", err)
			}
		}
		if s, n := stateOf(t, db, d, id); won != 1 || s != Paid || n != 1 {
			t.Fatalf("won %d, state %s, history %d", won, s, n)
		}
	})
}

func TestReadThenTransitionLosersGetStaleOrConflict(t *testing.T) {
	eachDB(t, func(t *testing.T, db *sql.DB, d jobs.Dialect) {
		m := machine(d)
		q := `SELECT state FROM sm_orders WHERE id = ?`
		if d == jobs.DialectPostgres {
			q = `SELECT state FROM sm_orders WHERE id = $1`
		}
		id := newOrder(t, db, d)
		const k = 4
		var ready sync.WaitGroup
		ready.Add(k)
		start := make(chan struct{})
		errs := make([]error, k)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				tx, err := db.Begin()
				if err != nil {
					errs[i] = err
					ready.Done()
					return
				}
				var s OrderState
				err = tx.QueryRow(q, id).Scan(&s)
				ready.Done()
				<-start
				if err == nil {
					err = m.Transition(context.Background(), tx, id, s, Paid)
				}
				if err != nil {
					_ = tx.Rollback()
					errs[i] = err
					return
				}
				errs[i] = tx.Commit()
			}()
		}
		ready.Wait()
		close(start)
		wg.Wait()
		won := 0
		conflicts := 0
		for _, err := range errs {
			switch {
			case err == nil:
				won++
			case errors.Is(err, statemachine.ErrStale):
			case errors.Is(err, statemachine.ErrConflict):
				conflicts++
			default:
				t.Errorf("unexpected raw error: %v", err)
			}
		}
		if s, n := stateOf(t, db, d, id); won != 1 || s != Paid || n != 1 {
			t.Fatalf("won %d, state %s, history %d", won, s, n)
		}
		// Retrying after ErrConflict sees the committed state cleanly (ErrStale).
		if conflicts > 0 {
			if err := transition(db, m, id, Pending, Paid); !errors.Is(err, statemachine.ErrStale) {
				t.Fatalf("retry after ErrConflict = %v, want ErrStale", err)
			}
		}
	})
}

// Regression (#358): non-transient database errors (missing table, canceled
// context) must not be misclassified as ErrConflict.
func TestNonTransientErrorsAreNotErrConflict(t *testing.T) {
	eachDB(t, func(t *testing.T, db *sql.DB, d jobs.Dialect) {
		missing := statemachine.New(statemachine.Config{
			Entity:  "ghost",
			Table:   "sm_no_such_table",
			Dialect: d,
		}, edges)
		err := transition(db, missing, "o-1", Pending, Paid)
		if err == nil {
			t.Fatal("transition against missing table succeeded")
		}
		if errors.Is(err, statemachine.ErrConflict) || errors.Is(err, statemachine.ErrStale) {
			t.Fatalf("missing table error was misclassified: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		tx, beginErr := db.Begin()
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		defer tx.Rollback()
		err = machine(d).Transition(ctx, tx, "o-1", Pending, Paid)
		if err == nil {
			t.Fatal("transition with canceled context succeeded")
		}
		if errors.Is(err, statemachine.ErrConflict) {
			t.Fatalf("canceled context was misclassified as ErrConflict: %v", err)
		}
	})
}
