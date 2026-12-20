package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/database"
	"github.com/jimmitjoo/tjo/internal/pglock"
)

// Audit records who changed what.
//
// The question an admin panel eventually produces is "who deleted that", and it
// can only be answered if the answer was written down before it was asked. One
// row per write, with the changed columns and nothing else -- storing whole
// records would turn the trail into a second copy of every table, including the
// columns this package refuses to display.
type Audit struct {
	db      *sql.DB
	driver  string
	dialect database.Dialect
	table   string

	// Retain bounds how long entries are kept. Zero keeps them forever, which
	// is a decision rather than a default: an audit trail that a cleanup job
	// truncates is not one.
	Retain time.Duration
}

// NewAudit returns an audit trail on the default table.
//
// driver is the DATABASE_TYPE value, because the DDL below differs between
// MySQL and SQLite in ways the placeholder dialect does not distinguish -- both
// use ? and only one of them spells it AUTOINCREMENT.
func NewAudit(db *sql.DB, driver string) *Audit {
	return &Audit{
		db:      db,
		driver:  normaliseDriver(driver),
		dialect: database.DialectFor(driver),
		table:   "tjo_admin_audit",
	}
}

// normaliseDriver maps the DATABASE_TYPE values the framework accepts onto the
// three schema flavours.
func normaliseDriver(driver string) string {
	switch strings.ToLower(strings.TrimSpace(driver)) {
	case "postgres", "postgresql", "pgx":
		return "postgres"
	case "mysql", "mariadb":
		return "mysql"
	default:
		return "sqlite"
	}
}

// WithTable overrides the table name.
func (a *Audit) WithTable(name string) *Audit {
	a.table = name
	return a
}

// Entry is one recorded change.
type Entry struct {
	At       time.Time
	Actor    string
	Action   Action
	Resource string
	RecordID string

	// Changes holds only what differed, as column -> [before, after]. A create
	// records the values it set; a delete records the record as it was.
	Changes map[string]any
}

// Migrate creates the table if it does not exist.
func (a *Audit) Migrate(ctx context.Context) error {
	if a == nil || a.db == nil {
		return nil
	}

	var ddl string
	switch a.driver {
	case "postgres":
		ddl = `CREATE TABLE IF NOT EXISTS ` + a.table + ` (
			id        BIGSERIAL PRIMARY KEY,
			at        TIMESTAMPTZ NOT NULL,
			actor     TEXT,
			action    TEXT NOT NULL,
			resource  TEXT NOT NULL,
			record_id TEXT,
			changes   TEXT
		)`
	case "mysql":
		ddl = `CREATE TABLE IF NOT EXISTS ` + a.table + ` (
			id        BIGINT AUTO_INCREMENT PRIMARY KEY,
			at        DATETIME NOT NULL,
			actor     VARCHAR(191),
			action    VARCHAR(32) NOT NULL,
			resource  VARCHAR(191) NOT NULL,
			record_id VARCHAR(191),
			changes   TEXT
		)`
	default:
		ddl = `CREATE TABLE IF NOT EXISTS ` + a.table + ` (
			id        INTEGER PRIMARY KEY AUTOINCREMENT,
			at        DATETIME NOT NULL,
			actor     TEXT,
			action    TEXT NOT NULL,
			resource  TEXT NOT NULL,
			record_id TEXT,
			changes   TEXT
		)`
	}

	// Look first, create when missing, and look again when the create fails:
	// several instances starting at once all migrate, and on PostgreSQL even
	// CREATE TABLE IF NOT EXISTS can lose that race (duplicate pg_type), while
	// MySQL has no CREATE INDEX IF NOT EXISTS at all.
	index := a.table + "_record"
	objects := []struct{ name, indexOn, ddl string }{
		{name: a.table, ddl: ddl},
		// The trail is read by record ("what happened to this row") far more
		// often than by anything else.
		{name: index, indexOn: a.table, ddl: `CREATE INDEX ` + index + ` ON ` + a.table + ` (resource, record_id)`},
	}
	create := func(q pglock.Querier) error {
		for _, o := range objects {
			if err := a.ensure(ctx, q, o.name, o.indexOn, o.ddl); err != nil {
				return err
			}
		}
		return nil
	}
	if a.driver != "postgres" {
		return create(a.db)
	}
	// Looking again is not enough on PostgreSQL: the loser of the race failed
	// with 42710 and did not find the winner's table (#486). So what is
	// missing is created one instance at a time.
	return pglock.Ensure(ctx, a.db, pglock.AdminSchema, func(q pglock.Querier) bool {
		for _, o := range objects {
			if ok, err := a.schemaHas(ctx, q, o.name, o.indexOn); err != nil || !ok {
				return true
			}
		}
		return false
	}, create)
}

