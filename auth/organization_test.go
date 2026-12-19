package auth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/clock"
)

type orgStore struct {
	mu          sync.Mutex
	members     map[string]*Membership // orgID + "/" + accountID
	invitations map[string]*Invitation // hex hash
	accepted    map[string]bool
	failInsert  error // when non-nil, simulates a membership write failure inside AcceptInvitation
}

func newOrgStore() *orgStore {
	return &orgStore{
		members:     map[string]*Membership{},
		invitations: map[string]*Invitation{},
		accepted:    map[string]bool{},
	}
}

func mk(orgID, accountID string) string { return orgID + "/" + accountID }

func (s *orgStore) MembershipOf(_ context.Context, orgID, accountID string) (*Membership, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.members[mk(orgID, accountID)]
	if !ok {
		return nil, nil
	}
	return m, nil
}

func (s *orgStore) MembershipsFor(_ context.Context, accountID string) ([]*Membership, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*Membership
	for _, m := range s.members {
		if m.AccountID == accountID {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *orgStore) AddMember(_ context.Context, m *Membership) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := mk(m.OrganizationID, m.AccountID)
	if _, exists := s.members[k]; !exists {
		cp := *m
		s.members[k] = &cp
	}
	return nil
}

func (s *orgStore) RemoveMemberUnlessLastOwner(_ context.Context, orgID, accountID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := mk(orgID, accountID)
	m, ok := s.members[k]
	if !ok {
		return ErrNotAMember
	}
	if m.Role == RoleOwner {
		owners := 0
		for _, member := range s.members {
			if member.OrganizationID == orgID && member.Role == RoleOwner {
				owners++
			}
		}
		if owners <= 1 {
			return ErrLastOwner
		}
	}
	delete(s.members, k)
	return nil
}

func (s *orgStore) SaveInvitation(_ context.Context, inv *Invitation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invitations[key(inv.Hash)] = &Invitation{
		Hash: inv.Hash, OrganizationID: inv.OrganizationID,
		Email: inv.Email, Role: inv.Role, InvitedBy: inv.InvitedBy, Expiry: inv.Expiry,
	}
	return nil
}

func (s *orgStore) AcceptInvitation(_ context.Context, hash []byte, accountID, email string, now time.Time) (*Membership, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key(hash)
	inv, ok := s.invitations[k]
	if !ok || s.accepted[k] || !now.Before(inv.Expiry) || !strings.EqualFold(strings.TrimSpace(email), inv.Email) {
		return nil, ErrInvitationInvalid
	}
	if s.failInsert != nil {
		return nil, s.failInsert
	}
	s.accepted[k] = true
	mkKey := mk(inv.OrganizationID, accountID)
	if existing, exists := s.members[mkKey]; exists {
		cp := *existing
		return &cp, nil
	}
	m := &Membership{
		OrganizationID: inv.OrganizationID,
		AccountID:      accountID,
		Role:           inv.Role,
		JoinedAt:       now,
	}
	s.members[mkKey] = m
	cp := *m
	return &cp, nil
}

func (s *orgStore) CountOwners(_ context.Context, orgID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, m := range s.members {
		if m.OrganizationID == orgID && m.Role == RoleOwner {
			n++
		}
	}
	return n, nil
}

func TestAuthorize(t *testing.T) {
	store := newOrgStore()
	perms := DefaultPermissions()
	ctx := context.Background()

	store.AddMember(ctx, &Membership{OrganizationID: "org-1", AccountID: "owner", Role: RoleOwner})
	store.AddMember(ctx, &Membership{OrganizationID: "org-1", AccountID: "member", Role: RoleMember})

	cases := []struct {
		account    string
		permission Permission
		want       error
	}{
		{"owner", PermDeleteOrg, nil},
		{"owner", PermRead, nil},
		{"member", PermRead, nil},
		{"member", PermWrite, nil},
		{"member", PermManageMembers, ErrForbidden},
		{"member", PermDeleteOrg, ErrForbidden},
		{"stranger", PermRead, ErrNotAMember},
	}

	for _, c := range cases {
		err := Authorize(ctx, store, perms, "org-1", c.account, c.permission)
		if !errors.Is(err, c.want) {
			t.Errorf("Authorize(%s, %s) = %v, want %v", c.account, c.permission, err, c.want)
		}
	}
}

// A member of one organization must not be authorized in another. This is the
// whole tenancy boundary, expressed as a membership lookup.
func TestAuthorizeIsScopedToTheOrganization(t *testing.T) {
	store := newOrgStore()
	ctx := context.Background()

	store.AddMember(ctx, &Membership{OrganizationID: "org-a", AccountID: "u1", Role: RoleOwner})

	if err := Authorize(ctx, store, DefaultPermissions(), "org-b", "u1", PermRead); !errors.Is(err, ErrNotAMember) {
		t.Errorf("an owner of org-a was authorized in org-b: %v", err)
	}
}

// Revocation has to be immediate. If the role were cached in the session,
// removing someone would only take effect when they next logged out.
func TestAuthorizeReflectsRemovalImmediately(t *testing.T) {
	store := newOrgStore()
	ctx := context.Background()

	store.AddMember(ctx, &Membership{OrganizationID: "org-1", AccountID: "u1", Role: RoleAdmin})
	if err := Authorize(ctx, store, DefaultPermissions(), "org-1", "u1", PermManageMembers); err != nil {
		t.Fatal(err)
	}

	if err := RemoveMember(ctx, store, "org-1", "u1"); err != nil {
		t.Fatal(err)
	}

	if err := Authorize(ctx, store, DefaultPermissions(), "org-1", "u1", PermManageMembers); !errors.Is(err, ErrNotAMember) {
		t.Errorf("a removed member was still authorized: %v", err)
	}
}

func TestAcceptInvitation(t *testing.T) {
	ctx := context.Background()

	t.Run("creates the membership with the invited role", func(t *testing.T) {
		store := newOrgStore()
		inv, err := NewInvitation("org-1", "New@Example.com", RoleAdmin, "owner", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		store.SaveInvitation(ctx, inv)

		m, err := AcceptInvitation(ctx, store, inv.PlainText, "u-new", "new@example.com")
		if err != nil {
			t.Fatalf("AcceptInvitation: %v", err)
		}
		if m.Role != RoleAdmin || m.OrganizationID != "org-1" {
			t.Errorf("membership = %+v", m)
		}
	})

	// An invitation is not a bearer token for membership. Without the email
	// check, anyone who obtains the link -- a forwarded email, a shared inbox,
	// a leaked notification -- joins the organization.
	t.Run("rejects an account whose address was not invited", func(t *testing.T) {
		store := newOrgStore()
		inv, _ := NewInvitation("org-1", "invited@example.com", RoleMember, "owner", time.Hour)
		store.SaveInvitation(ctx, inv)

		if _, err := AcceptInvitation(ctx, store, inv.PlainText, "u-other", "someone.else@example.com"); !errors.Is(err, ErrInvitationInvalid) {
			t.Errorf("an uninvited address accepted the invitation: %v", err)
		}

		// Regression (#368): the refused attempt must not burn the invitation;
		// the invited account must still be able to accept it afterward.
		m, err := AcceptInvitation(ctx, store, inv.PlainText, "u-invited", "invited@example.com")
		if err != nil {
			t.Fatalf("the invited address can no longer accept after a refused attempt by someone else: %v", err)
		}
		if m.OrganizationID != "org-1" || m.AccountID != "u-invited" || m.Role != RoleMember {
			t.Errorf("unexpected membership: %+v", m)
		}
	})

	t.Run("is single use", func(t *testing.T) {
		store := newOrgStore()
		inv, _ := NewInvitation("org-1", "a@example.com", RoleMember, "owner", time.Hour)
		store.SaveInvitation(ctx, inv)

		if _, err := AcceptInvitation(ctx, store, inv.PlainText, "u1", "a@example.com"); err != nil {
			t.Fatal(err)
		}
		if _, err := AcceptInvitation(ctx, store, inv.PlainText, "u2", "a@example.com"); !errors.Is(err, ErrInvitationInvalid) {
			t.Errorf("an accepted invitation was reused: %v", err)
		}
	})

	t.Run("expired invitations are refused", func(t *testing.T) {
		store := newOrgStore()
		base := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		inv, _ := NewInvitation("org-1", "a@example.com", RoleMember, "owner", time.Hour)
		inv.Expiry = base.Add(time.Minute)
		store.SaveInvitation(ctx, inv)

		expiredCtx := clock.With(ctx, func() time.Time { return base.Add(2 * time.Minute) })
		if _, err := AcceptInvitation(expiredCtx, store, inv.PlainText, "u1", "a@example.com"); !errors.Is(err, ErrInvitationInvalid) {
			t.Errorf("an expired invitation was accepted: %v", err)
		}
	})

	t.Run("existing sole owner accepting member invitation keeps owner role", func(t *testing.T) {
		store := newOrgStore()
		joined := time.Date(2025, 1, 10, 9, 0, 0, 0, time.UTC)
		_ = store.AddMember(ctx, &Membership{OrganizationID: "org-1", AccountID: "u-owner", Role: RoleOwner, JoinedAt: joined})
		inv, _ := NewInvitation("org-1", "owner@example.com", RoleMember, "u-owner", time.Hour)
		_ = store.SaveInvitation(ctx, inv)

		m, err := AcceptInvitation(ctx, store, inv.PlainText, "u-owner", "owner@example.com")
		if err != nil {
			t.Fatalf("AcceptInvitation: %v", err)
		}
		if m.Role != RoleOwner || !m.JoinedAt.Equal(joined) {
			t.Errorf("owner membership overwritten: got %+v, want role=%s joined=%v", m, RoleOwner, joined)
		}
		if owners, _ := store.CountOwners(ctx, "org-1"); owners != 1 {
			t.Errorf("CountOwners = %d, want 1", owners)
		}
		if _, err := AcceptInvitation(ctx, store, inv.PlainText, "u-owner", "owner@example.com"); !errors.Is(err, ErrInvitationInvalid) {
			t.Errorf("consumed invitation accepted twice: %v", err)
		}
	})

	t.Run("failed membership insert does not burn the invitation", func(t *testing.T) {
		store := newOrgStore()
		inv, _ := NewInvitation("org-1", "retry@example.com", RoleMember, "owner", time.Hour)
		_ = store.SaveInvitation(ctx, inv)

		boom := errors.New("temporary db outage")
		store.failInsert = boom
		if _, err := AcceptInvitation(ctx, store, inv.PlainText, "u-retry", "retry@example.com"); !errors.Is(err, boom) {
			t.Fatalf("AcceptInvitation err = %v, want %v", err, boom)
		}

		store.failInsert = nil
		m, err := AcceptInvitation(ctx, store, inv.PlainText, "u-retry", "retry@example.com")
		if err != nil {
			t.Fatalf("retry after failed insert failed: %v", err)
		}
		if m.AccountID != "u-retry" || m.Role != RoleMember {
			t.Errorf("unexpected membership after retry: %+v", m)
		}
	})

	// The invitation token must not be recoverable from storage.
	t.Run("the plaintext is not stored", func(t *testing.T) {
		store := newOrgStore()
		inv, _ := NewInvitation("org-1", "a@example.com", RoleMember, "owner", time.Hour)
		store.SaveInvitation(ctx, inv)

		for _, saved := range store.invitations {
			if saved.PlainText != "" {
				t.Error("the invitation plaintext was stored")
			}
		}
	})
}

// An organization with no owner cannot be administered, deleted, or given a new
// owner. Recovering one is a support ticket against the database.
func TestCannotRemoveTheLastOwner(t *testing.T) {
	store := newOrgStore()
	ctx := context.Background()

	store.AddMember(ctx, &Membership{OrganizationID: "org-1", AccountID: "owner", Role: RoleOwner})
	store.AddMember(ctx, &Membership{OrganizationID: "org-1", AccountID: "member", Role: RoleMember})

	if err := RemoveMember(ctx, store, "org-1", "owner"); !errors.Is(err, ErrLastOwner) {
		t.Errorf("RemoveMember(last owner) = %v, want ErrLastOwner", err)
	}
	if err := RemoveMember(ctx, store, "org-1", "stranger"); !errors.Is(err, ErrNotAMember) {
		t.Errorf("RemoveMember(stranger) = %v, want ErrNotAMember", err)
	}

	// A member can go.
	if err := RemoveMember(ctx, store, "org-1", "member"); err != nil {
		t.Errorf("removing a member failed: %v", err)
	}

	// And with a second owner, the first can go too.
	store.AddMember(ctx, &Membership{OrganizationID: "org-1", AccountID: "owner2", Role: RoleOwner})
	if err := RemoveMember(ctx, store, "org-1", "owner"); err != nil {
		t.Errorf("removing an owner with a co-owner failed: %v", err)
	}
}

type countOwnersBarrierStore struct {
	*orgStore
	wg    *sync.WaitGroup
	calls int
	mu    sync.Mutex
}

func (s *countOwnersBarrierStore) CountOwners(ctx context.Context, orgID string) (int, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	n, err := s.orgStore.CountOwners(ctx, orgID)
	s.wg.Done()
	s.wg.Wait()
	return n, err
}

// Two concurrent RemoveMember calls for the organization's two owners must
// never both succeed and leave the organization with zero owners (#367).
func TestConcurrentRemoveMemberCannotStrandOrganization(t *testing.T) {
	ctx := context.Background()
	base := newOrgStore()
	_ = base.AddMember(ctx, &Membership{OrganizationID: "org-1", AccountID: "o1", Role: RoleOwner})
	_ = base.AddMember(ctx, &Membership{OrganizationID: "org-1", AccountID: "o2", Role: RoleOwner})

	var barrier sync.WaitGroup
	barrier.Add(2)
	store := &countOwnersBarrierStore{orgStore: base, wg: &barrier}

	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, id := range []string{"o1", "o2"} {
		wg.Add(1)
		go func(idx int, id string) {
			defer wg.Done()
			errs[idx] = RemoveMember(ctx, store, "org-1", id)
		}(i, id)
	}
	wg.Wait()

	if store.calls != 0 {
		t.Errorf("RemoveMember called CountOwners %d times; want 0 (must enforce atomically in store)", store.calls)
	}
	var succeeded, lastOwner int
	for _, err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrLastOwner):
			lastOwner++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if succeeded != 1 || lastOwner != 1 {
		t.Errorf("outcomes: succeeded=%d, lastOwner=%d (errs=%v); want 1 and 1", succeeded, lastOwner, errs)
	}
	if n, err := base.CountOwners(ctx, "org-1"); err != nil || n != 1 {
		t.Fatalf("two concurrent RemoveMember calls left the organization with %d owners (err=%v); want 1", n, err)
	}
}

func TestPermissionsAreExtensible(t *testing.T) {
	perms := DefaultPermissions()
	const RoleBilling Role = "billing"
	perms[RoleBilling] = []Permission{PermManageBilling, PermRead}

	if !perms.Allows(RoleBilling, PermManageBilling) {
		t.Error("a caller-defined role was not granted its permission")
	}
	if perms.Allows(RoleBilling, PermDeleteOrg) {
		t.Error("a caller-defined role was granted a permission it does not have")
	}

	// Extending must not mutate the defaults for the next caller.
	if DefaultPermissions()[RoleBilling] != nil {
		t.Error("DefaultPermissions returns shared state")
	}
}
