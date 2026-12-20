package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/activity"
	"github.com/jimmitjoo/tjo/internal/sqlerr"
	"github.com/jimmitjoo/tjo/tenant"
)

// adminActionPrefix namespaces admin panel writes inside the shared
// activity.Log table so application entries and admin entries can coexist
// and admin.Audit.Prune only deletes admin entries.
const adminActionPrefix = "admin."

// Audit records who changed what, backed by activity.Log.
//
// The question an admin panel eventually produces is "who deleted that", and it
// can only be answered if the answer was written down before it was asked. One
// row per write, with the changed columns and nothing else: storing whole
// records would turn the trail into a second copy of every table, including the
// columns this package refuses to display.
type Audit struct {
	db  *sql.DB
	log *activity.Log

	// Retain bounds how long admin entries are kept. Zero keeps them forever,
	// which is a decision rather than a default: an audit trail that a cleanup
	// job truncates is not one.
	Retain time.Duration
}

// NewAudit returns an audit trail backed by activity.New(db, driver) on the
// default tjo_activity table.
//
// driver is the DATABASE_TYPE value.
func NewAudit(db *sql.DB, driver string) *Audit {
	return &Audit{
		db:  db,
		log: activity.New(db, driver),
	}
}

// NewAuditOn returns an audit trail backed by an existing, pre-configured
// activity.Log (such as one with a custom table, clock or redactor). Both db
// and log must point to the same database.
func NewAuditOn(db *sql.DB, log *activity.Log) *Audit {
	return &Audit{
		db:  db,
		log: log,
	}
}

// WithTable overrides the underlying activity table name.
func (a *Audit) WithTable(name string) *Audit {
	if a != nil && a.log != nil {
		a.log.WithTable(name)
	}
	return a
}

// TenantOwned marks this audit trail as belonging to a multi-tenant
// application (#603): reads, writes, redactions and prunes with an unscoped
// context fail closed with activity.ErrNoTenant unless the caller passes a
// single-tenant context (tenant.With), tenant.All(ctx, reason), or an explicit
// Entry.Tenant on Record.
//
// admin.New enables TenantOwned automatically on the default Audit it creates
// when Config.Tenancy is set.
func (a *Audit) TenantOwned() *Audit {
	if a != nil && a.log != nil {
		a.log.TenantOwned()
	}
	return a
}

// Entry is one recorded change.
type Entry struct {
	At       time.Time
	Actor    string
	Action   Action
	Resource string
	RecordID string

	// Tenant identifies the tenant this entry belongs to (#603). Empty on
	// non-tenanted panels and on cross-tenant entries that do not act on a
	// single tenant's record (such as a CrossTenant export). When empty on
	// Record, the underlying activity.Log stamps tenant.From(ctx) if set.
	Tenant string

	// Changes holds only what differed, as column -> [before, after]. A create
	// records the values it set; a delete records the record as it was.
	Changes map[string]any
}

// Migrate creates the underlying activity table and its index if missing.
func (a *Audit) Migrate(ctx context.Context) error {
	if a == nil || a.db == nil || a.log == nil {
		return nil
	}
	return a.log.Migrate(ctx)
}

// Record writes an entry to the activity log under an "admin." action prefix.
func (a *Audit) Record(ctx context.Context, e Entry) error {
	if a == nil || a.db == nil || a.log == nil {
		return nil
	}
	return a.log.Record(ctx, a.db, activity.Entry{
		At:        e.At,
		Actor:     e.Actor,
		Action:    prefixAdminAction(e.Action),
		Subject:   e.Resource,
		SubjectID: e.RecordID,
		Tenant:    e.Tenant,
		Changes:   encodeAuditChanges(e.Changes),
	})
}

// Recent returns the most recent entries visible under ctx, newest first.
// Under a single-tenant context only that tenant's entries are returned.
// Non-positive limit defaults to 100 (matching activity.Log.Recent).
func (a *Audit) Recent(ctx context.Context, limit int) ([]Entry, error) {
	if a == nil || a.db == nil || a.log == nil {
		return nil, nil
	}
	entries, err := a.log.Recent(ctx, limit)
	if err != nil {
		return nil, err
	}
	return decodeAuditEntries(entries), nil
}

// ForTenant returns the most recent entries belonging to tenantID, newest
// first. Under a single-tenant context for another tenant it returns
// activity.ErrTenantMismatch. Non-positive limit defaults to 100 (matching
// activity.Log.ForTenant).
func (a *Audit) ForTenant(ctx context.Context, tenantID string, limit int) ([]Entry, error) {
	if a == nil || a.db == nil || a.log == nil {
		return nil, nil
	}
	entries, err := a.log.ForTenant(ctx, tenantID, limit)
	if err != nil {
		return nil, err
	}
	return decodeAuditEntries(entries), nil
}

// For returns the entries about one record, newest first. Under a
// single-tenant context only that tenant's entries are returned.
func (a *Audit) For(ctx context.Context, resource, recordID string, limit int) ([]Entry, error) {
	if a == nil || a.db == nil || a.log == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	entries, err := a.log.For(ctx, resource, recordID, limit)
	if err != nil {
		return nil, err
	}
	return decodeAuditEntries(entries), nil
}

