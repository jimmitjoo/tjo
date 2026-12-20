package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/clock"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

// eachOrgDatabase runs fn on every engine testdb.ForEach gives, with a
// migrated SQLOrganizationStore on a database of the test's own.
func eachOrgDatabase(t *testing.T, fn func(t *testing.T, d authDB, store *SQLOrganizationStore, db *sql.DB)) {
	t.Helper()
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		db := d.open(t, 0)
		store := NewSQLOrganizationStore(db, d.dialect)
		if err := store.Migrate(context.Background()); err != nil {
			t.Fatalf("Migrate %s: %v", d.Name, err)
		}
		fn(t, d, store, db)
	})
}

func TestSQLOrganizationStoreAcceptInvitation(t *testing.T) {
	eachOrgDatabase(t, func(t *testing.T, d authDB, store *SQLOrganizationStore, db *sql.DB) {
		base := time.Date(2026, 12, 19, 12, 0, 0, 123456000, time.UTC)
		ctx := clock.With(context.Background(), func() time.Time { return base })

		t.Run("wrong email does not burn invitation", func(t *testing.T) {
			inv, err := NewInvitation("org-1", "Invited@Example.com", RoleAdmin, "owner-1", time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			inv.Expiry = base.Add(time.Hour)
			if err := store.SaveInvitation(ctx, inv); err != nil {
				t.Fatalf("SaveInvitation: %v", err)
			}

			if _, err := AcceptInvitation(ctx, store, inv.PlainText, "u-wrong", "intruder@example.com"); !errors.Is(err, ErrInvitationInvalid) {
				t.Fatalf("wrong email err = %v, want ErrInvitationInvalid", err)
			}
			if m, err := store.MembershipOf(ctx, "org-1", "u-wrong"); err != nil || m != nil {
				t.Fatalf("wrong email created membership: %+v, err=%v", m, err)
			}

			// Invited user can still accept afterward (case + whitespace normalized).
			m, err := AcceptInvitation(ctx, store, inv.PlainText, "u-right", "  INVITED@example.com ")
			if err != nil {
				t.Fatalf("invited user failed after wrong-email attempt: %v", err)
			}
			if m.OrganizationID != "org-1" || m.AccountID != "u-right" || m.Role != RoleAdmin {
				t.Errorf("unexpected membership: %+v", m)
			}
			if !m.JoinedAt.Equal(base) {
				t.Errorf("JoinedAt = %v, want %v", m.JoinedAt, base)
			}

			// Second click by same or another user fails (single-use).
			if _, err := AcceptInvitation(ctx, store, inv.PlainText, "u-right2", "invited@example.com"); !errors.Is(err, ErrInvitationInvalid) {
				t.Errorf("reuse err = %v, want ErrInvitationInvalid", err)
			}
		})

		t.Run("expired invitation is refused", func(t *testing.T) {
			inv, err := NewInvitation("org-exp", "exp@example.com", RoleMember, "owner-1", time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			inv.Expiry = base.Add(500 * time.Microsecond)
			if err := store.SaveInvitation(ctx, inv); err != nil {
				t.Fatal(err)
			}

			// At exact expiry (now == expiry, not strictly before) -> refused.
			atExpiry := clock.With(context.Background(), func() time.Time { return inv.Expiry })
			if _, err := AcceptInvitation(atExpiry, store, inv.PlainText, "u-exp", "exp@example.com"); !errors.Is(err, ErrInvitationInvalid) {
				t.Fatalf("at expiry err = %v, want ErrInvitationInvalid", err)
			}
		})

		t.Run("existing sole owner accepting member invitation stays owner", func(t *testing.T) {
			joined := base.Add(-24 * time.Hour)
			if err := store.AddMember(ctx, &Membership{
				OrganizationID: "org-owner",
				AccountID:      "u-owner",
				Role:           RoleOwner,
				JoinedAt:       joined,
			}); err != nil {
				t.Fatalf("AddMember: %v", err)
			}

			inv, err := NewInvitation("org-owner", "owner@example.com", RoleMember, "u-owner", time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			inv.Expiry = base.Add(time.Hour)
			if err := store.SaveInvitation(ctx, inv); err != nil {
				t.Fatal(err)
			}

			m, err := AcceptInvitation(ctx, store, inv.PlainText, "u-owner", "owner@example.com")
			if err != nil {
				t.Fatalf("AcceptInvitation: %v", err)
			}
			if m.Role != RoleOwner {
				t.Errorf("role = %q, want %q (owner must not be demoted)", m.Role, RoleOwner)
			}
			if !m.JoinedAt.Equal(joined) {
				t.Errorf("JoinedAt = %v, want original %v", m.JoinedAt, joined)
			}
			if owners, err := store.CountOwners(ctx, "org-owner"); err != nil || owners != 1 {
				t.Errorf("CountOwners = %d, err=%v; want 1", owners, err)
			}
			// Invitation itself is consumed.
			if _, err := AcceptInvitation(ctx, store, inv.PlainText, "u-owner", "owner@example.com"); !errors.Is(err, ErrInvitationInvalid) {
				t.Errorf("second accept err = %v, want ErrInvitationInvalid", err)
			}
		})

		t.Run("concurrent accepts allow exactly one winner", func(t *testing.T) {
			inv, err := NewInvitation("org-race", "race@example.com", RoleMember, "owner-1", time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			inv.Expiry = base.Add(time.Hour)
			if err := store.SaveInvitation(ctx, inv); err != nil {
				t.Fatal(err)
			}

			const workers = 6
			start := make(chan struct{})
			var (
				wins     atomic.Int32
				invalids atomic.Int32
				otherErr []string
				mu       sync.Mutex
				wg       sync.WaitGroup
			)
			for i := 0; i < workers; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					_, err := AcceptInvitation(ctx, store, inv.PlainText, "u-race-"+string(rune('a'+idx)), "race@example.com")
					switch {
					case err == nil:
						wins.Add(1)
					case errors.Is(err, ErrInvitationInvalid):
						invalids.Add(1)
					default:
						mu.Lock()
						otherErr = append(otherErr, err.Error())
						mu.Unlock()
					}
				}(i)
			}
			close(start)
			wg.Wait()

			if len(otherErr) > 0 {
				t.Fatalf("unexpected concurrent errors: %v", otherErr)
			}
			if wins.Load() != 1 || invalids.Load() != workers-1 {
				t.Fatalf("wins=%d invalids=%d; want wins=1 invalids=%d", wins.Load(), invalids.Load(), workers-1)
			}
		})

		t.Run("failed membership insert rolls back invitation claim", func(t *testing.T) {
			inv, err := NewInvitation("org-rb", "rb@example.com", RoleMember, "owner-1", time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			inv.Expiry = base.Add(time.Hour)
			if err := store.SaveInvitation(ctx, inv); err != nil {
				t.Fatal(err)
			}

			dropTrigger := installMembershipInsertFailTrigger(t, db, d.dialect, store.membershipsTable, "u-fail-once")
			_, err = AcceptInvitation(ctx, store, inv.PlainText, "u-fail-once", "rb@example.com")
			dropTrigger()

			if err == nil {
				t.Fatal("expected membership insert trigger failure, got nil")
			}
			if errors.Is(err, ErrInvitationInvalid) {
				t.Fatalf("storage failure was masked as ErrInvitationInvalid: %v", err)
			}

			// Because claim + insert share one transaction, the invitation must
			// remain unspent and succeed on retry.
			m, err := AcceptInvitation(ctx, store, inv.PlainText, "u-fail-once", "rb@example.com")
			if err != nil {
				t.Fatalf("retry after rolled-back membership insert failed: %v", err)
			}
			if m.AccountID != "u-fail-once" || m.Role != RoleMember {
				t.Errorf("unexpected membership on retry: %+v", m)
			}
		})
	})
}

func TestSQLOrganizationStoreRemoveMemberConcurrent(t *testing.T) {
	eachOrgDatabase(t, func(t *testing.T, d authDB, store *SQLOrganizationStore, db *sql.DB) {
		ctx := context.Background()

		t.Run("single owner, non-member, and non-owner", func(t *testing.T) {
			orgID := "org-basic"
			if err := store.AddMember(ctx, &Membership{OrganizationID: orgID, AccountID: "owner-1", Role: RoleOwner}); err != nil {
				t.Fatal(err)
			}
			if err := store.AddMember(ctx, &Membership{OrganizationID: orgID, AccountID: "member-1", Role: RoleMember}); err != nil {
				t.Fatal(err)
			}

			if err := RemoveMember(ctx, store, orgID, "owner-1"); !errors.Is(err, ErrLastOwner) {
				t.Fatalf("RemoveMember(last owner) = %v, want ErrLastOwner", err)
			}
			if err := RemoveMember(ctx, store, orgID, "stranger"); !errors.Is(err, ErrNotAMember) {
				t.Fatalf("RemoveMember(stranger) = %v, want ErrNotAMember", err)
			}
			if err := RemoveMember(ctx, store, orgID, "member-1"); err != nil {
				t.Fatalf("RemoveMember(member) = %v, want nil", err)
			}
			if err := RemoveMember(ctx, store, orgID, "member-1"); !errors.Is(err, ErrNotAMember) {
				t.Fatalf("second RemoveMember(member) = %v, want ErrNotAMember", err)
			}
			if owners, err := store.CountOwners(ctx, orgID); err != nil || owners != 1 {
				t.Fatalf("CountOwners = %d (err=%v), want 1", owners, err)
			}
		})

		t.Run("two owners removed concurrently", func(t *testing.T) {
			// Repeat across 20 rounds so the two goroutines reliably overlap on
			// real databases without any sleeps.
			for round := range 20 {
				orgID := fmt.Sprintf("org-race-%d", round)
				if err := store.AddMember(ctx, &Membership{OrganizationID: orgID, AccountID: "o1", Role: RoleOwner}); err != nil {
					t.Fatalf("round %d add o1: %v", round, err)
				}
				if err := store.AddMember(ctx, &Membership{OrganizationID: orgID, AccountID: "o2", Role: RoleOwner}); err != nil {
					t.Fatalf("round %d add o2: %v", round, err)
				}

				start := make(chan struct{})
				errs := make([]error, 2)
				var wg sync.WaitGroup
				for i, id := range []string{"o1", "o2"} {
					wg.Add(1)
					go func(idx int, accountID string) {
						defer wg.Done()
						<-start
						errs[idx] = RemoveMember(ctx, store, orgID, accountID)
					}(i, id)
				}
				close(start)
				wg.Wait()

				var succeeded, lastOwner int
				for _, err := range errs {
					switch {
					case err == nil:
						succeeded++
					case errors.Is(err, ErrLastOwner):
						lastOwner++
					default:
						t.Fatalf("round %d unexpected error: %v", round, err)
					}
				}
				if succeeded != 1 || lastOwner != 1 {
					t.Fatalf("round %d: succeeded=%d, lastOwner=%d (errs=%v); want 1 and 1", round, succeeded, lastOwner, errs)
				}
				owners, err := store.CountOwners(ctx, orgID)
				if err != nil {
					t.Fatalf("round %d CountOwners: %v", round, err)
				}
				if owners != 1 {
					t.Fatalf("round %d: CountOwners = %d after concurrent removal of both owners (errs=%v); want 1", round, owners, errs)
				}
			}
		})

		t.Run("five owners removed concurrently", func(t *testing.T) {
			const n = 5
			orgID := "org-five-owners"
			ids := make([]string, n)
			for i := range n {
				ids[i] = fmt.Sprintf("o%d", i+1)
				if err := store.AddMember(ctx, &Membership{OrganizationID: orgID, AccountID: ids[i], Role: RoleOwner}); err != nil {
					t.Fatalf("add %s: %v", ids[i], err)
				}
			}

			start := make(chan struct{})
			errs := make([]error, n)
			var wg sync.WaitGroup
			for i, id := range ids {
				wg.Add(1)
				go func(idx int, accountID string) {
					defer wg.Done()
					<-start
					errs[idx] = RemoveMember(ctx, store, orgID, accountID)
				}(i, id)
			}
			close(start)
			wg.Wait()

			var succeeded, lastOwner int
			for _, err := range errs {
				switch {
				case err == nil:
					succeeded++
				case errors.Is(err, ErrLastOwner):
					lastOwner++
				default:
					t.Fatalf("unexpected error: %v", err)
				}
			}
			if succeeded != n-1 || lastOwner != 1 {
				t.Fatalf("succeeded=%d, lastOwner=%d (errs=%v); want %d and 1", succeeded, lastOwner, errs, n-1)
			}
			if owners, err := store.CountOwners(ctx, orgID); err != nil || owners != 1 {
				t.Fatalf("CountOwners = %d (err=%v); want 1", owners, err)
			}
		})

		t.Run("same owner removed twice concurrently", func(t *testing.T) {
			orgID := "org-dup-remove"
			if err := store.AddMember(ctx, &Membership{OrganizationID: orgID, AccountID: "o1", Role: RoleOwner}); err != nil {
				t.Fatal(err)
			}
			if err := store.AddMember(ctx, &Membership{OrganizationID: orgID, AccountID: "o2", Role: RoleOwner}); err != nil {
				t.Fatal(err)
			}

			start := make(chan struct{})
			errs := make([]error, 2)
			var wg sync.WaitGroup
			for i := range 2 {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					errs[idx] = RemoveMember(ctx, store, orgID, "o1")
				}(i)
			}
			close(start)
			wg.Wait()

			var succeeded, notMember int
			for _, err := range errs {
				switch {
				case err == nil:
					succeeded++
				case errors.Is(err, ErrNotAMember):
					notMember++
				default:
					t.Fatalf("unexpected error: %v", err)
				}
			}
			if succeeded != 1 || notMember != 1 {
				t.Fatalf("succeeded=%d, notMember=%d (errs=%v); want 1 and 1", succeeded, notMember, errs)
			}
			if owners, err := store.CountOwners(ctx, orgID); err != nil || owners != 1 {
				t.Fatalf("CountOwners = %d (err=%v); want 1", owners, err)
			}
		})

		t.Run("non-owner and sole owner removed concurrently", func(t *testing.T) {
			orgID := "org-member-and-owner"
			if err := store.AddMember(ctx, &Membership{OrganizationID: orgID, AccountID: "a-member", Role: RoleMember}); err != nil {
				t.Fatal(err)
			}
			if err := store.AddMember(ctx, &Membership{OrganizationID: orgID, AccountID: "o-sole", Role: RoleOwner}); err != nil {
				t.Fatal(err)
			}

			start := make(chan struct{})
			var memberErr, ownerErr error
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				memberErr = RemoveMember(ctx, store, orgID, "a-member")
			}()
			go func() {
				defer wg.Done()
				<-start
				ownerErr = RemoveMember(ctx, store, orgID, "o-sole")
			}()
			close(start)
			wg.Wait()

			if memberErr != nil {
				t.Errorf("RemoveMember(non-owner) = %v, want nil", memberErr)
			}
			if !errors.Is(ownerErr, ErrLastOwner) {
				t.Errorf("RemoveMember(sole owner) = %v, want ErrLastOwner", ownerErr)
			}
			if owners, err := store.CountOwners(ctx, orgID); err != nil || owners != 1 {
				t.Fatalf("CountOwners = %d (err=%v); want 1", owners, err)
			}
		})
	})
}

// installMembershipInsertFailTrigger installs a temporary BEFORE INSERT trigger
// that aborts inserts for sentinelAccountID, returning a cleanup function that
// drops the trigger.
func installMembershipInsertFailTrigger(t *testing.T, db *sql.DB, dialect Dialect, table, sentinelAccountID string) func() {
	t.Helper()
	switch dialect {
	case DialectPostgres:
		if _, err := db.Exec(`
			CREATE OR REPLACE FUNCTION fail_org_mem_insert() RETURNS trigger AS $$
			BEGIN
				IF NEW.account_id = '` + sentinelAccountID + `' THEN
					RAISE EXCEPTION 'injected membership insert failure';
				END IF;
				RETURN NEW;
			END;
			$$ LANGUAGE plpgsql;
			CREATE TRIGGER trig_fail_org_mem BEFORE INSERT ON ` + table + `
			FOR EACH ROW EXECUTE FUNCTION fail_org_mem_insert();
		`); err != nil {
			t.Fatalf("install postgres trigger: %v", err)
		}
		return func() {
			_, _ = db.Exec(`DROP TRIGGER IF EXISTS trig_fail_org_mem ON ` + table + `; DROP FUNCTION IF EXISTS fail_org_mem_insert();`)
		}
	case DialectMySQL:
		if _, err := db.Exec(`
			CREATE TRIGGER trig_fail_org_mem BEFORE INSERT ON ` + table + `
			FOR EACH ROW
			BEGIN
				IF NEW.account_id = '` + sentinelAccountID + `' THEN
					SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'injected membership insert failure';
				END IF;
			END
		`); err != nil {
			t.Fatalf("install mysql trigger: %v", err)
		}
		return func() {
			_, _ = db.Exec(`DROP TRIGGER IF EXISTS trig_fail_org_mem`)
		}
	default:
		if _, err := db.Exec(`
			CREATE TRIGGER trig_fail_org_mem BEFORE INSERT ON ` + table + `
			WHEN NEW.account_id = '` + sentinelAccountID + `'
			BEGIN
				SELECT RAISE(ABORT, 'injected membership insert failure');
			END;
		`); err != nil {
			t.Fatalf("install sqlite trigger: %v", err)
		}
		return func() {
			_, _ = db.Exec(`DROP TRIGGER IF EXISTS trig_fail_org_mem`)
		}
	}
}

// TestSQLOrganizationStoreMigrateRowsOnlyPostgresRole verifies a production
// role without CREATE privilege boots cleanly once the tables and indexes exist.
func TestSQLOrganizationStoreMigrateRowsOnlyPostgresRole(t *testing.T) {
	raw := os.Getenv("TJO_TEST_POSTGRES_DSN")
	if raw == "" {
		t.Skip("TJO_TEST_POSTGRES_DSN is not set")
	}
	adminDSN := testdb.Postgres(t, raw)
	adminDB, err := sql.Open("pgx", adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminDB.Close() })

	ctx := context.Background()
	adminStore := NewSQLOrganizationStore(adminDB, DialectPostgres)
	if err := adminStore.Migrate(ctx); err != nil {
		t.Fatalf("admin Migrate: %v", err)
	}

	role, roleDSN := testdb.PostgresRole(t, adminDSN)
	if _, err := adminDB.ExecContext(ctx, `GRANT SELECT, INSERT, UPDATE, DELETE ON tjo_org_memberships, tjo_org_invitations TO `+role); err != nil {
		t.Fatalf("grant rows: %v", err)
	}

	appDB, err := sql.Open("pgx", roleDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = appDB.Close() })

	appStore := NewSQLOrganizationStore(appDB, DialectPostgres)
	if err := appStore.Migrate(ctx); err != nil {
		t.Fatalf("rows-only Migrate failed: %v", err)
	}

	// Verify the rows-only role can run the full invitation lifecycle.
	inv, err := NewInvitation("org-ro", "ro@example.com", RoleMember, "owner", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := appStore.SaveInvitation(ctx, inv); err != nil {
		t.Fatalf("SaveInvitation as rows-only role: %v", err)
	}
	if _, err := AcceptInvitation(ctx, appStore, inv.PlainText, "u-ro", "ro@example.com"); err != nil {
		t.Fatalf("AcceptInvitation as rows-only role: %v", err)
	}
	list, err := appStore.MembershipsFor(ctx, "u-ro")
	if err != nil || len(list) != 1 || !strings.EqualFold(list[0].OrganizationID, "org-ro") {
		t.Fatalf("MembershipsFor = %+v, err=%v", list, err)
	}
}
