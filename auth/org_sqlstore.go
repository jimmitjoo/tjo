package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/clock"
	"github.com/jimmitjoo/tjo/internal/sqlerr"
	"github.com/jimmitjoo/tjo/internal/sqlkeys"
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
	var memDDL, invDDL, collation string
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
		// Exact, so ids compare as on the other databases (#444).
		var err error
		if collation, err = sqlkeys.Collation(ctx, s.db); err != nil {
			return fmt.Errorf("auth: migrate organizations: %w", err)
		}
		key := func(size int) string { return sqlkeys.Type(collation, size) }
		memDDL = `CREATE TABLE IF NOT EXISTS ` + s.membershipsTable + ` (
			organization_id ` + key(191) + ` NOT NULL,
			account_id      ` + key(191) + ` NOT NULL,
			role            ` + key(64) + ` NOT NULL,
			joined_at       DATETIME(6) NOT NULL,
			PRIMARY KEY (organization_id, account_id)
		)`
		invDDL = `CREATE TABLE IF NOT EXISTS ` + s.invitationsTable + ` (
			hash            VARBINARY(64) PRIMARY KEY,
			organization_id ` + key(191) + ` NOT NULL,
			email           ` + key(255) + ` NOT NULL,
			role            ` + key(64) + ` NOT NULL,
			invited_by      ` + key(191) + ` NOT NULL,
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
	if s.dialect == DialectMySQL {
		// Tables made before #444 are said how to convert, never converted.
		return sqlkeys.Advise(ctx, s.db, "auth", collation,
			sqlkeys.Table{Name: s.membershipsTable, Columns: []sqlkeys.Column{
				{Name: "organization_id", Size: 191}, {Name: "account_id", Size: 191}, {Name: "role", Size: 64},
			}},
			sqlkeys.Table{Name: s.invitationsTable, Columns: []sqlkeys.Column{
				{Name: "organization_id", Size: 191}, {Name: "email", Size: 255}, {Name: "role", Size: 64}, {Name: "invited_by", Size: 191},
			}})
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

// InvitationsInvolving returns the invitations sent to email or by
// accountID, for a data-access request (GDPR article 15). An empty
// accountID or email matches nothing: an invitation the system sent has an
// empty invited_by, and is no one's. They come back without Hash and
// PlainText: an invitation's hash is a credential.
func (s *SQLOrganizationStore) InvitationsInvolving(ctx context.Context, accountID, email string) ([]*Invitation, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	var where []string
	var args []any
	if email != "" {
		where, args = append(where, "email = ?"), append(args, email)
	}
	if accountID != "" {
		where, args = append(where, "invited_by = ?"), append(args, accountID)
	}
	if len(where) == 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, s.rebind(
		`SELECT organization_id, email, role, invited_by, expiry FROM `+s.invitationsTable+
			` WHERE `+strings.Join(where, " OR ")+` ORDER BY created_at`),
		args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*Invitation
	for rows.Next() {
		var (
			inv    Invitation
			role   string
			expiry time.Time
		)
		if err := rows.Scan(&inv.OrganizationID, &inv.Email, &role, &inv.InvitedBy, &expiry); err != nil {
			return nil, err
		}
		inv.Role, inv.Expiry = Role(role), expiry.UTC()
		out = append(out, &inv)
	}
	return out, rows.Err()
}

// ForgetInvitations removes accountID and email from the invitations, for an
// erasure (GDPR article 17): those sent to email are deleted, and those sent
// by accountID keep the invitee and the organization's record with
// pseudonym in place of who sent them. An empty accountID or email matches
// nothing, as in InvitationsInvolving.
func (s *SQLOrganizationStore) ForgetInvitations(ctx context.Context, accountID, email, pseudonym string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	if email != "" {
		if _, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM `+s.invitationsTable+` WHERE email = ?`), email); err != nil {
			return err
		}
	}
	if accountID == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, s.rebind(`UPDATE `+s.invitationsTable+` SET invited_by = ? WHERE invited_by = ?`), pseudonym, accountID)
	return err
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