// ByActor returns every entry actor made, newest first: what the trail
// holds about a person as the one who acted, for a data-access request
// (GDPR article 15). Under a single-tenant context only that tenant's entries
// are returned; run unscoped (or under tenant.All when TenantOwned is enabled)
// for a complete cross-tenant GDPR export.
func (a *Audit) ByActor(ctx context.Context, actor string) ([]Entry, error) {
	if a == nil || a.db == nil || a.log == nil {
		return nil, nil
	}
	entries, err := a.log.ByActor(ctx, actor)
	if err != nil {
		return nil, err
	}
	return decodeAuditEntries(entries), nil
}

// About returns every entry about one record, newest first. Unlike For it
// has no limit, because a data-access request is answered in full. Under a
// single-tenant context only that tenant's entries are returned; run unscoped
// (or under tenant.All when TenantOwned is enabled) for a complete
// cross-tenant GDPR export.
func (a *Audit) About(ctx context.Context, resource, recordID string) ([]Entry, error) {
	if a == nil || a.db == nil || a.log == nil {
		return nil, nil
	}
	entries, err := a.log.About(ctx, resource, recordID)
	if err != nil {
		return nil, err
	}
	return decodeAuditEntries(entries), nil
}

// ReplaceActor puts with in place of actor in every entry actor made. For
// an erasure (GDPR article 17): the record of what was done, and when, is
// kept, and only who did it is replaced, by a pseudonym. Under a single-tenant
// context only that tenant's entries are updated; run unscoped (or under
// tenant.All when TenantOwned is enabled) for a complete cross-tenant erasure.
func (a *Audit) ReplaceActor(ctx context.Context, actor, with string) error {
	if a == nil || a.db == nil || a.log == nil {
		return nil
	}
	return a.log.ReplaceActor(ctx, actor, with)
}

// Redact removes the changed values from every entry about one record: for
// the erasure of the person the record is, whose old and new values (an
// email, a name) the changes hold. What was done to the record, by whom and
// when is kept. Under a single-tenant context only that tenant's entries are
// redacted; run unscoped (or under tenant.All when TenantOwned is enabled) for
// a complete cross-tenant erasure.
func (a *Audit) Redact(ctx context.Context, resource, recordID string) error {
	if a == nil || a.db == nil || a.log == nil {
		return nil
	}
	return a.log.Redact(ctx, resource, recordID)
}

// Prune deletes admin entries ("admin.*") older than Retain without touching
// application entries in the shared activity table. Run it from the scheduler.
func (a *Audit) Prune(ctx context.Context) (int64, error) {
	if a == nil || a.db == nil || a.log == nil || a.Retain <= 0 {
		return 0, nil
	}
	return a.log.PrunePrefix(ctx, adminActionPrefix, a.Retain)
}

type legacyAuditRow struct {
	id    int64
	entry Entry
}

// CopyFrom moves entries from a legacy tjo_admin_audit table into this
// Audit's activity log, preserving timestamps, prefixing actions with
// "admin.", and passing change sets through the activity log's redactor.
// Each batch is recorded and deleted from oldTable in a single transaction,
// leaving oldTable empty once complete so re-running after an interrupted
// upgrade or a GDPR erasure never duplicates or resurrects entries.
func (a *Audit) CopyFrom(ctx context.Context, oldTable string) (int64, error) {
	if a == nil || a.db == nil || a.log == nil {
		return 0, nil
	}
	if !validAuditTable(oldTable) {
		return 0, fmt.Errorf("admin: invalid legacy audit table name %q", oldTable)
	}

	const batchSize = 500
	var moved int64
	for {
		// Always read the lowest-id batch still in oldTable; each committed
		// batch deletes the rows it moved so the next iteration advances
		// cleanly and a re-run after an interruption picks up where it stopped.
		q := `SELECT id, at, actor, action, resource, record_id, changes FROM ` + oldTable +
			` ORDER BY id ASC LIMIT ` + strconv.Itoa(batchSize)

		rows, err := a.db.QueryContext(ctx, q)
		if err != nil {
			return moved, fmt.Errorf("admin: copy audit from %s: %w", oldTable, err)
		}
		var batch []legacyAuditRow
		for rows.Next() {
			var (
				id                       int64
				atRaw                    any
				actor, recordID, changes sql.NullString
				action, resource         string
			)
			if err := rows.Scan(&id, &atRaw, &actor, &action, &resource, &recordID, &changes); err != nil {
				_ = rows.Close()
				return moved, fmt.Errorf("admin: copy audit from %s: %w", oldTable, err)
			}
			at, err := parseLegacyTime(atRaw)
			if err != nil {
				_ = rows.Close()
				return moved, fmt.Errorf("admin: copy audit row %d: %w", id, err)
			}
			var ch map[string]any
			if changes.Valid && changes.String != "" {
				if err := json.Unmarshal([]byte(changes.String), &ch); err != nil {
					_ = rows.Close()
					return moved, fmt.Errorf("admin: copy audit row %d changes: %w", id, err)
				}
			}
			batch = append(batch, legacyAuditRow{
				id: id,
				entry: Entry{
					At:       at,
					Actor:    actor.String,
					Action:   Action(action),
					Resource: resource,
					RecordID: recordID.String,
					Changes:  ch,
				},
			})
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return moved, fmt.Errorf("admin: copy audit from %s: %w", oldTable, rowsErr)
		}
		if len(batch) == 0 {
			return moved, nil
		}

		n, err := a.moveBatch(ctx, oldTable, batch)
		if err != nil {
			return moved, err
		}
		moved += n
	}
}

