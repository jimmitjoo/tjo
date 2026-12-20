package auth

import (
	"context"
	"testing"
	"time"
)

// A data-access or erasure request about one account (GDPR articles 15 and
// 17) needs what the reset and organization stores hold about it.
func TestTheStoresAnswerForAnAccount(t *testing.T) {
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		db := d.open(t, 1)
		ctx := context.Background()
		resets := NewSQLResetStore(db, d.dialect)
		orgs := NewSQLOrganizationStore(db, d.dialect)
		if err := resets.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if err := orgs.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		for _, user := range []string{"7", "7", "8"} {
			tok, err := NewResetToken(user, PurposePasswordReset, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if err := resets.Save(ctx, tok); err != nil {
				t.Fatal(err)
			}
		}
		for _, inv := range []struct{ email, by string }{
			{"Ada@Example.com", "8"},   // to the subject
			{"bob@example.com", "7"},   // by the subject
			{"carol@example.com", "8"}, // neither
		} {
			i, err := NewInvitation("org1", inv.email, RoleMember, inv.by, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if err := orgs.SaveInvitation(ctx, i); err != nil {
				t.Fatal(err)
			}
		}

		got, err := orgs.InvitationsInvolving(ctx, "7", " ada@example.COM ")
		if err != nil || len(got) != 2 {
			t.Fatalf("InvitationsInvolving = %+v, %v; want the one to ada and the one by 7", got, err)
		}
		for _, inv := range got {
			if inv.PlainText != "" || len(inv.Hash) != 0 {
				t.Errorf("an invitation comes back with its secret: %+v", inv)
			}
		}

		for range 2 { // idempotent
			if err := resets.DeleteUser(ctx, "7"); err != nil {
				t.Fatal(err)
			}
			if err := orgs.ForgetInvitations(ctx, "7", "ada@example.com", "erased:r1"); err != nil {
				t.Fatal(err)
			}
		}
		count := func(q string, args ...any) int {
			var n int
			if err := db.QueryRow(testRebind(d.dialect, q), args...).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if n := count(`SELECT COUNT(*) FROM tjo_reset_tokens WHERE user_id = ?`, "7"); n != 0 {
			t.Errorf("%d reset tokens left for 7", n)
		}
		if n := count(`SELECT COUNT(*) FROM tjo_reset_tokens WHERE user_id = ?`, "8"); n != 1 {
			t.Errorf("someone else's reset tokens: %d, want 1", n)
		}
		if n := count(`SELECT COUNT(*) FROM tjo_org_invitations WHERE email = ?`, "ada@example.com"); n != 0 {
			t.Errorf("the invitation to the subject is left")
		}
		if n := count(`SELECT COUNT(*) FROM tjo_org_invitations WHERE invited_by = ?`, "erased:r1"); n != 1 {
			t.Errorf("the invitation by the subject is not kept under the pseudonym (%d)", n)
		}
		if left, _ := orgs.InvitationsInvolving(ctx, "7", "ada@example.com"); len(left) != 0 {
			t.Errorf("still involving the subject: %+v", left)
		}
		if n := count(`SELECT COUNT(*) FROM tjo_org_invitations`); n != 2 {
			t.Errorf("%d invitations left, want bob's and carol's", n)
		}
	})
}

func testRebind(d Dialect, q string) string {
	if d == DialectPostgres {
		return rebindPostgres(q)
	}
	return q
}

// An invitation sent by no one (by the system, or the CLI) has an empty
// invited_by. A request answered by email alone, for an invitee who never
// had an account, must neither return it nor rewrite it.
func TestInvitationsByEmailAloneLeaveTheSystemsAlone(t *testing.T) {
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		db := d.open(t, 1)
		ctx := context.Background()
		orgs := NewSQLOrganizationStore(db, d.dialect)
		resets := NewSQLResetStore(db, d.dialect)
		if err := orgs.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if err := resets.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		for _, inv := range []struct{ org, email string }{{"org1", "ada@example.com"}, {"org-other", "bob@example.com"}} {
			i, err := NewInvitation(inv.org, inv.email, RoleMember, "", time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if err := orgs.SaveInvitation(ctx, i); err != nil {
				t.Fatal(err)
			}
		}

		got, err := orgs.InvitationsInvolving(ctx, "", "ada@example.com")
		if err != nil || len(got) != 1 || got[0].Email != "ada@example.com" {
			t.Fatalf("InvitationsInvolving by email alone = %+v, %v; want ada's only", got, err)
		}
		for _, who := range []struct{ id, email string }{{"", ""}, {"7", ""}} {
			if got, err := orgs.InvitationsInvolving(ctx, who.id, who.email); err != nil || len(got) != 0 {
				t.Errorf("InvitationsInvolving(%q, %q) = %+v, %v; want none", who.id, who.email, got, err)
			}
		}

		if err := orgs.ForgetInvitations(ctx, "", "ada@example.com", "erased:r1"); err != nil {
			t.Fatal(err)
		}
		if err := orgs.ForgetInvitations(ctx, "", "", "erased:r1"); err != nil {
			t.Fatal(err)
		}
		var by string
		if err := db.QueryRow(testRebind(d.dialect, `SELECT invited_by FROM tjo_org_invitations WHERE email = ?`), "bob@example.com").Scan(&by); err != nil || by != "" {
			t.Errorf("the system's invitation to bob: invited_by = %q (%v), want it untouched", by, err)
		}
		if err := resets.DeleteUser(ctx, ""); err != nil {
			t.Errorf("DeleteUser of no one: %v", err)
		}
	})
}