// RemoveMemberUnlessLastOwner atomically deletes the membership for
// (orgID, accountID), refusing with ErrLastOwner if the member is the
// organization's last RoleOwner, and returning ErrNotAMember if no such
// membership exists (#367).
func (s *SQLOrganizationStore) RemoveMemberUnlessLastOwner(ctx context.Context, orgID, accountID string) error {
	if orgID == "" || accountID == "" {
		return ErrNotAMember
	}
	if s.dialect == DialectSQLite {
		return s.removeMemberSQLite(ctx, orgID, accountID)
	}

	const maxAttempts = 5
	var lastErr error
	for attempt := range maxAttempts {
		err := s.removeMemberTx(ctx, orgID, accountID)
		if err == nil || !sqlerr.Transient(err) || ctx.Err() != nil {
			return err
		}
		lastErr = err
		// Short jittered backoff before retrying a transient deadlock or
		// serialization conflict, honoring ctx cancellation.
		delay := time.Duration(attempt+1)*2*time.Millisecond + time.Duration(rand.IntN(3))*time.Millisecond
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return lastErr
}

// removeMemberSQLite executes one autocommit conditional DELETE. SQLite
// acquires its write lock (respecting busy_timeout) before evaluating the
// WHERE clause and subquery, so concurrent removals serialize without write
// skew and without a BEGIN DEFERRED read-to-write upgrade deadlock.
func (s *SQLOrganizationStore) removeMemberSQLite(ctx context.Context, orgID, accountID string) error {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM `+s.membershipsTable+`
		 WHERE organization_id = ?
		   AND account_id = ?
		   AND (
		     role <> ?
		     OR (SELECT COUNT(*) FROM `+s.membershipsTable+` WHERE organization_id = ? AND role = ?) > 1
		   )`,
		orgID, accountID, string(RoleOwner), orgID, string(RoleOwner))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}

	// Follow-up read only picks which error (ErrLastOwner vs ErrNotAMember) to
	// report; the safety invariant was already enforced atomically by DELETE.
	m, err := s.MembershipOf(ctx, orgID, accountID)
	if err != nil {
		return err
	}
	if m != nil && m.Role == RoleOwner {
		return ErrLastOwner
	}
	return ErrNotAMember
}

// removeMemberTx locks the organization's owner rows and target row in one
// transaction on PostgreSQL, MySQL 8.4, and MariaDB 11 before deleting.
func (s *SQLOrganizationStore) removeMemberTx(ctx context.Context, orgID, accountID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// SELECT ... FOR UPDATE must stay the first statement of the transaction:
	// an earlier plain SELECT would take a snapshot under MySQL REPEATABLE
	// READ and cause MariaDB 11 to fail the locking read or DELETE with
	// error 1020. ORDER BY account_id ensures deterministic lock order on
	// PostgreSQL (where LockRows sits above Sort) and matches the InnoDB
	// PRIMARY KEY (organization_id, account_id) scan.
	rows, err := tx.QueryContext(ctx, s.rebind(
		`SELECT account_id, role
		 FROM `+s.membershipsTable+`
		 WHERE organization_id = ? AND (role = ? OR account_id = ?)
		 ORDER BY account_id
		 FOR UPDATE`),
		orgID, string(RoleOwner), accountID)
	if err != nil {
		return err
	}

	var (
		owners     int
		found      bool
		targetRole Role
	)
	for rows.Next() {
		var acc, role string
		if err := rows.Scan(&acc, &role); err != nil {
			_ = rows.Close()
			return err
		}
		if Role(role) == RoleOwner {
			owners++
		}
		if acc == accountID {
			found = true
			targetRole = Role(role)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	if !found {
		return ErrNotAMember
	}
	if targetRole == RoleOwner && owners <= 1 {
		return ErrLastOwner
	}

	res, err := tx.ExecContext(ctx, s.rebind(
		`DELETE FROM `+s.membershipsTable+` WHERE organization_id = ? AND account_id = ?`),
		orgID, accountID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotAMember
	}
	return tx.Commit()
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