// migrateAttempts bounds how often Migrate looks and creates again when a
// look or a create fails for a passing reason: another instance's DDL
// holding a lock (MySQL's 1213 deadlock or metadata lock wait, SQLite's
// busy database). The waits add up to well under two seconds.
const migrateAttempts = 5

// ensure makes one table or index exist: it looks, creates what is missing,
// and when either fails looks and tries again a few times, because the
// object another instance is creating at the same moment may not be visible
// yet when the first look-again runs.
func (a *Audit) ensure(ctx context.Context, q pglock.Querier, name, indexOn, ddl string) error {
	var last error
	wait := 50 * time.Millisecond
	for attempt := 1; attempt <= migrateAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("admin: migrate audit: %w", ctx.Err())
			case <-time.After(wait):
			}
			wait *= 2
		}
		exists, err := a.schemaHas(ctx, q, name, indexOn)
		if err != nil {
			last = fmt.Errorf("admin: migrate audit: looking for %s: %w", name, err)
			continue
		}
		if exists {
			return nil
		}
		if _, err := q.ExecContext(ctx, ddl); err != nil {
			last = fmt.Errorf("admin: migrate audit: %w", err)
			continue
		}
		return nil
	}
	// The last create may have lost to another instance that committed the
	// object a moment later: look once more before giving up.
	if exists, err := a.schemaHas(ctx, q, name, indexOn); err == nil && exists {
		return nil
	}
	return last
}

