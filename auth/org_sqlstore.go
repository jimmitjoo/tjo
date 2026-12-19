package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/clock"
)

// SQLOrganizationStore is an OrganizationStore over database/sql supporting
// SQLite, PostgreSQL, MySQL 8.4, and MariaDB 11.
//
// AcceptInvitation claims the invitation conditionally (matching hash,
// normalized email, used_at IS NULL, and expiry > now) and inserts the
// membership inside one transaction, so a wrong email, an expired or spent
// token, or a failed membership write never burns the invitation (#368).
type SQLOrganizationStore struct {
	db               *sql.DB
	dialect          Dialect
	membershipsTable string
	invitationsTable string
}

var _ OrganizationStore = (*SQLOrganizationStore)(nil)

// NewSQLOrganizationStore returns a store using the default table names
// (tjo_org_memberships and tjo_org_invitations).
func NewSQLOrganizationStore(db *sql.DB, dialect Dialect) *SQLOrganizationStore {
	return &SQLOrganizationStore{
		db:               db,
		dialect:          dialect,
		membershipsTable: "tjo_org_memberships",
		invitationsTable: "tjo_org_invitations",
	}
}

// WithTables overrides the memberships and invitations table names.
func (s *SQLOrganizationStore) WithTables(memberships, invitations string) *SQLOrganizationStore {
	if memberships != "" {
		s.membershipsTable = memberships
	}
	if invitations != "" {
		s.invitationsTable = invitations
	}
	return s
}

func (s *SQLOrganizationStore) rebind(q string) string {
	if s.dialect != DialectPostgres {
		return q
	}
	return rebindPostgres(q)
}

// Migrate creates the memberships and invitations tables and their secondary
// indexes when missing. Because ensureSchema inspects the catalogue before any
// DDL, a rows-only production role boots cleanly once the objects exist, and
// concurrent starts tolerate racing DDL.
func (s *SQLOrganizationStore) Migrate(ctx context.Context) error {
	var memDDL, invDDL string
	switch s.dialect {
	case DialectPostgres:
		memDDL = `CREATE TABLE IF NOT EXISTS ` + s.membershipsTable + ` (
			organization_id TEXT NOT NULL,
			account_id      TEXT NOT NULL,
			role            TEXT NOT NULL,
			joined_at       TIMESTAMPTZ NOT NULL,
			PRIMARY KEY (organization_id, account_id)
		)`
		invDDL = `CREATE TABLE IF NOT EXISTS ` + s.invitationsTable + ` (
			hash            BYTEA PRIMARY KEY,
			organization_id TEXT NOT NULL,
			email           TEXT NOT NULL,
			role            TEXT NOT NULL,
			invited_by      TEXT NOT NULL,
			expiry          TIMESTAMPTZ NOT NULL,
			used_at         TIMESTAMPTZ,
			created_at      TIMESTAMPTZ NOT NULL
		)`
	case DialectMySQL:
		memDDL = `CREATE TABLE IF NOT EXISTS ` + s.membershipsTable + ` (
			organization_id VARCHAR(191) COLLATE utf8mb4_bin NOT NULL,
			account_id      VARCHAR(191) COLLATE utf8mb4_bin NOT NULL,
			role            VARCHAR(64) COLLATE utf8mb4_bin NOT NULL,
			joined_at       DATETIME(6) NOT NULL,
			PRIMARY KEY (organization_id, account_id)
		)`
		invDDL = `CREATE TABLE IF NOT EXISTS ` + s.invitationsTable + ` (
			hash            VARBINARY(64) PRIMARY KEY,
			organization_id VARCHAR(191) COLLATE utf8mb4_bin NOT NULL,
			email           VARCHAR(255) COLLATE utf8mb4_bin NOT NULL,
			role            VARCHAR(64) COLLATE utf8mb4_bin NOT NULL,
			invited_by      VARCHAR(191) COLLATE utf8mb4_bin NOT NULL,
			expiry          DATETIME(6) NOT NULL,
			used_at         DATETIME(6) NULL,
			created_at      DATETIME(6) NOT NULL
		)`
	default:
		memDDL = `CREATE TABLE IF NOT EXISTS ` + s.membershipsTable + ` (
			organization_id TEXT NOT NULL,
			account_id      TEXT NOT NULL,
			role            TEXT NOT NULL,
			joined_at       DATETIME NOT NULL,
			PRIMARY KEY (organization_id, account_id)
		)`
		invDDL = `CREATE TABLE IF NOT EXISTS ` + s.invitationsTable + ` (
			hash            BLOB PRIMARY KEY,
			organization_id TEXT NOT NULL,
			email           TEXT NOT NULL,
			role            TEXT NOT NULL,
			invited_by      TEXT NOT NULL,
			expiry          DATETIME NOT NULL,
			used_at         DATETIME,
			created_at      DATETIME NOT NULL
		)`
	}

	memIdx := s.membershipsTable + "_account"
	invIdx := s.invitationsTable + "_org"
	if err := ensureSchema(ctx, s.db, s.dialect,
		schemaObject{name: s.membershipsTable, ddl: memDDL},
		schemaObject{name: memIdx, indexOn: s.membershipsTable, ddl: `CREATE INDEX ` + memIdx + ` ON ` + s.membershipsTable + ` (account_id)`},
		schemaObject{name: s.invitationsTable, ddl: invDDL},
		schemaObject{name: invIdx, indexOn: s.invitationsTable, ddl: `CREATE INDEX ` + invIdx + ` ON ` + s.invitationsTable + ` (organization_id)`},
	); err != nil {
		return fmt.Errorf("auth: migrate organizations: %w", err)
	}
	return nil
}

