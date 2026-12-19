package auth

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/clock"
)

// Organizations, and why multi-tenancy lives here rather than in a tenancy
// subsystem.
//
// Every other ecosystem grew a dedicated tenancy package -- stancl/tenancy for
// Laravel, django-tenants for Django -- and they are complicated because they
// solve database-per-tenant and domain-per-tenant routing. Most applications
// need neither. What they need is: which organization is this request acting
// as, is this person a member, and what may they do.
//
// All three are session questions, which makes them auth questions. Once the
// session knows the active organization, scoping is a WHERE clause rather than
// a connection-routing problem, and the machinery that makes the PHP and Python
// equivalents heavy never has to exist.
//
// Deliberately absent: database-per-tenant, schema-per-tenant, domain routing.
// If someone brings a real case they can be added; building them first would be
// building the complicated half for a need nobody has stated.

var (
	// ErrNotAMember is returned when an account is not in an organization.
	ErrNotAMember = errors.New("auth: not a member of this organization")

	// ErrForbidden is returned when a member lacks the required permission.
	ErrForbidden = errors.New("auth: insufficient permission")

	// ErrInvitationInvalid covers unknown, expired and already-accepted
	// invitations, for the same reason ErrInvalidReset covers three cases:
	// distinguishing them lets someone probe which invitations exist.
	ErrInvitationInvalid = errors.New("auth: invalid or expired invitation")

	// ErrLastOwner is returned when removing a member would leave an
	// organization with no owner.
	ErrLastOwner = errors.New("auth: cannot remove the last owner")
)

// Role is a named set of permissions within an organization.
type Role string

const (
	RoleOwner  Role = "owner"
	RoleAdmin  Role = "admin"
	RoleMember Role = "member"
)

// Permission is an action within an organization.
type Permission string

const (
	PermManageMembers Permission = "members:manage"
	PermManageBilling Permission = "billing:manage"
	PermManageOrg     Permission = "org:manage"
	PermDeleteOrg     Permission = "org:delete"
	PermRead          Permission = "read"
	PermWrite         Permission = "write"
)

// Permissions maps roles to what they may do.
//
// A map rather than a hierarchy: "admin implies member" reads well and then
// someone adds a role that is not on the line and the model stops describing
// reality. Listing them is longer and stays true.
type Permissions map[Role][]Permission

// DefaultPermissions is the three-role model almost every application starts
// with. Callers add roles by extending it, which is why it returns a fresh map.
func DefaultPermissions() Permissions {
	return Permissions{
		RoleOwner:  {PermManageMembers, PermManageBilling, PermManageOrg, PermDeleteOrg, PermRead, PermWrite},
		RoleAdmin:  {PermManageMembers, PermManageOrg, PermRead, PermWrite},
		RoleMember: {PermRead, PermWrite},
	}
}

// Allows reports whether role may perform permission.
func (p Permissions) Allows(role Role, permission Permission) bool {
	return slices.Contains(p[role], permission)
}

// Membership ties an account to an organization with a role.
type Membership struct {
	OrganizationID string
	AccountID      string
	Role           Role
	JoinedAt       time.Time
}

// Invitation is a single-use, expiring offer of membership.
//
// It reuses the reset-token design rather than inventing a second one: the
// plaintext goes in the emailed link, only the hash is stored, and acceptance
// is atomic. An invitation that can be accepted twice creates two memberships,
// and an invitation whose token is stored in plaintext is a membership anyone
// with database access can grant themselves.
type Invitation struct {
	PlainText      string
	Hash           []byte
	OrganizationID string
	Email          string
	Role           Role
	InvitedBy      string
	Expiry         time.Time
}

// NewInvitation mints an invitation.
func NewInvitation(orgID, email string, role Role, invitedBy string, ttl time.Duration) (*Invitation, error) {
	if orgID == "" || email == "" {
		return nil, errors.New("auth: invitation needs an organization and an email")
	}

	tok, err := NewResetToken(orgID, PurposeActivation, ttl)
	if err != nil {
		return nil, err
	}

	return &Invitation{
		PlainText:      tok.PlainText,
		Hash:           tok.Hash,
		OrganizationID: orgID,
		Email:          strings.ToLower(strings.TrimSpace(email)),
		Role:           role,
		InvitedBy:      invitedBy,
		Expiry:         tok.Expiry.UTC().Truncate(time.Microsecond),
	}, nil
}

