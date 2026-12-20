package jobs

import (
	"context"
	"errors"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
)

// A create that loses to another instance's DDL (MySQL's 1213, seen in CI
// when instances start together) is tried again, a table's and the optional
// claim index's alike; a create the role may not run is not, and a missing
// claim index is warned about, not fatal (#508).
func TestMigrateRetriesACreateThatLostToAnotherInstance(t *testing.T) {
	for _, tc := range []struct {
		name, object string
		err          error
		wantTries    int
		wantIndex    bool
	}{
		{"table lost once", "tjo_workflow_events", testdb.ErrDeadlock, 2, true},
		{"claim index lost once", claimIndex, testdb.ErrDeadlock, 2, true},
		{"claim index refused", claimIndex, errors.New("ERROR: permission denied for schema public (SQLSTATE 42501)"), 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
				t.Cleanup(func() { dropSchema(t, q.db) })
				dropSchema(t, q.db)
				tried := testdb.FailCreate(t, tc.object, tc.err, 1)
				if err := migrateAllCtx(context.Background(), q.db, q.dialect); err != nil {
					t.Fatalf("Migrate: %v", err)
				}
				if got := tried(); got != tc.wantTries {
					t.Errorf("%s was created %d times, want %d", tc.object, got, tc.wantTries)
				}
				if got := hasClaimIndex(t, q); got != tc.wantIndex {
					t.Errorf("claim index exists: %v, want %v", got, tc.wantIndex)
				}
			})
		})
	}
}