// MembershipOf returns the membership for (orgID, accountID), or (nil, nil)
// when none exists.
func (s *SQLOrganizationStore) MembershipOf(ctx context.Context, orgID, accountID string) (*Membership, error) {
	var (
		role     string
		joinedAt time.Time
	)
	err := s.db.QueryRowContext(ctx, s.rebind(
		`SELECT role, joined_at FROM `+s.membershipsTable+` WHERE organization_id = ? AND account_id = ?`),
		orgID, accountID).Scan(&role, &joinedAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, err
	}
	return &Membership{
		OrganizationID: orgID,
		AccountID:      accountID,
		Role:           Role(role),
		JoinedAt:       joinedAt.UTC(),
	}, nil
}

// MembershipsFor returns every organization membership belonging to accountID.
func (s *SQLOrganizationStore) MembershipsFor(ctx context.Context, accountID string) ([]*Membership, error) {
	rows, err := s.db.QueryContext(ctx, s.rebind(
		`SELECT organization_id, role, joined_at FROM `+s.membershipsTable+` WHERE account_id = ?`),
		accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*Membership
	for rows.Next() {
		var (
			orgID, role string
			joinedAt    time.Time
		)
		if err := rows.Scan(&orgID, &role, &joinedAt); err != nil {
			return nil, err
		}
		out = append(out, &Membership{
			OrganizationID: orgID,
			AccountID:      accountID,
			Role:           Role(role),
			JoinedAt:       joinedAt.UTC(),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// AddMember inserts a membership if one does not already exist for
// (OrganizationID, AccountID). Existing memberships are left untouched so an
// idempotent write cannot overwrite a member's role or JoinedAt.
func (s *SQLOrganizationStore) AddMember(ctx context.Context, m *Membership) error {
	joined := m.JoinedAt
	if joined.IsZero() {
		joined = clock.Now(ctx)
	}
	joined = joined.UTC().Truncate(time.Microsecond)
	_, err := s.db.ExecContext(ctx, s.insertMemberSQL(), m.OrganizationID, m.AccountID, string(m.Role), joined)
	return err
}

func (s *SQLOrganizationStore) insertMemberSQL() string {
	if s.dialect == DialectMySQL {
		// No-op update on duplicate key rather than INSERT IGNORE so real
		// errors (such as constraint or trigger failures) are not swallowed.
		return `INSERT INTO ` + s.membershipsTable + ` (organization_id, account_id, role, joined_at) VALUES (?, ?, ?, ?) ON DUPLICATE KEY UPDATE organization_id = organization_id`
	}
	return s.rebind(`INSERT INTO ` + s.membershipsTable + ` (organization_id, account_id, role, joined_at) VALUES (?, ?, ?, ?) ON CONFLICT (organization_id, account_id) DO NOTHING`)
}

// RemoveMember deletes the membership for (orgID, accountID).
func (s *SQLOrganizationStore) RemoveMember(ctx context.Context, orgID, accountID string) error {
	_, err := s.db.ExecContext(ctx, s.rebind(
		`DELETE FROM `+s.membershipsTable+` WHERE organization_id = ? AND account_id = ?`),
		orgID, accountID)
	return err
}

// SaveInvitation persists an invitation. Only the hash is stored; PlainText is
// never written to the database.
func (s *SQLOrganizationStore) SaveInvitation(ctx context.Context, inv *Invitation) error {
	email := strings.ToLower(strings.TrimSpace(inv.Email))
	expiry := inv.Expiry.UTC().Truncate(time.Microsecond)
	created := clock.Now(ctx).UTC().Truncate(time.Microsecond)
	_, err := s.db.ExecContext(ctx, s.rebind(
		`INSERT INTO `+s.invitationsTable+` (hash, organization_id, email, role, invited_by, expiry, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`),
		inv.Hash, inv.OrganizationID, email, string(inv.Role), inv.InvitedBy, expiry, created)
	return err
}

// AcceptInvitation atomically claims an unaccepted, unexpired invitation for
// (hash, email) and ensures the membership exists within a single transaction.
func (s *SQLOrganizationStore) AcceptInvitation(ctx context.Context, hash []byte, accountID, email string, now time.Time) (*Membership, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if len(hash) == 0 || accountID == "" || email == "" {
		return nil, ErrInvitationInvalid
	}
	now = now.UTC().Truncate(time.Microsecond)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	orgID, invitedRole, err := s.claimInvitationTx(ctx, tx, hash, email, now)
	if err != nil {
		return nil, err
	}

	// Insert-only: if the account is already a member, keep their existing role
	// and joined_at (preventing a lower-role invitation from demoting an owner)
	// while still marking this invitation spent.
	if _, err := tx.ExecContext(ctx, s.insertMemberSQL(), orgID, accountID, invitedRole, now); err != nil {
		return nil, err
	}

	var (
		role     string
		joinedAt time.Time
	)
	if err := tx.QueryRowContext(ctx, s.rebind(
		`SELECT role, joined_at FROM `+s.membershipsTable+` WHERE organization_id = ? AND account_id = ?`),
		orgID, accountID).Scan(&role, &joinedAt); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return &Membership{
		OrganizationID: orgID,
		AccountID:      accountID,
		Role:           Role(role),
		JoinedAt:       joinedAt.UTC(),
	}, nil
}

func (s *SQLOrganizationStore) claimInvitationTx(ctx context.Context, tx *sql.Tx, hash []byte, email string, now time.Time) (string, string, error) {
	if s.dialect == DialectPostgres {
		var orgID, role string
		err := tx.QueryRowContext(ctx, s.rebind(
			`UPDATE `+s.invitationsTable+`
			 SET used_at = ?
			 WHERE hash = ? AND email = ? AND used_at IS NULL AND expiry > ?
			 RETURNING organization_id, role`),
			now, hash, email, now).Scan(&orgID, &role)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return "", "", ErrInvitationInvalid
		case err != nil:
			return "", "", err
		}
		return orgID, role, nil
	}

	// MySQL, MariaDB, and SQLite: conditional UPDATE first. On SQLite, starting
	// with a write acquires the write lock cleanly via busy_timeout instead of
	// deadlocking two DEFERRED read-then-write transactions. On MySQL/MariaDB,
	// WHERE used_at IS NULL is mutually exclusive with SET used_at = ? (non-NULL),
	// so every matched row is also a changed row and RowsAffected is identical
	// under both clientFoundRows=false and clientFoundRows=true.
	res, err := tx.ExecContext(ctx,
		`UPDATE `+s.invitationsTable+`
		 SET used_at = ?
		 WHERE hash = ? AND email = ? AND used_at IS NULL AND expiry > ?`,
		now, hash, email, now)
	if err != nil {
		return "", "", err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", "", err
	}
	if n == 0 {
		return "", "", ErrInvitationInvalid
	}

	var orgID, role string
	if err := tx.QueryRowContext(ctx,
		`SELECT organization_id, role FROM `+s.invitationsTable+` WHERE hash = ?`, hash).Scan(&orgID, &role); err != nil {
		return "", "", err
	}
	return orgID, role, nil
}

// CountOwners returns the number of RoleOwner members in orgID.
func (s *SQLOrganizationStore) CountOwners(ctx context.Context, orgID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, s.rebind(
		`SELECT COUNT(*) FROM `+s.membershipsTable+` WHERE organization_id = ? AND role = ?`),
		orgID, string(RoleOwner)).Scan(&n)
	return n, err
}
