package statemachine_test

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/jobs"
)

// SetClock(app.Clock) in an application without a test clock passes nil;
// nil must mean time.Now, not a panic at the first transition (#316).
func TestSetClockNilMeansTimeNow(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "sm.db")+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	setup(t, db, jobs.DialectSQLite, func(t *testing.T, db *sql.DB, d jobs.Dialect) {
		m := machine(d)
		var productionClock func() time.Time // what app.Clock is outside tjotest
		m.SetClock(productionClock)
		id := newOrder(t, db, d)

		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("Transition panicked with a nil clock: %v", r)
				}
			}()
			if err := transition(db, m, id, Pending, Paid); err != nil {
				t.Fatal(err)
			}
		}()
		if s, n := stateOf(t, db, d, id); s != Paid || n != 1 {
			t.Fatalf("state %s with %d history rows, want paid with 1", s, n)
		}
	})
}