// OrganizationStore is the storage the caller provides.
type OrganizationStore interface {
	// MembershipOf returns the membership, or (nil, nil) when there is none.
	MembershipOf(ctx context.Context, orgID, accountID string) (*Membership, error)

	// MembershipsFor returns every organization an account belongs to.
	MembershipsFor(ctx context.Context, accountID string) ([]*Membership, error)

	// AddMember creates a membership. It must be idempotent or reject
	// duplicates; two memberships for one account in one organization is a
	// state nothing else here handles.
	AddMember(ctx context.Context, m *Membership) error

	// RemoveMemberUnlessLastOwner atomically deletes the membership for
	// (orgID, accountID), returning ErrLastOwner if the member is the
	// organization's last RoleOwner, and ErrNotAMember if no such membership
	// exists.
	//
	// Invariant: any future store method that demotes or replaces a member's
	// role must serialize against the same organization's owner rows so a
	// concurrent demote and removal cannot strand the organization with zero
	// owners.
	RemoveMemberUnlessLastOwner(ctx context.Context, orgID, accountID string) error

	// SaveInvitation persists an invitation. Only the hash is stored.
	SaveInvitation(ctx context.Context, inv *Invitation) error

	// AcceptInvitation atomically claims an unaccepted, unexpired invitation
	// matching hash and normalized email, and inserts the membership in one
	// transaction.
	//
	// Atomic and conditional so a wrong email, an expired or already-used
	// token, or a failed membership insert never spends the invitation (issue
	// #368). When the account is already a member of the organization, the
	// invitation is consumed while the existing membership's role and JoinedAt
	// are preserved and returned.
	AcceptInvitation(ctx context.Context, hash []byte, accountID, email string, now time.Time) (*Membership, error)

	// CountOwners returns how many owners an organization has.
	CountOwners(ctx context.Context, orgID string) (int, error)
}

// Authorize reports whether an account may perform a permission in an
// organization.
//
// The membership lookup happens on every call rather than being cached in the
// session. A session that carried the role would keep granting it after the
// person was removed from the organization, until they happened to log out --
// which is the difference between revocation and a suggestion.
func Authorize(ctx context.Context, store OrganizationStore, perms Permissions, orgID, accountID string, permission Permission) error {
	m, err := store.MembershipOf(ctx, orgID, accountID)
	if err != nil {
		return err
	}
	if m == nil {
		return ErrNotAMember
	}
	if !perms.Allows(m.Role, permission) {
		return ErrForbidden
	}
	return nil
}

// AcceptInvitation consumes an invitation and creates the membership in one
// atomic store operation.
//
// Callers must pass the accepting account's verified email address. Without
// checking it before consuming, anyone who obtains the link -- a forwarded
// email, a shared inbox, a leaked notification -- either joins the organization
// or burns the invitation with a refused click (issue #368).
//
// If the account is already a member of the organization, the invitation is
// marked used and the existing membership (including its role and JoinedAt) is
// returned unchanged, so accepting a lower-privilege invitation cannot demote
// an organization's last owner.
//
// On MySQL/MariaDB, accepting two distinct invitations for the same
// (organization, account) concurrently can return a deadlock error (1213); the
// transaction rolls back and the loser's invitation remains unspent.
func AcceptInvitation(ctx context.Context, store OrganizationStore, plainToken, accountID, accountEmail string) (*Membership, error) {
	email := strings.ToLower(strings.TrimSpace(accountEmail))
	if plainToken == "" || accountID == "" || email == "" {
		return nil, ErrInvitationInvalid
	}

	now := clock.Now(ctx).UTC().Truncate(time.Microsecond)
	return store.AcceptInvitation(ctx, HashResetToken(plainToken), accountID, email, now)
}

// RemoveMember removes someone, atomically refusing to remove the last owner.
//
// An organization with no owner cannot be administered, cannot be deleted, and
// cannot have a new owner appointed -- it is stranded, and recovering it is a
// support ticket against the database. Refusing is cheaper than the recovery
// procedure.
//
// Returns ErrNotAMember when accountID does not belong to orgID, and an error
// wrapping ErrLastOwner when removing accountID would leave orgID with no
// owner.
func RemoveMember(ctx context.Context, store OrganizationStore, orgID, accountID string) error {
	if orgID == "" || accountID == "" {
		return ErrNotAMember
	}
	err := store.RemoveMemberUnlessLastOwner(ctx, orgID, accountID)
	if err == ErrLastOwner {
		return fmt.Errorf("%w of %s", ErrLastOwner, orgID)
	}
	return err
}
