package gdpr_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/auth"
	"github.com/jimmitjoo/tjo/gdpr"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

func authDialect(k testdb.Kind) auth.Dialect {
	switch k {
	case testdb.KindPostgres:
		return auth.DialectPostgres
	case testdb.KindMySQL:
		return auth.DialectMySQL
	}
	return auth.DialectSQLite
}

type authFixture struct {
	db     *sql.DB
	pg     bool
	stores gdpr.AuthStores
	ada    gdpr.Subject
}

// withAuthStores migrates every store of package auth and gives ada ("7")
// and grace ("8") one of everything; ada also invited bob, and grace
// invited ada.
func withAuthStores(t *testing.T, fn func(t *testing.T, f authFixture)) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		d := authDialect(e.Kind)
		ctx := context.Background()
		s := gdpr.AuthStores{
			Resets:     auth.NewSQLResetStore(db, d),
			Identities: auth.NewSQLIdentityStore(db, d),
			Orgs:       auth.NewSQLOrganizationStore(db, d),
			Passkeys:   auth.NewSQLPasskeyStore(db, d),
		}
		for _, m := range []interface{ Migrate(context.Context) error }{s.Resets, s.Identities, s.Orgs, s.Passkeys} {
			if err := m.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
		}
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		for _, who := range []string{"7", "8"} {
			tok, err := auth.NewResetToken(who, auth.PurposePasswordReset, time.Hour)
			must(err)
			must(s.Resets.Save(ctx, tok))
			must(s.Identities.LinkIdentity(ctx, who, &auth.Identity{Provider: "github", Subject: "gh-" + who, Email: who + "@example.com"}))
			key, err := auth.EncodePasskey([]byte("cred-"+who), map[string]string{"public_key": "pk-" + who}, []string{"internal"})
			must(err)
			must(s.Passkeys.AddPasskey(ctx, who, key, "laptop"))
			// Both own org-shared; only one may leave it.
			must(s.Orgs.AddMember(ctx, &auth.Membership{OrganizationID: "org-shared", AccountID: who, Role: auth.RoleOwner, JoinedAt: time.Now()}))
		}
		for _, inv := range []struct{ email, by string }{{"ada@example.com", "8"}, {"bob@example.com", "7"}} {
			i, err := auth.NewInvitation("org-shared", inv.email, auth.RoleMember, inv.by, time.Hour)
			must(err)
			must(s.Orgs.SaveInvitation(ctx, i))
		}
		fn(t, authFixture{db: db, pg: e.Kind == testdb.KindPostgres, stores: s, ada: gdpr.Subject{ID: "7", Email: "ada@example.com"}})
	})
}

// The export holds what auth knows about the subject, and no credential.
func TestAuthExportsTheAccountWithoutCredentials(t *testing.T) {
	withAuthStores(t, func(t *testing.T, f authFixture) {
		src, err := gdpr.Auth(f.stores)
		if err != nil {
			t.Fatal(err)
		}
		got, err := src.Export(context.Background(), f.ada)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(got)
		for _, want := range []string{`"gh-7"`, `"Y3JlZC03"`, `"org-shared"`, `"bob@example.com"`, `"ada@example.com"`} {
			if !strings.Contains(string(b), want) {
				t.Errorf("export lacks %s: %s", want, b)
			}
		}
		for _, never := range []string{"gh-8", "v=1$", "hash", "Hash", "PlainText", "token"} {
			if strings.Contains(string(b), never) {
				t.Errorf("export holds %q: %s", never, b)
			}
		}
	})
}

// The erasure leaves nothing of the subject in auth's stores and nothing of
// anyone else's gone; the invitation the subject sent stays, without them.
func TestAuthErasesTheAccount(t *testing.T) {
	withAuthStores(t, func(t *testing.T, f authFixture) {
		ctx := context.Background()
		src, _ := gdpr.Auth(f.stores)
		for range 2 { // idempotent
			if err := src.Erase(ctx, f.ada); err != nil {
				t.Fatal(err)
			}
		}
		s := f.stores
		if ids, _ := s.Identities.IdentitiesFor(ctx, "7"); len(ids) != 0 {
			t.Errorf("identities left: %+v", ids)
		}
		if keys, _ := s.Passkeys.PasskeysFor(ctx, "7"); len(keys) != 0 {
			t.Errorf("passkeys left: %+v", keys)
		}
		if ms, _ := s.Orgs.MembershipsFor(ctx, "7"); len(ms) != 0 {
			t.Errorf("memberships left: %+v", ms)
		}
		if invs, _ := s.Orgs.InvitationsInvolving(ctx, "7", "ada@example.com"); len(invs) != 0 {
			t.Errorf("invitations left: %+v", invs)
		}
		if invs, _ := s.Orgs.InvitationsInvolving(ctx, "erased", "bob@example.com"); len(invs) != 1 || invs[0].InvitedBy != "erased" {
			t.Errorf("the invitation ada sent: %+v; want it kept, sent by the pseudonym", invs)
		}
		for who, want := range map[string]int{"7": 0, "8": 1} {
			q := `SELECT COUNT(*) FROM tjo_reset_tokens WHERE user_id = ?`
			if f.pg {
				q = strings.Replace(q, "?", "$1", 1)
			}
			var n int
			if err := f.db.QueryRow(q, who).Scan(&n); err != nil || n != want {
				t.Errorf("reset tokens of %s: %d (%v), want %d", who, n, err, want)
			}
		}
		if ids, _ := s.Identities.IdentitiesFor(ctx, "8"); len(ids) != 1 {
			t.Errorf("grace's identities: %+v", ids)
		}
		if keys, _ := s.Passkeys.PasskeysFor(ctx, "8"); len(keys) != 1 {
			t.Errorf("grace's passkeys: %+v", keys)
		}
		if ms, _ := s.Orgs.MembershipsFor(ctx, "8"); len(ms) != 1 {
			t.Errorf("grace's memberships: %+v", ms)
		}
	})
}

// The last owner of an organization is not removed: the erasure says so,
// with the organization, and erases the rest; once the organization is
// handed over, the retry finishes.
func TestAuthKeepsTheLastOwnerUntilTheOrganizationIsHandedOver(t *testing.T) {
	withAuthStores(t, func(t *testing.T, f authFixture) {
		ctx := context.Background()
		s := f.stores
		if err := s.Orgs.AddMember(ctx, &auth.Membership{OrganizationID: "org-ada", AccountID: "7", Role: auth.RoleOwner, JoinedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		src, _ := gdpr.Auth(s)
		err := src.Erase(ctx, f.ada)
		if !errors.Is(err, auth.ErrLastOwner) || !strings.Contains(err.Error(), "org-ada") {
			t.Fatalf("Erase = %v, want ErrLastOwner naming org-ada", err)
		}
		if ids, _ := s.Identities.IdentitiesFor(ctx, "7"); len(ids) != 0 {
			t.Error("the rest was not erased")
		}

		if err := s.Orgs.AddMember(ctx, &auth.Membership{OrganizationID: "org-ada", AccountID: "8", Role: auth.RoleOwner, JoinedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := src.Erase(ctx, f.ada); err != nil {
			t.Fatalf("the retry after the hand-over: %v", err)
		}
		if ms, _ := s.Orgs.MembershipsFor(ctx, "7"); len(ms) != 0 {
			t.Errorf("memberships left: %+v", ms)
		}
	})
}

func TestAuthNeedsAStore(t *testing.T) {
	if _, err := gdpr.Auth(gdpr.AuthStores{}); err == nil {
		t.Error("Auth accepted no stores")
	}
}
