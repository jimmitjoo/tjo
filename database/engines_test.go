package database

import (
	"context"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/internal/testdb"
)

// The driver swap from pgx v4 to v5 (#37) shipped against zero integration
// coverage: every test in this package ran on SQLite or on mocks, so nothing
// in the suite would have noticed if PostgreSQL had stopped working entirely.
// These run on every engine testdb.ForEach gives: SQLite always, and each
// server where its TJO_TEST_*_DSN is set, as CI sets them.

// pgx/v5/stdlib must keep registering under the same "pgx" name v4 used, and
// the other drivers under theirs. OpenDB and five other call sites dispatch
// on that string, so a rename would break a database without breaking the
// build.
func TestEachDriverIsRegisteredUnderItsName(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		var one int
		if err := e.Open(t).QueryRow("SELECT 1").Scan(&one); err != nil {
			t.Fatalf("SELECT 1: %v", err)
		}
		if one != 1 {
			t.Fatalf("SELECT 1 returned %d", one)
		}
	})
}

// PostgreSQL's wire protocol accepts only $1, $2, ... placeholders, which is
// why DialectDollar exists; the others take ?. Placeholder rewriting is the
// part of a driver migration that fails silently rather than loudly.
func TestQueryBuilderPlaceholdersOnEveryDatabase(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db, dialect := e.Open(t), qbDialect(e.Kind)
		if _, err := db.Exec(`CREATE TABLE tjo_qb_widgets (id ` + autoID(e.Kind) + `, name VARCHAR(50) NOT NULL, qty INT NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		insert := dialect.rebind(`INSERT INTO tjo_qb_widgets (name, qty) VALUES (?, ?)`)
		for _, r := range []struct {
			name string
			qty  int
		}{{"alpha", 1}, {"beta", 5}, {"gamma", 9}} {
			if _, err := db.Exec(insert, r.name, r.qty); err != nil {
				t.Fatal(err)
			}
		}

		rows, err := NewQueryBuilder(db).
			WithDialect(dialect).
			Table("tjo_qb_widgets").
			Where("qty", ">", 1).
			OrderBy("qty", "asc").
			Get(context.Background())
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		defer rows.Close()

		var names []string
		for rows.Next() {
			var id, qty int
			var name string
			if err := rows.Scan(&id, &name, &qty); err != nil {
				t.Fatal(err)
			}
			names = append(names, name)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}

		if len(names) != 2 || names[0] != "beta" || names[1] != "gamma" {
			t.Fatalf("got %v, want [beta gamma]", names)
		}
	})
}

// The PostgreSQL drivers do not implement LastInsertId, so InsertGetID has to
// get the id from RETURNING there, and from LastInsertId elsewhere. Generated
// models create users through it; a missing RETURNING is a registration that
// writes the row and then reports failure.
func TestInsertGetIDAndScanOnEveryDatabase(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db, ctx := e.Open(t), context.Background()
		if _, err := db.Exec(`CREATE TABLE tjo_qb_gadgets (id ` + autoID(e.Kind) + `, name VARCHAR(50) NOT NULL, note TEXT, created_at TIMESTAMP NULL)`); err != nil {
			t.Fatal(err)
		}

		type gadget struct {
			ID        int64     `db:"id,omitempty"`
			Name      string    `db:"name"`
			Note      string    `db:"note"`
			CreatedAt time.Time `db:"created_at"`
		}

		qb := func() *QueryBuilder {
			return NewQueryBuilder(db).WithDialect(qbDialect(e.Kind)).Table("tjo_qb_gadgets")
		}

		at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		for i, name := range []string{"first", "second"} {
			id, err := qb().InsertGetID(ctx, Values(gadget{Name: name, CreatedAt: at}))
			if err != nil {
				t.Fatalf("InsertGetID: %v", err)
			}
			if id != int64(i+1) {
				t.Fatalf("InsertGetID returned %d, want %d", id, i+1)
			}
		}
		if _, err := db.Exec(`UPDATE tjo_qb_gadgets SET note = NULL`); err != nil {
			t.Fatal(err)
		}

		got, err := All[gadget](ctx, qb().OrderBy("id", "ASC"))
		if err != nil {
			t.Fatalf("All: %v", err)
		}
		if len(got) != 2 || got[1].Name != "second" || got[1].Note != "" || !got[1].CreatedAt.Equal(at) {
			t.Fatalf("got %+v", got)
		}

		one, err := One[*gadget](ctx, qb().Where("name", "=", "first"))
		if err != nil || one.ID != 1 {
			t.Fatalf("One: %+v, %v", one, err)
		}
	})
}
