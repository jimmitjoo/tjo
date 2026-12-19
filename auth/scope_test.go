package auth

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jimmitjoo/tjo/database"
	_ "modernc.org/sqlite"
)

func TestOrganizationFromContext(t *testing.T) {
	if _, err := OrganizationFrom(context.Background()); !errors.Is(err, ErrNoActiveOrganization) {
		t.Errorf("a bare context returned %v", err)
	}

	ctx := WithOrganization(context.Background(), "org-1")
	got, err := OrganizationFrom(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got != "org-1" {
		t.Errorf("got %q", got)
	}

	// An empty value must not count as an active organization, or setting it
	// from an empty session field silently unscopes every query.
	if _, err := OrganizationFrom(WithOrganization(context.Background(), "")); !errors.Is(err, ErrNoActiveOrganization) {
		t.Error("an empty organization id was treated as active")
	}
}

// The tenancy boundary is a WHERE clause, so the test has to be a real query
// against a real database. A mock that records the call proves the helper was
// invoked, not that the rows are actually separated.
func TestScopeToSeparatesTenantsInSQL(t *testing.T) {
	run := func(t *testing.T, db *sql.DB, dialect database.Dialect, name string) {
		t.Helper()
		ctx := context.Background()

		db.Exec(`DROP TABLE IF EXISTS invoices`)
		if _, err := db.Exec(`CREATE TABLE invoices (id ` + scopeIDType(name) + `, organization_id VARCHAR(50) NOT NULL, amount INT NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Exec(`DROP TABLE IF EXISTS invoices`) })

		for _, r := range []struct {
			org    string
			amount int
		}{{"org-a", 100}, {"org-a", 200}, {"org-b", 999}} {
			if _, err := db.Exec(rebindFor(dialect, `INSERT INTO invoices (organization_id, amount) VALUES (?, ?)`), r.org, r.amount); err != nil {
				t.Fatal(err)
			}
		}

		qb, err := ScopeTo(WithOrganization(ctx, "org-a"),
			database.NewQueryBuilder(db).WithDialect(dialect).Table("invoices"), "organization_id")
		if err != nil {
			t.Fatal(err)
		}

		rows, err := qb.Get(ctx)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		defer rows.Close()

		var seen []int
		for rows.Next() {
			var id, amount int
			var org string
			if err := rows.Scan(&id, &org, &amount); err != nil {
				t.Fatal(err)
			}
			if org != "org-a" {
				t.Errorf("a row belonging to %q crossed the tenancy boundary", org)
			}
			seen = append(seen, amount)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}

		if len(seen) != 2 {
			t.Fatalf("got %d rows, want 2 -- org-b's invoice is visible", len(seen))
		}
		for _, amount := range seen {
			if amount == 999 {
				t.Error("org-b's invoice was returned to org-a")
			}
		}
	}

	scopeDatabases(t, run)
}

// The scope is the tenancy boundary, so nothing chained after it may widen
// it. An OrWhere used to: the builder joined its conditions flat, and
// "organization_id = ? AND status = ? OR status = ?" is read as
// "(organization_id = ? AND status = ?) OR status = ?", so org-a's query
// returned org-b's unpaid invoices and org-a's delete and update reached
// org-b's rows (#315).
func TestScopeToSurvivesOrWhere(t *testing.T) {
	scopeDatabases(t, func(t *testing.T, db *sql.DB, dialect database.Dialect, name string) {
		db.Exec(`DROP TABLE IF EXISTS scope_invoices`)
		if _, err := db.Exec(`CREATE TABLE scope_invoices (id ` + scopeIDType(name) + `, organization_id VARCHAR(50) NOT NULL, status VARCHAR(20) NOT NULL, note VARCHAR(20))`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Exec(`DROP TABLE IF EXISTS scope_invoices`) })
		seed := func(t *testing.T) {
			t.Helper()
			db.Exec(`DELETE FROM scope_invoices`)
			for _, r := range [][2]string{{"org-a", "draft"}, {"org-a", "unpaid"}, {"org-b", "unpaid"}, {"org-b", "draft"}, {"org-b", "paid"}} {
				if _, err := db.Exec(rebindFor(dialect, `INSERT INTO scope_invoices (organization_id, status) VALUES (?, ?)`), r[0], r[1]); err != nil {
					t.Fatal(err)
				}
			}
		}
		ctx := WithOrganization(context.Background(), "org-a")
		scoped := func(t *testing.T) *database.QueryBuilder {
			t.Helper()
			qb, err := ScopeTo(ctx, database.NewQueryBuilder(db).WithDialect(dialect).Table("scope_invoices"), "organization_id")
			if err != nil {
				t.Fatal(err)
			}
			return qb
		}
		orgB := func(t *testing.T, where string) int {
			t.Helper()
			var n int
			if err := db.QueryRow(`SELECT COUNT(*) FROM scope_invoices WHERE organization_id = 'org-b' AND ` + where).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		type invoice struct {
			ID     int    `db:"id"`
			Org    string `db:"organization_id"`
			Status string `db:"status"`
		}

		t.Run("All", func(t *testing.T) {
			seed(t)
			rows, err := database.All[invoice](ctx, scoped(t).Where("status", "=", "draft").OrWhere("status", "=", "unpaid"))
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				if r.Org != "org-a" {
					t.Errorf("a query scoped to org-a returned invoice %d of %s", r.ID, r.Org)
				}
			}
			if len(rows) != 2 {
				t.Errorf("got %d of org-a's 2 invoices", len(rows))
			}
		})

		t.Run("Count", func(t *testing.T) {
			seed(t)
			n, err := scoped(t).Where("status", "=", "draft").OrWhere("status", "=", "unpaid").OrWhere("status", "=", "paid").Count(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if n != 2 {
				t.Errorf("a count scoped to org-a counted %d rows, want 2", n)
			}
		})

		t.Run("Update", func(t *testing.T) {
			seed(t)
			if _, err := scoped(t).Where("status", "=", "draft").OrWhere("status", "=", "unpaid").
				Update(ctx, map[string]interface{}{"note": "touched"}); err != nil {
				t.Fatal(err)
			}
			if n := orgB(t, `note = 'touched'`); n != 0 {
				t.Errorf("an update scoped to org-a changed %d of org-b's invoices", n)
			}
		})

		t.Run("Delete", func(t *testing.T) {
			seed(t)
			if _, err := scoped(t).Where("status", "=", "draft").OrWhere("status", "=", "unpaid").Delete(ctx); err != nil {
				t.Fatal(err)
			}
			if n := orgB(t, `1 = 1`); n != 3 {
				t.Errorf("a delete scoped to org-a removed %d of org-b's 3 invoices", 3-n)
			}
			var left int
			db.QueryRow(`SELECT COUNT(*) FROM scope_invoices WHERE organization_id = 'org-a'`).Scan(&left)
			if left != 0 {
				t.Errorf("the delete left %d of org-a's 2 invoices", left)
			}
		})
	})
}

func rebindFor(d database.Dialect, q string) string {
	if d != database.DialectDollar {
		return q
	}
	out := ""
	n := 0
	for _, r := range q {
		if r == '?' {
			n++
			out += "$" + string(rune('0'+n))
			continue
		}
		out += string(r)
	}
	return out
}

// Scoping answers "which rows", not "may this person see them". An account with
// no membership still produces a valid scoped query; this is what makes it
// return nothing on purpose rather than by accident.
func TestMustBelongRejectsNonMembers(t *testing.T) {
	store := newOrgStore()
	ctx := WithOrganization(context.Background(), "org-1")

	store.AddMember(ctx, &Membership{OrganizationID: "org-1", AccountID: "member", Role: RoleMember})

	if _, err := MustBelong(ctx, store, "member"); err != nil {
		t.Errorf("a member was rejected: %v", err)
	}
	if _, err := MustBelong(ctx, store, "stranger"); !errors.Is(err, ErrNotAMember) {
		t.Errorf("a non-member passed: %v", err)
	}
	if _, err := MustBelong(context.Background(), store, "member"); !errors.Is(err, ErrNoActiveOrganization) {
		t.Errorf("no active organization returned %v", err)
	}
}

// scopeDatabases runs fn on SQLite and, when their DSNs are set, on
// PostgreSQL, MySQL and MariaDB. Scoping is SQL the four parse alike, which is
// exactly what has to be shown rather than assumed.
func scopeDatabases(t *testing.T, fn func(t *testing.T, db *sql.DB, dialect database.Dialect, name string)) {
	t.Helper()
	for _, c := range []struct{ name, env, driver string }{
		{"sqlite", "", "sqlite"},
		{"postgres", "TJO_TEST_POSTGRES_DSN", "pgx"},
		{"mysql", "TJO_TEST_MYSQL_DSN", "mysql"},
		{"mariadb", "TJO_TEST_MARIADB_DSN", "mysql"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dsn := filepath.Join(t.TempDir(), "scope.db")
			if c.env != "" {
				if dsn = os.Getenv(c.env); dsn == "" {
					t.Skip(c.env + " is not set")
				}
			}
			db, err := sql.Open(c.driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Ping(); err != nil {
				t.Fatalf("ping: %v", err)
			}
			t.Cleanup(func() { db.Close() })
			fn(t, db, database.DialectFor(c.name), c.name)
		})
	}
}

// scopeIDType is an auto-numbered primary key in each database's spelling.
func scopeIDType(name string) string {
	switch name {
	case "postgres":
		return "SERIAL PRIMARY KEY"
	case "mysql", "mariadb":
		return "INT AUTO_INCREMENT PRIMARY KEY"
	}
	return "INTEGER PRIMARY KEY"
}
