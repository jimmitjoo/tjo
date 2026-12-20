package auth

import (
	"context"
	"database/sql"
	"testing"

	"github.com/jimmitjoo/tjo/database"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

type eagerInvoice struct {
	ID         int64  `db:"id"`
	CustomerID int64  `db:"customer_id"`
	Org        string `db:"organization_id"`
}

type eagerCustomer struct {
	ID       int64
	Invoices []eagerInvoice
}

// An eager load through a builder scoped with ScopeTo stays in the
// organization, an OrWhere in the builder included (#393).
func TestEagerLoadThroughScopeToStaysScoped(t *testing.T) {
	scopeDatabases(t, func(t *testing.T, db *sql.DB, dialect database.Dialect, kind testdb.Kind) {
		db.Exec(`DROP TABLE IF EXISTS scope_eager_invoices`)
		if _, err := db.Exec(`CREATE TABLE scope_eager_invoices (id INTEGER PRIMARY KEY, customer_id INTEGER NOT NULL, organization_id VARCHAR(50) NOT NULL, status VARCHAR(20) NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Exec(`DROP TABLE IF EXISTS scope_eager_invoices`) })
		for _, r := range []string{
			`(1, 1, 'org-a', 'unpaid')`, `(2, 1, 'org-b', 'unpaid')`, `(3, 2, 'org-b', 'paid')`, `(4, 2, 'org-a', 'draft')`,
		} {
			if _, err := db.Exec(`INSERT INTO scope_eager_invoices (id, customer_id, organization_id, status) VALUES ` + r); err != nil {
				t.Fatal(err)
			}
		}
		ctx := WithOrganization(context.Background(), "org-a")
		qb, err := ScopeTo(ctx, database.NewQueryBuilder(db).WithDialect(dialect).Table("scope_eager_invoices").
			Where("status", "=", "unpaid").OrWhere("status", "=", "paid").OrWhere("status", "=", "draft").OrderBy("id", "ASC"), "organization_id")
		if err != nil {
			t.Fatal(err)
		}
		customers := []*eagerCustomer{{ID: 1}, {ID: 2}}
		err = database.LoadMany(ctx, qb, customers, "customer_id",
			func(c *eagerCustomer) int64 { return c.ID },
			func(i eagerInvoice) int64 { return i.CustomerID },
			func(c *eagerCustomer, is []eagerInvoice) { c.Invoices = is })
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range customers {
			for _, i := range c.Invoices {
				if i.Org != "org-a" {
					t.Errorf("customer %d got invoice %d of %s", c.ID, i.ID, i.Org)
				}
			}
		}
		if len(customers[0].Invoices) != 1 || len(customers[1].Invoices) != 1 {
			t.Errorf("invoices %+v %+v", customers[0].Invoices, customers[1].Invoices)
		}
	})
}
