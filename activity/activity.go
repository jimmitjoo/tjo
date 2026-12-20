// Package activity records who changed what, in the transaction that made
// the change (#173): an actor, a subject, the change set and the request's
// ID. A change that rolls back leaves no entry, and an entry that cannot be
// written fails the change, which is what separates an activity log from a
// best-effort trail.
//
//	log := activity.New(db, os.Getenv("DATABASE_TYPE"))
//	err := log.Migrate(ctx)
//
//	// in the handler, in the order's transaction:
//	err = log.Record(ctx, tx, activity.Entry{
//		Action: "order.cancelled", Subject: "order", SubjectID: id,
//		Changes: activity.Diff(before, after),
//	})
//
// The change set is redacted before it is stored, with package redact's
// defaults unless WithRedactor says otherwise, so a password or a card
// number in a diff is never written.
package activity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/reqid"
	"github.com/jimmitjoo/tjo/internal/sqlerr"
	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/redact"
	"github.com/jimmitjoo/tjo/tenant"
)

// ErrNoExecer is returned by Record without a transaction or database to
// write through: an entry is never written outside the caller's
// transaction by accident.
var ErrNoExecer = errors.New("activity: Record needs a transaction or a database to write through")

// ErrNoTenant is returned when a TenantOwned log is read or written with a
// context that carries neither a single tenant (tenant.With) nor tenant.All.
var ErrNoTenant = errors.New("activity: context has no tenant scope")

// ErrTenantMismatch is returned when an explicit tenant on Entry or ForTenant
// disagrees with the single tenant already scoped on the request context.
var ErrTenantMismatch = errors.New("activity: tenant does not match context tenant")

// ErrInvalidTenant is returned when an explicit tenant ID fails tenant.Valid.
var ErrInvalidTenant = errors.New("activity: invalid tenant ID")

// Execer is what Record writes through: the change's *sql.Tx, or a *sql.DB
// for a change made without one.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Change is one field's value before and after. A field that was added has
// a nil From, and one that was removed a nil To.
type Change struct {
	From any `json:"from"`
	To   any `json:"to"`
}

// Entry is one recorded change.
type Entry struct {
	At        time.Time
	Tenant    string // tenant.From's value when left empty; empty (NULL) under tenant.All or unscoped ctx
	Actor     string // who: WithActor's value when left empty
	Action    string // what, such as "order.cancelled"; required
	Subject   string // the kind of thing changed, such as "order"; required
	SubjectID string
	RequestID string // WithRequestID's value (populated by tjo's router and api.New) when left empty
	Changes   map[string]Change
}

// Log is an activity log on one table. Its methods are safe for concurrent
// use once it is configured.
type Log struct {
	db          *sql.DB
	driver      string // postgres, mysql or sqlite
	table       string
	clock       func() time.Time
	redactor    *redact.Redactor
	tenantOwned bool
}

// New returns a log on db, in the table tjo_activity. driver is the
// DATABASE_TYPE value.
func New(db *sql.DB, driver string) *Log {
	d := "sqlite"
	switch strings.ToLower(strings.TrimSpace(driver)) {
	case "postgres", "postgresql", "pgx":
		d = "postgres"
	case "mysql", "mariadb":
		d = "mysql"
	}
	return &Log{db: db, driver: d, table: "tjo_activity", clock: time.Now, redactor: redact.New(redact.Options{})}
}

// WithTable sets the table's name. It is part of SQL, so it is the
// application's own constant, never input.
func (l *Log) WithTable(name string) *Log {
	l.table = name
	return l
}

// WithRedactor sets how change sets are redacted; redact.Off() stores them
// as they are.
func (l *Log) WithRedactor(r *redact.Redactor) *Log {
	l.redactor = r
	return l
}

// TenantOwned makes the log fail closed with ErrNoTenant whenever Record, a
// reader, a GDPR mutator, or Prune/PrunePrefix is called with a context that
// has neither tenant.With nor tenant.All. Leave it off in single-tenant apps.
func (l *Log) TenantOwned() *Log {
	l.tenantOwned = true
	return l
}