// copyRecordContext preserves cancellation and deadlines from ctx while hiding
// ambient WithActor / WithRequestID values so historical legacy rows with an
// empty actor or no request ID do not inherit the migration caller's context.
type copyRecordContext struct{ context.Context }

func (copyRecordContext) Value(any) any { return nil }

func (a *Audit) moveBatch(ctx context.Context, oldTable string, batch []legacyAuditRow) (int64, error) {
	var batchMoved int64
	err := sqlerr.Retry(ctx, func() error {
		tx, err := a.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("admin: copy audit begin tx: %w", err)
		}
		defer tx.Rollback()

		var recordCtx context.Context = copyRecordContext{ctx}
		if _, all, reason := tenant.Scope(ctx); all {
			recordCtx = tenant.All(recordCtx, reason)
		}
		var n int64
		for _, row := range batch {
			// Delete first and check RowsAffected so concurrent CopyFrom
			// callers (such as multiple instances starting together) never
			// record the same legacy row twice.
			res, err := tx.ExecContext(ctx, `DELETE FROM `+oldTable+` WHERE id = `+strconv.FormatInt(row.id, 10))
			if err != nil {
				return fmt.Errorf("admin: copy audit delete legacy row %d: %w", row.id, err)
			}
			aff, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("admin: copy audit delete legacy row %d rows affected: %w", row.id, err)
			}
			if aff == 0 {
				continue
			}

			e := row.entry
			if err := a.log.Record(recordCtx, tx, activity.Entry{
				At:        e.At,
				Actor:     e.Actor,
				Action:    prefixAdminAction(e.Action),
				Subject:   e.Resource,
				SubjectID: e.RecordID,
				Changes:   encodeAuditChanges(e.Changes),
			}); err != nil {
				return fmt.Errorf("admin: copy audit row %d: %w", row.id, err)
			}
			n++
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("admin: copy audit commit: %w", err)
		}
		batchMoved = n
		return nil
	})
	if err != nil {
		return 0, err
	}
	return batchMoved, nil
}

func prefixAdminAction(a Action) string {
	if a == "" {
		return ""
	}
	s := string(a)
	if strings.HasPrefix(s, adminActionPrefix) {
		return s
	}
	return adminActionPrefix + s
}

func encodeAuditChanges(in map[string]any) map[string]activity.Change {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]activity.Change, len(in))
	for k, v := range in {
		if pair, ok := v.([]any); ok && len(pair) == 2 {
			out[k] = activity.Change{From: pair[0], To: pair[1]}
			continue
		}
		out[k] = activity.Change{To: v}
	}
	return out
}

func decodeAuditEntries(entries []activity.Entry) []Entry {
	if len(entries) == 0 {
		return nil
	}
	out := make([]Entry, len(entries))
	for i, e := range entries {
		out[i] = decodeAuditEntry(e)
	}
	return out
}

func decodeAuditEntry(e activity.Entry) Entry {
	action := Action(strings.TrimPrefix(e.Action, adminActionPrefix))
	return Entry{
		At:       e.At,
		Actor:    e.Actor,
		Action:   action,
		Resource: e.Subject,
		RecordID: e.SubjectID,
		Tenant:   e.Tenant,
		Changes:  decodeAuditChanges(action, e.Changes),
	}
}

func decodeAuditChanges(action Action, in map[string]activity.Change) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	pairAction := action == ActionCreate || action == ActionUpdate || action == ActionDelete
	for k, c := range in {
		if pairAction {
			if c.From == nil && auditMeta(action, k, c.To, len(in)) {
				out[k] = c.To
				continue
			}
			out[k] = []any{c.From, c.To}
			continue
		}
		if c.From != nil {
			out[k] = []any{c.From, c.To}
			continue
		}
		out[k] = c.To
	}
	return out
}

func validAuditTable(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		isLetter := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_'
		isDigit := r >= '0' && r <= '9'
		if !isLetter && !(i > 0 && isDigit) {
			return false
		}
	}
	return true
}

func parseLegacyTime(v any) (time.Time, error) {
	switch t := v.(type) {
	case time.Time:
		return t.UTC(), nil
	case int64:
		return time.UnixMilli(t).UTC(), nil
	case []byte:
		return parseLegacyTimeString(string(t))
	case string:
		return parseLegacyTimeString(t)
	default:
		return time.Time{}, fmt.Errorf("unsupported timestamp %T", v)
	}
}

func parseLegacyTimeString(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, " m="); i > 0 {
		s = s[:i]
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05.999999999 +0000 UTC",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognised timestamp %q", s)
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