// schemaHas reports whether the table, or with indexOn set the index on that
// table, exists.
func (a *Audit) schemaHas(ctx context.Context, q pglock.Querier, name, indexOn string) (bool, error) {
	var (
		query string
		args  []any
	)
	switch {
	case a.driver == "postgres":
		query, args = `SELECT COUNT(*) FROM (SELECT to_regclass($1) AS rel) found WHERE rel IS NOT NULL`, []any{name}
	case a.driver == "mysql" && indexOn != "":
		query = `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`
		args = []any{indexOn, name}
	case a.driver == "mysql":
		query, args = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`, []any{name}
	case indexOn != "":
		query, args = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, []any{name}
	default:
		query, args = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, []any{name}
	}
	var n int
	if err := q.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// Record writes an entry.
func (a *Audit) Record(ctx context.Context, e Entry) error {
	if a == nil || a.db == nil {
		return nil
	}

	changes, err := json.Marshal(e.Changes)
	if err != nil {
		return err
	}

	query := `INSERT INTO ` + a.table + ` (at, actor, action, resource, record_id, changes) VALUES (?, ?, ?, ?, ?, ?)`
	if a.dialect == database.DialectDollar {
		query = `INSERT INTO ` + a.table + ` (at, actor, action, resource, record_id, changes) VALUES ($1, $2, $3, $4, $5, $6)`
	}

	_, err = a.db.ExecContext(ctx, query,
		time.Now().UTC(), e.Actor, string(e.Action), e.Resource, e.RecordID, string(changes))
	return err
}

// For returns the entries about one record, newest first.
func (a *Audit) For(ctx context.Context, resource, recordID string, limit int) ([]Entry, error) {
	if a == nil || a.db == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}

	query := `SELECT at, actor, action, record_id, changes FROM ` + a.table +
		` WHERE resource = ? AND record_id = ? ORDER BY at DESC LIMIT ?`
	if a.dialect == database.DialectDollar {
		query = `SELECT at, actor, action, record_id, changes FROM ` + a.table +
			` WHERE resource = $1 AND record_id = $2 ORDER BY at DESC LIMIT $3`
	}

	rows, err := a.db.QueryContext(ctx, query, resource, recordID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Entry
	for rows.Next() {
		var (
			e       Entry
			actor   sql.NullString
			changes sql.NullString
			action  string
		)
		if err := rows.Scan(&e.At, &actor, &action, &e.RecordID, &changes); err != nil {
			return nil, err
		}
		e.Actor = actor.String
		e.Action = Action(action)
		if changes.String != "" {
			_ = json.Unmarshal([]byte(changes.String), &e.Changes)
		}
		e.Resource = resource
		out = append(out, e)
	}
	return out, rows.Err()
}

// ByActor returns every entry actor made, newest first: what the trail
// holds about a person as the one who acted, for a data-access request
// (GDPR article 15).
func (a *Audit) ByActor(ctx context.Context, actor string) ([]Entry, error) {
	return a.entries(ctx, `actor = ?`, actor)
}

// About returns every entry about one record, newest first. Unlike For it
// has no limit, because a data-access request is answered in full.
func (a *Audit) About(ctx context.Context, resource, recordID string) ([]Entry, error) {
	return a.entries(ctx, `resource = ? AND record_id = ?`, resource, recordID)
}

// ReplaceActor puts with in place of actor in every entry actor made. For
// an erasure (GDPR article 17): the record of what was done, and when, is
// kept, and only who did it is replaced, by a pseudonym.
func (a *Audit) ReplaceActor(ctx context.Context, actor, with string) error {
	if a == nil || a.db == nil {
		return nil
	}
	_, err := a.db.ExecContext(ctx, a.rebind(`UPDATE `+a.table+` SET actor = ? WHERE actor = ?`), with, actor)
	return err
}

// Redact removes the changed values from every entry about one record: for
// the erasure of the person the record is, whose old and new values (an
// email, a name) the changes hold. What was done to the record, by whom and
// when is kept.
func (a *Audit) Redact(ctx context.Context, resource, recordID string) error {
	if a == nil || a.db == nil {
		return nil
	}
	_, err := a.db.ExecContext(ctx, a.rebind(`UPDATE `+a.table+` SET changes = NULL WHERE resource = ? AND record_id = ?`), resource, recordID)
	return err
}

// entries returns the entries matching where, newest first.
func (a *Audit) entries(ctx context.Context, where string, args ...any) ([]Entry, error) {
	if a == nil || a.db == nil {
		return nil, nil
	}
	rows, err := a.db.QueryContext(ctx, a.rebind(`SELECT at, actor, action, resource, record_id, changes FROM `+a.table+
		` WHERE `+where+` ORDER BY at DESC, id DESC`), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var (
			e                        Entry
			actor, recordID, changes sql.NullString
			action                   string
		)
		if err := rows.Scan(&e.At, &actor, &action, &e.Resource, &recordID, &changes); err != nil {
			return nil, err
		}
		e.Actor, e.Action, e.RecordID = actor.String, Action(action), recordID.String
		if changes.Valid && changes.String != "" {
			if err := json.Unmarshal([]byte(changes.String), &e.Changes); err != nil {
				return nil, err
			}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// rebind numbers the ? placeholders for PostgreSQL.
func (a *Audit) rebind(q string) string {
	if a.dialect != database.DialectDollar {
		return q
	}
	var b strings.Builder
	n := 0
	for _, r := range q {
		if r == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Prune deletes entries older than Retain. Run it from the scheduler.
func (a *Audit) Prune(ctx context.Context) (int64, error) {
	if a == nil || a.db == nil || a.Retain <= 0 {
		return 0, nil
	}

	query := `DELETE FROM ` + a.table + ` WHERE at < ?`
	if a.dialect == database.DialectDollar {
		query = `DELETE FROM ` + a.table + ` WHERE at < $1`
	}

	res, err := a.db.ExecContext(ctx, query, time.Now().UTC().Add(-a.Retain))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// diff reports what changed between two versions of a record.
//
// Only the columns that differ, and only the ones the panel was allowed to
// show: a trail that recorded every column would hold copies of the password
// hashes this package goes out of its way not to display.
func diff(before, after map[string]any, fields []Field) map[string]any {
	changes := map[string]any{}

	for _, f := range fields {
		if f.Hidden {
			continue
		}

		old, hadOld := before[f.Name]
		nw, hasNew := after[f.Name]

		switch {
		case hadOld && hasNew:
			if fmt.Sprint(old) != fmt.Sprint(nw) {
				changes[f.Name] = []any{fmt.Sprint(old), fmt.Sprint(nw)}
			}
		case hasNew:
			changes[f.Name] = []any{nil, fmt.Sprint(nw)}
		case hadOld:
			changes[f.Name] = []any{fmt.Sprint(old), nil}
		}
	}

	return changes
}
