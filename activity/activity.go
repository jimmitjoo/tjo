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
)

// ErrNoExecer is returned by Record without a transaction or database to
// write through: an entry is never written outside the caller's
// transaction by accident.
var ErrNoExecer = errors.New("activity: Record needs a transaction or a database to write through")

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
	db       *sql.DB
	driver   string // postgres, mysql or sqlite
	table    string
	clock    func() time.Time
	redactor *redact.Redactor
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
// when Entry.RequestID is empty. tjo's main router and api.New set this
// automatically from chi's middleware.RequestID; applications with a custom
// router call WithRequestID in their own middleware.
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
func (l *Log) Record(ctx context.Context, exec Execer, e Entry) error {
	if exec == nil || reflect.ValueOf(exec).Kind() == reflect.Pointer && reflect.ValueOf(exec).IsNil() {
		return ErrNoExecer
	}
	if e.Action == "" || e.Subject == "" {
		return errors.New("activity: an entry needs an Action and a Subject")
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
	_, err = exec.ExecContext(ctx, l.bind(`INSERT INTO `+l.table+
		` (at, actor, action, subject, subject_id, request_id, changes) VALUES (?, ?, ?, ?, ?, ?, ?)`),
		at.UnixMilli(), e.Actor, e.Action, e.Subject, e.SubjectID, e.RequestID, string(raw))
	if err != nil {
		return fmt.Errorf("activity: record: %w", err)
	}
	return nil
}

// For is the entries about one subject, newest first, at most limit (100
// when limit is not above zero).
func (l *Log) For(ctx context.Context, subject, subjectID string, limit int) ([]Entry, error) {
	if limit <= 0 {
		limit = 100
	}
	return l.entries(ctx, "for", `subject = ? AND subject_id = ? ORDER BY at DESC, id DESC LIMIT `+fmt.Sprint(limit), subject, subjectID)
}

// ByActor returns every entry actor made, newest first: what the log holds
// about a person as the one who acted, for a data-access request (GDPR
// article 15).
func (l *Log) ByActor(ctx context.Context, actor string) ([]Entry, error) {
	return l.entries(ctx, "by actor", `actor = ? ORDER BY at DESC, id DESC`, actor)
}

// About returns every entry about one subject, newest first. Unlike For it
// has no limit, because a data-access request is answered in full.
func (l *Log) About(ctx context.Context, subject, subjectID string) ([]Entry, error) {
	return l.entries(ctx, "about", `subject = ? AND subject_id = ? ORDER BY at DESC, id DESC`, subject, subjectID)
}

// ReplaceActor puts with in place of actor in every entry actor made, for
// an erasure (GDPR article 17): what was done, and when, is kept, and who
// did it is replaced by a pseudonym.
func (l *Log) ReplaceActor(ctx context.Context, actor, with string) error {
	if _, err := l.db.ExecContext(ctx, l.bind(`UPDATE `+l.table+` SET actor = ? WHERE actor = ?`), with, actor); err != nil {
		return fmt.Errorf("activity: replace actor: %w", err)
	}
	return nil
}

// Redact removes the changed values from every entry about one subject:
// for the erasure of the person the subject is, whose old and new values
// the changes hold. What was done, by whom and when is kept.
func (l *Log) Redact(ctx context.Context, subject, subjectID string) error {
	if _, err := l.db.ExecContext(ctx, l.bind(`UPDATE `+l.table+` SET changes = NULL WHERE subject = ? AND subject_id = ?`), subject, subjectID); err != nil {
		return fmt.Errorf("activity: redact: %w", err)
	}
	return nil
}

// entries returns the entries matching rest, which follows WHERE.
func (l *Log) entries(ctx context.Context, op, rest string, args ...any) ([]Entry, error) {
	rows, err := l.db.QueryContext(ctx, l.bind(`SELECT at, actor, action, subject, subject_id, request_id, changes FROM `+l.table+
		` WHERE `+rest), args...)
	if err != nil {
		return nil, fmt.Errorf("activity: %s: %w", op, err)
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		var at int64
		var actor, requestID, changes sql.NullString
		if err := rows.Scan(&at, &actor, &e.Action, &e.Subject, &e.SubjectID, &requestID, &changes); err != nil {
			return nil, fmt.Errorf("activity: %s: %w", op, err)
		}
		e.At, e.Actor, e.RequestID = time.UnixMilli(at).UTC(), actor.String, requestID.String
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
// prunes the log unless the application calls it.
func (l *Log) Prune(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan <= 0 {
		return 0, errors.New("activity: Prune needs an age above zero")
	}
	var n int64
	err := sqlerr.Retry(ctx, func() error {
		res, err := l.db.ExecContext(ctx, l.bind(`DELETE FROM `+l.table+` WHERE at < ?`), l.clock().Add(-olderThan).UnixMilli())
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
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
// application's.
func (l *Log) PrunePrefix(ctx context.Context, prefix string, olderThan time.Duration) (int64, error) {
	if prefix == "" {
		return 0, errors.New("activity: PrunePrefix needs a non-empty prefix")
	}
	if olderThan <= 0 {
		return 0, errors.New("activity: PrunePrefix needs an age above zero")
	}
	// Match exact prefix via SUBSTR (character count) rather than LIKE so
	// wildcard characters (%, _, !) are literal and comparison is case-sensitive
	// on every engine (MySQL/MariaDB default collations are case-insensitive).
	nRunes := utf8.RuneCountInString(prefix)
	cond := `SUBSTR(action, 1, ?) = ?`
	if l.driver == "mysql" {
		cond = `CAST(SUBSTR(action, 1, ?) AS BINARY) = CAST(? AS BINARY)`
	}
	var n int64
	err := sqlerr.Retry(ctx, func() error {
		res, err := l.db.ExecContext(ctx, l.bind(`DELETE FROM `+l.table+` WHERE `+cond+` AND at < ?`),
			nRunes, prefix, l.clock().Add(-olderThan).UnixMilli())
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("activity: prune prefix: %w", err)
	}
	return n, nil
}

// Migrate creates the table and its index when they are missing. Instances
// starting together may all call it.
func (l *Log) Migrate(ctx context.Context) error {
	id, key, text, index, collation := "INTEGER PRIMARY KEY AUTOINCREMENT", "VARCHAR(191)", "TEXT", "", ""
	switch l.driver {
	case "postgres":
		id = "BIGSERIAL PRIMARY KEY"
	case "mysql":
		id = "BIGINT AUTO_INCREMENT PRIMARY KEY"
		// IDs are exact, as they are on the other engines: case, accents
		// and trailing spaces (#444).
		var err error
		if collation, err = sqlkeys.Collation(ctx, l.db); err != nil {
			return fmt.Errorf("activity: migrate: %w", err)
		}
		key = sqlkeys.Type(collation, 191)
		text = "MEDIUMTEXT"
		index = ", INDEX " + l.table + "_subject (subject, subject_id, at)"
	}
	objects := []struct{ name, ddl string }{{l.table, `CREATE TABLE ` + l.table + ` (id ` + id + `,
		at BIGINT NOT NULL, actor VARCHAR(191), action VARCHAR(191) NOT NULL,
		subject ` + key + ` NOT NULL, subject_id ` + key + ` NOT NULL, request_id VARCHAR(191),
		changes ` + text + index + `)`}}
	if l.driver != "mysql" {
		objects = append(objects, struct{ name, ddl string }{l.table + "_subject",
			`CREATE INDEX ` + l.table + `_subject ON ` + l.table + ` (subject, subject_id, at)`})
	}
	exists := func(q pglock.Querier, name string) (bool, error) {
		query := `SELECT COUNT(*) FROM sqlite_master WHERE name = ?`
		switch l.driver {
		case "postgres":
			query = `SELECT COUNT(*) FROM (SELECT to_regclass($1) AS rel) found WHERE rel IS NOT NULL`
		case "mysql":
			query = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`
		}
		var n int
		err := q.QueryRowContext(ctx, query, name).Scan(&n)
		return n > 0, err
	}
	create := func(q pglock.Querier) error {
		for _, o := range objects {
			if err := sqlerr.Ensure(ctx, q, o.name, o.ddl, func() (bool, error) { return exists(q, o.name) }); err != nil {
				return fmt.Errorf("activity: migrate: %w", err)
			}
		}
		return nil
	}
	if l.driver == "mysql" {
		if err := create(l.db); err != nil {
			return err
		}
		// A table made before #444 is said how to convert, never converted.
		return sqlkeys.Advise(ctx, l.db, "activity", collation, sqlkeys.Table{Name: l.table, Columns: []sqlkeys.Column{
			{Name: "subject", Size: 191}, {Name: "subject_id", Size: 191}}})
	}
	if l.driver != "postgres" {
		return create(l.db)
	}
	return pglock.Ensure(ctx, l.db, pglock.ActivitySchema, func(q pglock.Querier) bool {
		for _, o := range objects {
			if ok, err := exists(q, o.name); err != nil || !ok {
				return true
			}
		}
		return false
	}, create)
}
