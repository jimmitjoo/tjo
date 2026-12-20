package cache

import (
	"context"
	"errors"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
)

func cacheDialect(k testdb.Kind) Dialect {
	switch k {
	case testdb.KindPostgres:
		return DialectPostgres
	case testdb.KindMySQL:
		return DialectMySQL
	}
	return DialectSQLite
}

// A create that loses to another instance's DDL (MySQL's 1213) is tried
// again, a table's and an optional index's alike; a create the role may not
// run is not, and a missing index is warned about, not fatal (#508).
func TestMigrateRetriesACreateThatLostToAnotherInstance(t *testing.T) {
	for _, tc := range []struct {
		name, object string
		err          error
		wantTries    int
		wantObject   bool
	}{
		{"table lost once", "tjo_cache", testdb.ErrDeadlock, 2, true},
		{"index lost once", "tjo_cache_expires", testdb.ErrDeadlock, 2, true},
		{"index refused", "tjo_cache_expires", errors.New("ERROR: permission denied for schema public (SQLSTATE 42501)"), 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
				db := e.Open(t)
				if e.Kind == testdb.KindSQLite {
					db.SetMaxOpenConns(1)
				}
				c := NewSQLCache(db, cacheDialect(e.Kind), "")
				tried := testdb.FailCreate(t, tc.object, tc.err, 1)
				if err := c.Migrate(context.Background()); err != nil {
					t.Fatalf("Migrate: %v", err)
				}
				if got := tried(); got != tc.wantTries {
					t.Errorf("%s was created %d times, want %d", tc.object, got, tc.wantTries)
				}
				o := cacheSchemaObject{name: tc.object}
				if tc.object == "tjo_cache_expires" {
					o.indexOn = "tjo_cache"
				}
				has, err := c.schemaHas(context.Background(), db, o)
				if err != nil {
					t.Fatal(err)
				}
				if has != tc.wantObject {
					t.Errorf("%s exists: %v, want %v", tc.object, has, tc.wantObject)
				}
			})
		})
	}
}