func (l *Log) scope(ctx context.Context) (tenantID string, scoped bool, err error) {
	id, all, _ := tenant.Scope(ctx)
	if id != "" {
		return id, true, nil
	}
	if all {
		return "", false, nil
	}
	if l.tenantOwned {
		return "", false, ErrNoTenant
	}
	return "", false, nil
}

// SetClock replaces time.Now, as the application's Clock does. Nil, an
// application without a Clock, means time.Now.
func (l *Log) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	l.clock = now
}

type actorKey struct{}

// WithActor returns ctx carrying the actor that Record fills in, such as
// "user:42". The application's auth middleware calls it.
func WithActor(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, actorKey{}, actor)
}

// ActorFrom is the actor WithActor put in ctx.
func ActorFrom(ctx context.Context) string {
	s, _ := ctx.Value(actorKey{}).(string)
	return s
}

// WithRequestID returns ctx carrying the request ID that Record fills in
// when Entry.RequestID is empty. tjo's main router and api.New give every
// request an ID and set it themselves. An application with a router of its
// own, chi's middleware.RequestID on it say, calls WithRequestID in its own
// middleware. tjo's logging middleware reads the same ID.
func WithRequestID(ctx context.Context, id string) context.Context {
	return reqid.With(ctx, id)
}

// RequestIDFrom is the request ID WithRequestID put in ctx.
func RequestIDFrom(ctx context.Context) string {
	return reqid.From(ctx)
}

// Diff is what differs between before and after, field by field.
func Diff(before, after map[string]any) map[string]Change {
	out := map[string]Change{}
	for k, b := range before {
		a, ok := after[k]
		if !ok {
			out[k] = Change{From: b}
			continue
		}
		if !reflect.DeepEqual(a, b) {
			out[k] = Change{From: b, To: a}
		}
	}
	for k, a := range after {
		if _, ok := before[k]; !ok {
			out[k] = Change{To: a}
		}
	}
	return out
}

