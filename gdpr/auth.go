package gdpr

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/jimmitjoo/tjo/auth"
)

// AuthStores are the stores of package auth an application uses. A nil
// store is one the application does not use, and is skipped.
type AuthStores struct {
	Resets     *auth.SQLResetStore
	Identities *auth.SQLIdentityStore
	Orgs       *auth.SQLOrganizationStore
	Passkeys   *auth.SQLPasskeyStore
}

// Auth is the source for what package auth's stores hold about the subject,
// as an account ID (and, for invitations, the email Jobs.Resolve gives):
//
//   - reset tokens are deleted, and not exported, because they are
//     credentials;
//   - social identities are exported and unlinked;
//   - passkeys are exported by credential ID and transports, and revoked;
//   - memberships are exported and removed. The last owner of an
//     organization is not removed: the erasure fails with auth.ErrLastOwner
//     and the organization's name, so that someone hands the organization
//     over first, and the retry then finishes;
//   - invitations sent to the subject's email, or by the subject, are
//     exported without their hash. Those sent to the subject are deleted, and
//     those sent by the subject keep Pseudonym as who sent them.
//
// The application's own users table is a Table of its own.
func Auth(stores AuthStores) (Source, error) {
	if stores == (AuthStores{}) {
		return nil, errors.New("gdpr: Auth needs at least one store")
	}
	return authSource{stores}, nil
}

type authSource struct{ s AuthStores }

func (authSource) Name() string { return "auth" }

type identityRecord struct {
	Provider      string `json:"provider"`
	Subject       string `json:"subject"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	Name          string `json:"name"`
	AvatarURL     string `json:"avatar_url"`
}

type passkeyRecord struct {
	CredentialID string   `json:"credential_id"`
	Transports   []string `json:"transports"`
}

type membershipRecord struct {
	OrganizationID string    `json:"organization_id"`
	Role           string    `json:"role"`
	JoinedAt       time.Time `json:"joined_at"`
}

type invitationRecord struct {
	OrganizationID string    `json:"organization_id"`
	Email          string    `json:"email"`
	Role           string    `json:"role"`
	InvitedBy      string    `json:"invited_by"`
	Expiry         time.Time `json:"expiry"`
}

type authExport struct {
	Identities  []identityRecord   `json:"identities,omitempty"`
	Passkeys    []passkeyRecord    `json:"passkeys,omitempty"`
	Memberships []membershipRecord `json:"memberships,omitempty"`
	Invitations []invitationRecord `json:"invitations,omitempty"`
}

func (a authSource) Export(ctx context.Context, sub Subject) (any, error) {
	var out authExport
	if a.s.Identities != nil {
		ids, err := a.s.Identities.IdentitiesFor(ctx, sub.ID)
		if err != nil {
			return nil, fmt.Errorf("identities: %w", err)
		}
		out.Identities = []identityRecord{}
		for _, i := range ids {
			out.Identities = append(out.Identities, identityRecord{i.Provider, i.Subject, i.Email, i.EmailVerified, i.Name, i.AvatarURL})
		}
	}
	if a.s.Passkeys != nil {
		keys, err := a.s.Passkeys.PasskeysFor(ctx, sub.ID)
		if err != nil {
			return nil, fmt.Errorf("passkeys: %w", err)
		}
		out.Passkeys = []passkeyRecord{}
		for _, k := range keys {
			out.Passkeys = append(out.Passkeys, passkeyRecord{base64.RawURLEncoding.EncodeToString(k.CredentialID), k.Transports})
		}
	}
	if a.s.Orgs != nil {
		ms, err := a.s.Orgs.MembershipsFor(ctx, sub.ID)
		if err != nil {
			return nil, fmt.Errorf("memberships: %w", err)
		}
		out.Memberships = []membershipRecord{}
		for _, m := range ms {
			out.Memberships = append(out.Memberships, membershipRecord{m.OrganizationID, string(m.Role), m.JoinedAt})
		}
		invs, err := a.s.Orgs.InvitationsInvolving(ctx, sub.ID, sub.Email)
		if err != nil {
			return nil, fmt.Errorf("invitations: %w", err)
		}
		out.Invitations = []invitationRecord{}
		for _, i := range invs {
			out.Invitations = append(out.Invitations, invitationRecord{i.OrganizationID, i.Email, string(i.Role), i.InvitedBy, i.Expiry})
		}
	}
	return out, nil
}

// Erase goes on past a store that fails, like the registry, and reports
// every failure; each step is idempotent, so the retry redoes the rest.
func (a authSource) Erase(ctx context.Context, sub Subject) error {
	var errs []error
	fail := func(what string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", what, err))
		}
	}
	if a.s.Resets != nil {
		fail("reset tokens", a.s.Resets.DeleteUser(ctx, sub.ID))
	}
	if a.s.Identities != nil {
		ids, err := a.s.Identities.IdentitiesFor(ctx, sub.ID)
		fail("identities", err)
		for _, i := range ids {
			fail("identity "+i.Provider, a.s.Identities.UnlinkIdentity(ctx, sub.ID, i.Provider))
		}
	}
	if a.s.Passkeys != nil {
		keys, err := a.s.Passkeys.PasskeysFor(ctx, sub.ID)
		fail("passkeys", err)
		for _, k := range keys {
			fail("passkey", a.s.Passkeys.RevokePasskey(ctx, sub.ID, k.CredentialID))
		}
	}
	if a.s.Orgs != nil {
		fail("invitations", a.s.Orgs.ForgetInvitations(ctx, sub.ID, sub.Email, Pseudonym(ctx)))
		ms, err := a.s.Orgs.MembershipsFor(ctx, sub.ID)
		fail("memberships", err)
		for _, m := range ms {
			err := a.s.Orgs.RemoveMemberUnlessLastOwner(ctx, m.OrganizationID, sub.ID)
			if errors.Is(err, auth.ErrNotAMember) {
				err = nil // removed since it was read
			}
			fail("organization "+m.OrganizationID, err)
		}
	}
	return errors.Join(errs...)
}
