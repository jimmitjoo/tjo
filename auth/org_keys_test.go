package auth

import (
	"context"
	"database/sql"
	"testing"

	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/internal/sqlkeys/sqlkeystest"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

// On MySQL and MariaDB the membership keys were utf8mb4_bin, which ignores
// trailing spaces: "acct-1 " was taken for a member of an organization only
// "acct-1" had joined (#444).
func TestAccountsThatDifferOnlyInATrailingSpaceAreTwoMembers(t *testing.T) {
	eachOrgDatabase(t, func(t *testing.T, d authDB, store *SQLOrganizationStore, _ *sql.DB) {
		ctx := context.Background()
		if err := store.AddMember(ctx, &Membership{OrganizationID: "org-1", AccountID: "acct-1", Role: RoleOwner}); err != nil {
			t.Fatal(err)
		}
		if m, err := store.MembershipOf(ctx, "org-1", "acct-1 "); err != nil || m != nil {
			t.Fatalf("an account with a trailing space is a member: %+v (%v)", m, err)
		}
		if m, err := store.MembershipOf(ctx, "org-1 ", "acct-1"); err != nil || m != nil {
			t.Fatalf("an organization with a trailing space has the member: %+v (%v)", m, err)
		}
		if err := store.AddMember(ctx, &Membership{OrganizationID: "org-1", AccountID: "acct-1 ", Role: RoleMember}); err != nil {
			t.Fatal(err)
		}
		for account, want := range map[string]Role{"acct-1": RoleOwner, "acct-1 ": RoleMember} {
			if m, err := store.MembershipOf(ctx, "org-1", account); err != nil || m == nil || m.Role != want {
				t.Errorf("%q in org-1: %+v (%v), want role %q", account, m, err, want)
			}
		}
	})
}

// A memberships or invitations table made before #444, in utf8mb4_bin, gets
// the ALTER that converts it logged, never run.
func TestMigrateSaysHowToConvertOldOrganizationTables(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		if e.Kind != testdb.KindMySQL {
			t.Skip("collations are a MySQL and MariaDB matter")
		}
		dsn := e.DSN(t)
		db, err := sql.Open("mysql", dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		rows, err := sql.Open("mysql", testdb.MySQLRowsOnly(t, dsn))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rows.Close() })
		ctx := context.Background()
		sqlkeystest.CheckOldTables(t, db,
			func() error { return NewSQLOrganizationStore(db, DialectMySQL).Migrate(ctx) },
			func() error { return NewSQLOrganizationStore(rows, DialectMySQL).Migrate(ctx) },
			sqlkeys.Table{Name: "tjo_org_memberships", Columns: []sqlkeys.Column{
				{Name: "organization_id", Size: 191}, {Name: "account_id", Size: 191}, {Name: "role", Size: 64},
			}},
			sqlkeys.Table{Name: "tjo_org_invitations", Columns: []sqlkeys.Column{
				{Name: "organization_id", Size: 191}, {Name: "email", Size: 255}, {Name: "role", Size: 64}, {Name: "invited_by", Size: 191},
			}})
	})
}