func (l *Log) bind(q string) string {
	if l.driver != "postgres" {
		return q
	}
	var b strings.Builder
	n := 0
	for _, c := range q {
		if c == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

// Record writes e through exec, which is the transaction of the change it
// records. It is not retried: a statement that failed has aborted a
// PostgreSQL transaction, so the caller retries the whole transaction.
//
// When e.Tenant is empty and ctx carries a single tenant (tenant.With), Record
// stamps it automatically; under tenant.All or an unscoped context it stays
// empty (stored as SQL NULL). An explicit e.Tenant is validated with
// tenant.Valid and refused with ErrTenantMismatch when it disagrees with a
// single-tenant context. When TenantOwned is enabled, an unscoped context
// without tenant.All or an explicit e.Tenant fails closed with ErrNoTenant.
func (l *Log) Record(ctx context.Context, exec Execer, e Entry) error {
	if exec == nil || reflect.ValueOf(exec).Kind() == reflect.Pointer && reflect.ValueOf(exec).IsNil() {
		return ErrNoExecer
	}
	if e.Action == "" || e.Subject == "" {
		return errors.New("activity: an entry needs an Action and a Subject")
	}
	ctxTenant, all, _ := tenant.Scope(ctx)
	switch {
	case e.Tenant != "":
		if !tenant.Valid(e.Tenant) {
			return ErrInvalidTenant
		}
		if ctxTenant != "" && e.Tenant != ctxTenant {
			return ErrTenantMismatch
		}
	case ctxTenant != "":
		e.Tenant = ctxTenant
	case l.tenantOwned && !all:
		return ErrNoTenant
	}
	if e.Actor == "" {
		e.Actor = ActorFrom(ctx)
	}
	if e.RequestID == "" {
		e.RequestID = RequestIDFrom(ctx)
	}
	at := e.At
	if at.IsZero() {
		at = l.clock()
	}
	changes := make(map[string]Change, len(e.Changes))
	for k, c := range e.Changes {
		changes[k] = Change{From: l.redactor.Value(k, c.From), To: l.redactor.Value(k, c.To)}
	}
	raw, err := json.Marshal(changes)
	if err != nil {
		return fmt.Errorf("activity: encode changes: %w", err)
	}
	tenantCol := sql.NullString{String: e.Tenant, Valid: e.Tenant != ""}
	_, err = exec.ExecContext(ctx, l.bind(`INSERT INTO `+l.table+
		` (at, tenant, actor, action, subject, subject_id, request_id, changes) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`),
		at.UnixMilli(), tenantCol, e.Actor, e.Action, e.Subject, e.SubjectID, e.RequestID, string(raw))
	if err != nil {
		return fmt.Errorf("activity: record: %w", err)
	}
	return nil
}

// For is the entries about one subject, newest first, at most limit (100
// when limit is not above zero). Under a single-tenant context only that
// tenant's entries are returned.
func (l *Log) For(ctx context.Context, subject, subjectID string, limit int) ([]Entry, error) {
	if limit <= 0 {
		limit = 100
	}
	return l.entries(ctx, "for", `subject = ? AND subject_id = ?`, `ORDER BY at DESC, id DESC LIMIT `+fmt.Sprint(limit), subject, subjectID)
}

// Recent returns the newest entries, at most limit (100 when limit is not
// above zero). Under a single-tenant context only that tenant's entries are
// returned; under tenant.All or an unscoped context (when not TenantOwned)
// entries across all tenants are returned.
func (l *Log) Recent(ctx context.Context, limit int) ([]Entry, error) {
	if limit <= 0 {
		limit = 100
	}
	return l.entries(ctx, "recent", "", `ORDER BY at DESC, id DESC LIMIT `+fmt.Sprint(limit))
}

// ForTenant returns the newest entries for tenantID, at most limit (100 when
// limit is not above zero). tenantID must pass tenant.Valid, and a context
// scoped to a different tenant fails closed with ErrTenantMismatch.
func (l *Log) ForTenant(ctx context.Context, tenantID string, limit int) ([]Entry, error) {
	if !tenant.Valid(tenantID) {
		return nil, ErrInvalidTenant
	}
	if ctxTenant, ok := tenant.From(ctx); ok && ctxTenant != tenantID {
		return nil, ErrTenantMismatch
	}
	if limit <= 0 {
		limit = 100
	}
	return l.scanEntries(ctx, "for tenant",
		`SELECT at, tenant, actor, action, subject, subject_id, request_id, changes FROM `+l.table+
			` WHERE tenant = ? ORDER BY at DESC, id DESC LIMIT `+fmt.Sprint(limit), tenantID)
}

// ByActor returns every entry actor made, newest first: what the log holds
// about a person as the one who acted, for a data-access request (GDPR
// article 15). Under a single-tenant context only that tenant's entries are
// returned; run unscoped or under tenant.All for a cross-tenant GDPR export.
func (l *Log) ByActor(ctx context.Context, actor string) ([]Entry, error) {
	return l.entries(ctx, "by actor", `actor = ?`, `ORDER BY at DESC, id DESC`, actor)
}

// About returns every entry about one subject, newest first. Unlike For it
// has no limit, because a data-access request is answered in full. Under a
// single-tenant context only that tenant's entries are returned; run unscoped
// or under tenant.All for a cross-tenant GDPR export.
func (l *Log) About(ctx context.Context, subject, subjectID string) ([]Entry, error) {
	return l.entries(ctx, "about", `subject = ? AND subject_id = ?`, `ORDER BY at DESC, id DESC`, subject, subjectID)
}

// ReplaceActor puts with in place of actor in every entry actor made, for
// an erasure (GDPR article 17): what was done, and when, is kept, and who
// did it is replaced by a pseudonym. Under a single-tenant context only that
// tenant's entries are updated; run unscoped or under tenant.All for a
// cross-tenant GDPR erasure.
func (l *Log) ReplaceActor(ctx context.Context, actor, with string) error {
	tid, scoped, err := l.scope(ctx)
	if err != nil {
		return fmt.Errorf("activity: replace actor: %w", err)
	}
	if scoped {
		_, err = l.db.ExecContext(ctx, l.bind(`UPDATE `+l.table+` SET actor = ? WHERE tenant = ? AND actor = ?`), with, tid, actor)
	} else {
		_, err = l.db.ExecContext(ctx, l.bind(`UPDATE `+l.table+` SET actor = ? WHERE actor = ?`), with, actor)
	}
	if err != nil {
		return fmt.Errorf("activity: replace actor: %w", err)
	}
	return nil
}

// Redact removes the changed values from every entry about one subject:
// for the erasure of the person the subject is, whose old and new values
// the changes hold. What was done, by whom and when is kept. Under a
// single-tenant context only that tenant's entries are updated; run unscoped
// or under tenant.All for a cross-tenant GDPR erasure.
func (l *Log) Redact(ctx context.Context, subject, subjectID string) error {
	tid, scoped, err := l.scope(ctx)
	if err != nil {
		return fmt.Errorf("activity: redact: %w", err)
	}
	if scoped {
		_, err = l.db.ExecContext(ctx, l.bind(`UPDATE `+l.table+` SET changes = NULL WHERE tenant = ? AND subject = ? AND subject_id = ?`), tid, subject, subjectID)
	} else {
		_, err = l.db.ExecContext(ctx, l.bind(`UPDATE `+l.table+` SET changes = NULL WHERE subject = ? AND subject_id = ?`), subject, subjectID)
	}
	if err != nil {
		return fmt.Errorf("activity: redact: %w", err)
	}
	return nil
}

// entries returns the entries matching where (plus tenant = ? when ctx has a
// single tenant) ordered by orderLimit.
func (l *Log) entries(ctx context.Context, op, where, orderLimit string, args ...any) ([]Entry, error) {
	tid, scoped, err := l.scope(ctx)
	if err != nil {
		return nil, fmt.Errorf("activity: %s: %w", op, err)
	}
	var conds []string
	var qArgs []any
	if scoped {
		conds = append(conds, "tenant = ?")
		qArgs = append(qArgs, tid)
	}
	if where != "" {
		conds = append(conds, where)
		qArgs = append(qArgs, args...)
	}
	q := `SELECT at, tenant, actor, action, subject, subject_id, request_id, changes FROM ` + l.table
	if len(conds) > 0 {
		q += ` WHERE ` + strings.Join(conds, " AND ")
	}
	if orderLimit != "" {
		q += " " + orderLimit
	}
	return l.scanEntries(ctx, op, q, qArgs...)
}

func (l *Log) scanEntries(ctx context.Context, op, query string, args ...any) ([]Entry, error) {
	rows, err := l.db.QueryContext(ctx, l.bind(query), args...)
	if err != nil {
		return nil, fmt.Errorf("activity: %s: %w", op, err)
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		var at int64
		var tenantCol, actor, requestID, changes sql.NullString
		if err := rows.Scan(&at, &tenantCol, &actor, &e.Action, &e.Subject, &e.SubjectID, &requestID, &changes); err != nil {
			return nil, fmt.Errorf("activity: %s: %w", op, err)
		}
		e.At = time.UnixMilli(at).UTC()
		e.Tenant = tenantCol.String
		e.Actor = actor.String
		e.RequestID = requestID.String
		if changes.String != "" {
			if err := json.Unmarshal([]byte(changes.String), &e.Changes); err != nil {
				return nil, fmt.Errorf("activity: %s: decode changes: %w", op, err)
			}
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("activity: %s: %w", op, err)
	}
	return out, nil
}

// Prune deletes the entries older than olderThan and says how many. Nothing
// prunes the log unless the application calls it. Under a single-tenant
// context only that tenant's entries are deleted; under tenant.All or an
// unscoped context (when not TenantOwned) retention applies table-wide.
func (l *Log) Prune(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan <= 0 {
		return 0, errors.New("activity: Prune needs an age above zero")
	}
	tid, scoped, err := l.scope(ctx)
	if err != nil {
		return 0, fmt.Errorf("activity: prune: %w", err)
	}
	cutoff := l.clock().Add(-olderThan).UnixMilli()
	var n int64
	err = sqlerr.Retry(ctx, func() error {
		var res sql.Result
		var execErr error
		if scoped {
			res, execErr = l.db.ExecContext(ctx, l.bind(`DELETE FROM `+l.table+` WHERE tenant = ? AND at < ?`), tid, cutoff)
		} else {
			res, execErr = l.db.ExecContext(ctx, l.bind(`DELETE FROM `+l.table+` WHERE at < ?`), cutoff)
		}
		if execErr != nil {
			return execErr
		}
		n, execErr = res.RowsAffected()
		return execErr
	})
	if err != nil {
		return 0, fmt.Errorf("activity: prune: %w", err)
	}
	return n, nil
}

// PrunePrefix deletes the entries whose Action starts with prefix (matched
// case-sensitively) and that are older than olderThan, and says how many. It
// is for callers that share one activity table with other writers, such as
// admin.Audit pruning its own "admin." entries without touching the
// application's. Under a single-tenant context only that tenant's entries are
// deleted.
func (l *Log) PrunePrefix(ctx context.Context, prefix string, olderThan time.Duration) (int64, error) {
	if prefix == "" {
		return 0, errors.New("activity: PrunePrefix needs a non-empty prefix")
	}
	if olderThan <= 0 {
		return 0, errors.New("activity: PrunePrefix needs an age above zero")
	}
	tid, scoped, err := l.scope(ctx)
	if err != nil {
		return 0, fmt.Errorf("activity: prune prefix: %w", err)
	}
	// Match exact prefix via SUBSTR (character count) rather than LIKE so
	// wildcard characters (%, _, !) are literal and comparison is case-sensitive
	// on every engine (MySQL/MariaDB default collations are case-insensitive).
	nRunes := utf8.RuneCountInString(prefix)
	cond := `SUBSTR(action, 1, ?) = ?`
	if l.driver == "mysql" {
		cond = `CAST(SUBSTR(action, 1, ?) AS BINARY) = CAST(? AS BINARY)`
	}
	cutoff := l.clock().Add(-olderThan).UnixMilli()
	var n int64
	err = sqlerr.Retry(ctx, func() error {
		var res sql.Result
		var execErr error
		if scoped {
			res, execErr = l.db.ExecContext(ctx, l.bind(`DELETE FROM `+l.table+` WHERE tenant = ? AND `+cond+` AND at < ?`),
				tid, nRunes, prefix, cutoff)
		} else {
			res, execErr = l.db.ExecContext(ctx, l.bind(`DELETE FROM `+l.table+` WHERE `+cond+` AND at < ?`),
				nRunes, prefix, cutoff)
		}
		if execErr != nil {
			return execErr
		}
		n, execErr = res.RowsAffected()
		return execErr
	})
	if err != nil {
		return 0, fmt.Errorf("activity: prune prefix: %w", err)
	}
	return n, nil
}

// Migrate creates the table and its indexes when they are missing, and adds
// the nullable tenant column and (tenant, at, id) index to existing tables
// without losing data. Instances starting together may all call it.
func (l *Log) Migrate(ctx context.Context) error {
	id, key, text, index, collation := "INTEGER PRIMARY KEY AUTOINCREMENT", "VARCHAR(191)", "TEXT", "", ""
	switch l.driver {
	case "postgres":
		id = "BIGSERIAL PRIMARY KEY"
	case "mysql":
		id = "BIGINT AUTO_INCREMENT PRIMARY KEY"
		// IDs are exact, as they are on the other engines: case, accents
		// and trailing spaces (#444, #603).
		var err error
		if collation, err = sqlkeys.Collation(ctx, l.db); err != nil {
			return fmt.Errorf("activity: migrate: %w", err)
		}
		key = sqlkeys.Type(collation, 191)
		text = "MEDIUMTEXT"
		index = ", INDEX " + l.table + "_subject (subject, subject_id, at), INDEX " + l.table + "_tenant (tenant, at, id)"
	}

	tableDDL := `CREATE TABLE ` + l.table + ` (id ` + id + `,
		at BIGINT NOT NULL, tenant ` + key + `, actor VARCHAR(191), action VARCHAR(191) NOT NULL,
		subject ` + key + ` NOT NULL, subject_id ` + key + ` NOT NULL, request_id VARCHAR(191),
		changes ` + text + index + `)`
	subjectIdxName := l.table + "_subject"
	subjectIdxDDL := `CREATE INDEX ` + subjectIdxName + ` ON ` + l.table + ` (subject, subject_id, at)`
	tenantIdxName := l.table + "_tenant"
	tenantIdxDDL := `CREATE INDEX ` + tenantIdxName + ` ON ` + l.table + ` (tenant, at, id)`
	addTenantDDL := `ALTER TABLE ` + l.table + ` ADD COLUMN tenant ` + key

	tableExists := func(q pglock.Querier) (bool, error) {
		query := `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`
		switch l.driver {
		case "postgres":
			query = `SELECT COUNT(*) FROM (SELECT to_regclass($1) AS rel) found WHERE rel IS NOT NULL`
		case "mysql":
			query = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`
		}
		var n int
		err := q.QueryRowContext(ctx, query, l.table).Scan(&n)
		return n > 0, err
	}
	indexExists := func(q pglock.Querier, idxName string) (bool, error) {
		switch l.driver {
		case "postgres":
			var n int
			err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT to_regclass($1) AS rel) found WHERE rel IS NOT NULL`, idxName).Scan(&n)
			return n > 0, err
		case "mysql":
			var n int
			err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`, l.table, idxName).Scan(&n)
			return n > 0, err
		default:
			var n int
			err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, idxName).Scan(&n)
			return n > 0, err
		}
	}
	columnExists := func(q pglock.Querier, col string) (bool, error) {
		switch l.driver {
		case "postgres":
			var n int
			err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2`, l.table, col).Scan(&n)
			return n > 0, err
		case "mysql":
			var n int
			err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`, l.table, col).Scan(&n)
			return n > 0, err
		default:
			rows, err := q.QueryContext(ctx, `PRAGMA table_info(`+l.table+`)`)
			if err != nil {
				return false, err
			}
			defer rows.Close()
			for rows.Next() {
				var (
					cid       int
					name, typ string
					notNull   int
					dflt      sql.NullString
					pk        int
				)
				if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
					return false, err
				}
				if strings.EqualFold(name, col) {
					return true, nil
				}
			}
			return false, rows.Err()
		}
	}

	create := func(q pglock.Querier) error {
		if err := sqlerr.Ensure(ctx, q, l.table, tableDDL, func() (bool, error) { return tableExists(q) }); err != nil {
			return fmt.Errorf("activity: migrate: %w", err)
		}
		if err := sqlerr.Ensure(ctx, q, l.table+".tenant", addTenantDDL, func() (bool, error) { return columnExists(q, "tenant") }); err != nil {
			return fmt.Errorf("activity: migrate: %w", err)
		}
		if l.driver != "mysql" {
			if err := sqlerr.Ensure(ctx, q, subjectIdxName, subjectIdxDDL, func() (bool, error) { return indexExists(q, subjectIdxName) }); err != nil {
				return fmt.Errorf("activity: migrate: %w", err)
			}
		}
		if err := sqlerr.Ensure(ctx, q, tenantIdxName, tenantIdxDDL, func() (bool, error) { return indexExists(q, tenantIdxName) }); err != nil {
			return fmt.Errorf("activity: migrate: %w", err)
		}
		return nil
	}
	if l.driver == "mysql" {
		if err := create(l.db); err != nil {
			return err
		}
		// A table made before #444 is said how to convert, never converted.
		return sqlkeys.Advise(ctx, l.db, "activity", collation, sqlkeys.Table{Name: l.table, Columns: []sqlkeys.Column{
			{Name: "subject", Size: 191}, {Name: "subject_id", Size: 191}, {Name: "tenant", Size: 191}}})
	}
	if l.driver != "postgres" {
		return create(l.db)
	}
	return pglock.Ensure(ctx, l.db, pglock.ActivitySchema, func(q pglock.Querier) bool {
		if ok, err := tableExists(q); err != nil || !ok {
			return true
		}
		if ok, err := columnExists(q, "tenant"); err != nil || !ok {
			return true
		}
		if ok, err := indexExists(q, subjectIdxName); err != nil || !ok {
			return true
		}
		if ok, err := indexExists(q, tenantIdxName); err != nil || !ok {
			return true
		}
		return false
	}, create)
}
