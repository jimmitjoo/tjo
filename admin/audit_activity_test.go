package admin_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jimmitjoo/tjo/activity"
	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/redact"
)

func auditActivityDriver(k testdb.Kind) string {
	switch k {
	case testdb.KindPostgres:
		return "postgres"
	case testdb.KindMySQL:
		return "mysql"
	}
	return "sqlite"
}

func auditRebind(k testdb.Kind, q string) string {
	if k != testdb.KindPostgres {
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

// Fail-first regression (#173 PR 2): admin mutations must write to activity.Log
// (tjo_activity) with "admin." action prefix, chi request ID, and PII redaction.
func TestAuditWritesToActivityTableWithRedactionAndRequestID(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		driver := auditActivityDriver(e.Kind)
		ctx := context.Background()

		if _, err := db.Exec(`CREATE TABLE notes (id INTEGER PRIMARY KEY, body VARCHAR(255) NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO notes (id, body) VALUES (1, 'before')`); err != nil {
			t.Fatal(err)
		}

		table := fmt.Sprintf("tjo_act_adm_%d", time.Now().UnixNano()%1_000_000_000)
		t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })

		actLog := activity.New(db, driver).WithTable(table)
		audit := admin.NewAudit(db, driver).WithTable(table)
		if err := audit.Migrate(ctx); err != nil {
			t.Fatalf("Audit.Migrate: %v", err)
		}

		type note struct {
			ID   int64  `db:"id"`
			Body string `db:"body"`
		}
		panel := admin.New(admin.Config{
			DB:         db,
			Driver:     driver,
			Audit:      audit,
			Authorizer: admin.AllowAll,
			Actor:      func(admin.Context) string { return "admin:42" },
		})
		panel.Register(admin.Resource{
			Model: note{},
			Table: "notes",
		})
		if err := panel.Err(); err != nil {
			t.Fatalf("panel.Err(): %v", err)
		}

		r := chi.NewRouter()
		r.Use(middleware.RequestID)
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := activity.WithRequestID(r.Context(), middleware.GetReqID(r.Context()))
				next.ServeHTTP(w, r.WithContext(ctx))
			})
		})
		r.Mount("/admin", http.StripPrefix("/admin", panel.Handler("/admin")))

		form := url.Values{"body": {"card 4242 4242 4242 4242"}}.Encode()
		req := httptest.NewRequest(http.MethodPost, "/admin/r/notes/1", strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("POST /admin/r/notes/1 = %d %s, want 303", rec.Code, rec.Body.String())
		}

		// activity.Log.For must read the admin entry from the shared table with
		// "admin.update", chi RequestID, and redacted card number.
		actEntries, err := actLog.For(ctx, "notes", "1", 10)
		if err != nil {
			t.Fatalf("activity.Log.For: %v", err)
		}
		if len(actEntries) != 1 {
			t.Fatalf("activity entries = %d, want 1", len(actEntries))
		}
		ae := actEntries[0]
		if ae.Action != "admin.update" || ae.Actor != "admin:42" || ae.RequestID == "" {
			t.Errorf("activity entry = %+v, want Action=admin.update Actor=admin:42 non-empty RequestID", ae)
		}
		if gotTo := fmt.Sprint(ae.Changes["body"].To); strings.Contains(gotTo, "4242 4242 4242 4242") {
			t.Errorf("card number leaked into activity log: %q", gotTo)
		}

		// admin.Audit.For must decode the same entry back into admin.ActionUpdate
		// with the [before, after] pair shape.
		admEntries, err := audit.For(ctx, "notes", "1", 10)
		if err != nil || len(admEntries) != 1 {
			t.Fatalf("audit.For = %+v, %v", admEntries, err)
		}
		if admEntries[0].Action != admin.ActionUpdate {
			t.Errorf("audit Action = %q, want %q", admEntries[0].Action, admin.ActionUpdate)
		}
		pair, ok := admEntries[0].Changes["body"].([]any)
		if !ok || len(pair) != 2 || pair[0] != "before" {
			t.Errorf("audit Changes[body] = %#v, want 2-element slice with before", admEntries[0].Changes["body"])
		}
	})
}

// Audit.Prune deletes only "admin.*" entries older than Retain, leaving
// application activity entries in the shared table untouched.
func TestAuditPruneLeavesAppActivityUntouched(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		driver := auditActivityDriver(e.Kind)
		ctx := context.Background()

		table := fmt.Sprintf("tjo_act_prune_%d", time.Now().UnixNano()%1_000_000_000)
		t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })

		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		actLog := activity.New(db, driver).WithTable(table)
		actLog.SetClock(func() time.Time { return now })

		audit := admin.NewAuditOn(db, actLog)
		audit.Retain = time.Hour
		if err := audit.Migrate(ctx); err != nil {
			t.Fatalf("Migrate: %v", err)
		}

		// Application entry older than Retain must survive Audit.Prune.
		if err := actLog.Record(ctx, db, activity.Entry{
			At:        now.Add(-2 * time.Hour),
			Actor:     "user:9",
			Action:    "order.cancelled",
			Subject:   "orders",
			SubjectID: "42",
			Changes:   map[string]activity.Change{"status": {From: "open", To: "cancelled"}},
		}); err != nil {
			t.Fatalf("actLog.Record: %v", err)
		}
		// Old admin entry must be pruned.
		if err := audit.Record(ctx, admin.Entry{
			At:       now.Add(-2 * time.Hour),
			Actor:    "admin:1",
			Action:   admin.ActionUpdate,
			Resource: "orders",
			RecordID: "42",
			Changes:  map[string]any{"note": []any{"a", "b"}},
		}); err != nil {
			t.Fatalf("audit.Record old: %v", err)
		}
		// Recent admin entry must survive.
		if err := audit.Record(ctx, admin.Entry{
			At:       now.Add(-5 * time.Minute),
			Actor:    "admin:1",
			Action:   admin.RunAction("refund"),
			Resource: "orders",
			RecordID: "42",
			Changes:  map[string]any{"result": "ok"},
		}); err != nil {
			t.Fatalf("audit.Record recent: %v", err)
		}

		deleted, err := audit.Prune(ctx)
		if err != nil {
			t.Fatalf("Audit.Prune: %v", err)
		}
		if deleted != 1 {
			t.Fatalf("Audit.Prune deleted %d, want 1", deleted)
		}

		remaining, err := actLog.About(ctx, "orders", "42")
		if err != nil {
			t.Fatalf("actLog.About: %v", err)
		}
		if len(remaining) != 2 {
			t.Fatalf("remaining = %d (%+v), want 2", len(remaining), remaining)
		}
		seen := map[string]bool{}
		for _, r := range remaining {
			seen[r.Action] = true
		}
		if !seen["order.cancelled"] || !seen["admin.run:refund"] {
			t.Errorf("remaining actions = %+v, want order.cancelled and admin.run:refund", seen)
		}
	})
}

// NewAuditOn shares the caller's configured activity.Log (clock, redactor,
// table) and preserves every admin action's decode shape across create,
// update, single delete, bulk delete, export, row actions, and legacy
// bulk_action updates.
func TestAuditNewAuditOnSharesLogAndDecodesAllActionShapes(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		driver := auditActivityDriver(e.Kind)
		ctx := context.Background()

		// Default table for NewAudit is tjo_activity.
		defAudit := admin.NewAudit(db, driver)
		if err := defAudit.Migrate(ctx); err != nil {
			t.Fatalf("default Migrate: %v", err)
		}
		if err := defAudit.Record(ctx, admin.Entry{
			Actor:    "admin:1",
			Action:   admin.ActionCreate,
			Resource: "items",
			RecordID: "1",
			Changes:  map[string]any{"name": []any{nil, "Widget"}},
		}); err != nil {
			t.Fatalf("default Record: %v", err)
		}
		defEntries, err := activity.New(db, driver).For(ctx, "items", "1", 5)
		if err != nil || len(defEntries) != 1 || defEntries[0].Action != "admin.create" {
			t.Fatalf("default tjo_activity entries = %+v, %v; want 1 admin.create", defEntries, err)
		}

		// Custom table + custom clock + custom redactor via NewAuditOn.
		table := fmt.Sprintf("tjo_act_shared_%d", time.Now().UnixNano()%1_000_000_000)
		t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })

		fixed := time.Date(2026, 7, 1, 9, 30, 0, 0, time.UTC)
		actLog := activity.New(db, driver).
			WithTable(table).
			WithRedactor(redact.New(redact.Options{Keys: []string{"iban"}}))
		actLog.SetClock(func() time.Time { return fixed })

		audit := admin.NewAuditOn(db, actLog)
		if err := audit.Migrate(ctx); err != nil {
			t.Fatalf("shared Migrate: %v", err)
		}

		cases := []struct {
			name   string
			entry  admin.Entry
			verify func(t *testing.T, got admin.Entry, raw activity.Entry)
		}{
			{
				name: "create_with_custom_redactor_and_clock",
				entry: admin.Entry{
					Actor: "admin:1", Action: admin.ActionCreate, Resource: "accounts", RecordID: "c1",
					Changes: map[string]any{
						"iban":  []any{nil, "SE4550000000058398257466"},
						"label": []any{nil, "Main"},
					},
				},
				verify: func(t *testing.T, got admin.Entry, raw activity.Entry) {
					if raw.Action != "admin.create" || !raw.At.Equal(fixed) {
						t.Errorf("raw = %+v, want action=admin.create at=%v", raw, fixed)
					}
					ibanPair, ok := got.Changes["iban"].([]any)
					if !ok || len(ibanPair) != 2 || ibanPair[1] != redact.Redacted {
						t.Errorf("create iban = %#v, want 2-element pair with %q", got.Changes["iban"], redact.Redacted)
					}
					labelPair, ok := got.Changes["label"].([]any)
					if !ok || len(labelPair) != 2 || labelPair[0] != nil || labelPair[1] != "Main" {
						t.Errorf("create label = %#v, want [nil, Main]", got.Changes["label"])
					}
				},
			},
			{
				name: "single_delete_pair",
				entry: admin.Entry{
					Actor: "admin:1", Action: admin.ActionDelete, Resource: "accounts", RecordID: "d1",
					Changes: map[string]any{"title": []any{"Old", nil}},
				},
				verify: func(t *testing.T, got admin.Entry, raw activity.Entry) {
					if raw.Action != "admin.delete" || got.Action != admin.ActionDelete {
						t.Errorf("action raw=%q got=%q", raw.Action, got.Action)
					}
					pair, ok := got.Changes["title"].([]any)
					if !ok || len(pair) != 2 || pair[0] != "Old" || pair[1] != nil {
						t.Errorf("single delete title = %#v, want [Old, nil]", got.Changes["title"])
					}
				},
			},
			{
				name: "bulk_delete_scalar",
				entry: admin.Entry{
					Actor: "admin:1", Action: admin.ActionDelete, Resource: "accounts", RecordID: "d2",
					Changes: map[string]any{"bulk": true},
				},
				verify: func(t *testing.T, got admin.Entry, raw activity.Entry) {
					if got.Changes["bulk"] != true {
						t.Errorf("bulk delete = %#v, want true", got.Changes["bulk"])
					}
				},
			},
			{
				name: "legacy_update_bulk_action_scalar",
				entry: admin.Entry{
					Actor: "admin:1", Action: admin.ActionUpdate, Resource: "accounts", RecordID: "u1",
					Changes: map[string]any{"bulk_action": "archive"},
				},
				verify: func(t *testing.T, got admin.Entry, raw activity.Entry) {
					if got.Changes["bulk_action"] != "archive" {
						t.Errorf("bulk_action = %#v, want archive", got.Changes["bulk_action"])
					}
				},
			},
			{
				name: "export_metadata",
				entry: admin.Entry{
					Actor: "admin:1", Action: admin.ActionExport, Resource: "accounts", RecordID: "e1",
					Changes: map[string]any{"rows": 3, "query": "q=1", "columns": []string{"id", "name"}},
				},
				verify: func(t *testing.T, got admin.Entry, raw activity.Entry) {
					if raw.Action != "admin.export" || got.Action != admin.ActionExport {
						t.Errorf("export action raw=%q got=%q", raw.Action, got.Action)
					}
					if got.Changes["rows"] != float64(3) || got.Changes["query"] != "q=1" {
						t.Errorf("export changes = %#v", got.Changes)
					}
					cols, _ := json.Marshal(got.Changes["columns"])
					if string(cols) != `["id","name"]` {
						t.Errorf("export columns = %s", cols)
					}
				},
			},
			{
				name: "row_action_result",
				entry: admin.Entry{
					Actor: "admin:1", Action: admin.RunAction("refund"), Resource: "accounts", RecordID: "r1",
					Changes: map[string]any{"result": "ok"},
				},
				verify: func(t *testing.T, got admin.Entry, raw activity.Entry) {
					if raw.Action != "admin.run:refund" || got.Action != admin.RunAction("refund") {
						t.Errorf("run action raw=%q got=%q", raw.Action, got.Action)
					}
					if got.Changes["result"] != "ok" {
						t.Errorf("run result = %#v, want ok", got.Changes["result"])
					}
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if err := audit.Record(ctx, tc.entry); err != nil {
					t.Fatalf("Record: %v", err)
				}
				admEntries, err := audit.For(ctx, tc.entry.Resource, tc.entry.RecordID, 10)
				if err != nil || len(admEntries) != 1 {
					t.Fatalf("audit.For = %+v, %v", admEntries, err)
				}
				rawEntries, err := actLog.For(ctx, tc.entry.Resource, tc.entry.RecordID, 10)
				if err != nil || len(rawEntries) != 1 {
					t.Fatalf("actLog.For = %+v, %v", rawEntries, err)
				}
				tc.verify(t, admEntries[0], rawEntries[0])
			})
		}
	})
}

// CopyFrom migrates historical rows from a legacy tjo_admin_audit table into
// activity.Log, preserving timestamps, prefixing actions with "admin.",
// redacting PII, and skipping already-copied rows on re-run.
func TestAuditCopyFromLegacyTableIsIdempotent(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		driver := auditActivityDriver(e.Kind)
		ctx := context.Background()

		ns := time.Now().UnixNano() % 1_000_000_000
		legacyTable := fmt.Sprintf("legacy_admin_audit_%d", ns)
		actTable := fmt.Sprintf("tjo_act_copy_%d", ns)
		t.Cleanup(func() {
			_, _ = db.Exec("DROP TABLE IF EXISTS " + legacyTable)
			_, _ = db.Exec("DROP TABLE IF EXISTS " + actTable)
		})

		var legacyDDL string
		switch driver {
		case "postgres":
			legacyDDL = `CREATE TABLE ` + legacyTable + ` (
				id BIGSERIAL PRIMARY KEY, at TIMESTAMPTZ NOT NULL, actor TEXT,
				action TEXT NOT NULL, resource TEXT NOT NULL, record_id TEXT, changes TEXT)`
		case "mysql":
			legacyDDL = `CREATE TABLE ` + legacyTable + ` (
				id BIGINT AUTO_INCREMENT PRIMARY KEY, at DATETIME NOT NULL, actor VARCHAR(191),
				action VARCHAR(32) NOT NULL, resource VARCHAR(191) NOT NULL, record_id VARCHAR(191), changes TEXT)`
		default:
			legacyDDL = `CREATE TABLE ` + legacyTable + ` (
				id INTEGER PRIMARY KEY AUTOINCREMENT, at DATETIME NOT NULL, actor TEXT,
				action TEXT NOT NULL, resource TEXT NOT NULL, record_id TEXT, changes TEXT)`
		}
		if _, err := db.Exec(legacyDDL); err != nil {
			t.Fatalf("create legacy table: %v", err)
		}

		t0 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
		insertSQL := auditRebind(e.Kind, `INSERT INTO `+legacyTable+` (at, actor, action, resource, record_id, changes) VALUES (?, ?, ?, ?, ?, ?)`)
		legacyRows := []struct {
			at       time.Time
			actor    string
			action   string
			resource string
			recordID string
			changes  any
		}{
			{t0, "admin:1", "update", "notes", "1", `{"body":["old","card 4242 4242 4242 4242"]}`},
			{t0.Add(time.Minute), "admin:1", "create", "notes", "2", `{"body":[null,"hello"]}`},
			{t0.Add(2 * time.Minute), "admin:2", "delete", "notes", "3", `{"bulk":true}`},
			{t0.Add(3 * time.Minute), "admin:2", "export", "notes", "", `{"rows":2,"query":"q=hi","columns":["id"]}`},
			{t0.Add(4 * time.Minute), "admin:2", "run:archive", "notes", "2", `{"result":"ok"}`},
			// Two rows sharing the exact same timestamp, actor, action, resource, and record_id.
			{t0.Add(5 * time.Minute), "admin:1", "update", "notes", "9", `{"body":["v1","v2"]}`},
			{t0.Add(5 * time.Minute), "admin:1", "update", "notes", "9", `{"body":["v2","v3"]}`},
			// Already GDPR-redacted row (changes NULL).
			{t0.Add(6 * time.Minute), "admin:1", "update", "users", "7", nil},
		}
		for _, r := range legacyRows {
			if _, err := db.Exec(insertSQL, r.at, r.actor, r.action, r.resource, r.recordID, r.changes); err != nil {
				t.Fatalf("insert legacy row: %v", err)
			}
		}

		actLog := activity.New(db, driver).WithTable(actTable)
		audit := admin.NewAuditOn(db, actLog)
		if err := audit.Migrate(ctx); err != nil {
			t.Fatalf("Migrate: %v", err)
		}

		if _, err := audit.CopyFrom(ctx, "legacy; DROP TABLE notes"); err == nil {
			t.Fatal("CopyFrom with invalid table name = nil, want error")
		}

		copied, err := audit.CopyFrom(ctx, legacyTable)
		if err != nil {
			t.Fatalf("CopyFrom first run: %v", err)
		}
		if copied != int64(len(legacyRows)) {
			t.Fatalf("CopyFrom first run copied %d, want %d", copied, len(legacyRows))
		}

		// Re-running must be a no-op (even for redacted rows and duplicate timestamps).
		copiedAgain, err := audit.CopyFrom(ctx, legacyTable)
		if err != nil {
			t.Fatalf("CopyFrom second run: %v", err)
		}
		if copiedAgain != 0 {
			t.Fatalf("CopyFrom second run copied %d, want 0", copiedAgain)
		}

		// Verify card redaction, preserved timestamp, and "admin." prefix.
		raw1, err := actLog.About(ctx, "notes", "1")
		if err != nil || len(raw1) != 1 {
			t.Fatalf("actLog.About(notes, 1) = %+v, %v", raw1, err)
		}
		if raw1[0].Action != "admin.update" || !raw1[0].At.Equal(t0) {
			t.Errorf("notes/1 raw = %+v, want action=admin.update at=%v", raw1[0], t0)
		}
		if gotTo := fmt.Sprint(raw1[0].Changes["body"].To); strings.Contains(gotTo, "4242 4242 4242 4242") {
			t.Errorf("card number leaked during CopyFrom: %q", gotTo)
		}

		// Verify both same-timestamp rows survived without collapsing or duplicating.
		dup9, err := audit.About(ctx, "notes", "9")
		if err != nil || len(dup9) != 2 {
			t.Fatalf("audit.About(notes, 9) = %+v, %v; want 2", dup9, err)
		}

		// Verify already-redacted row has nil Changes.
		redacted7, err := audit.About(ctx, "users", "7")
		if err != nil || len(redacted7) != 1 || redacted7[0].Changes != nil {
			t.Fatalf("audit.About(users, 7) = %+v, %v; want 1 entry with nil Changes", redacted7, err)
		}

		// Legacy table must be empty after CopyFrom moves its rows.
		var remainingLegacy int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + legacyTable).Scan(&remainingLegacy); err != nil {
			t.Fatalf("count legacy table: %v", err)
		}
		if remainingLegacy != 0 {
			t.Fatalf("legacy table still has %d rows after CopyFrom, want 0", remainingLegacy)
		}
	})
}

// Fail-first regression (#592 review): re-running CopyFrom after a GDPR
// erasure (ReplaceActor + Redact) must NOT resurrect the erased actor or
// values, and the legacy table must be empty after CopyFrom completes.
func TestAuditCopyFromAfterGDPRErasureDoesNotResurrect(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		driver := auditActivityDriver(e.Kind)
		ctx := context.Background()

		ns := time.Now().UnixNano() % 1_000_000_000
		legacyTable := fmt.Sprintf("legacy_gdpr_audit_%d", ns)
		actTable := fmt.Sprintf("tjo_act_gdpr_copy_%d", ns)
		t.Cleanup(func() {
			_, _ = db.Exec("DROP TABLE IF EXISTS " + legacyTable)
			_, _ = db.Exec("DROP TABLE IF EXISTS " + actTable)
		})

		var legacyDDL string
		switch driver {
		case "postgres":
			legacyDDL = `CREATE TABLE ` + legacyTable + ` (
				id BIGSERIAL PRIMARY KEY, at TIMESTAMPTZ NOT NULL, actor TEXT,
				action TEXT NOT NULL, resource TEXT NOT NULL, record_id TEXT, changes TEXT)`
		case "mysql":
			legacyDDL = `CREATE TABLE ` + legacyTable + ` (
				id BIGINT AUTO_INCREMENT PRIMARY KEY, at DATETIME NOT NULL, actor VARCHAR(191),
				action VARCHAR(32) NOT NULL, resource VARCHAR(191) NOT NULL, record_id VARCHAR(191), changes TEXT)`
		default:
			legacyDDL = `CREATE TABLE ` + legacyTable + ` (
				id INTEGER PRIMARY KEY AUTOINCREMENT, at DATETIME NOT NULL, actor TEXT,
				action TEXT NOT NULL, resource TEXT NOT NULL, record_id TEXT, changes TEXT)`
		}
		if _, err := db.Exec(legacyDDL); err != nil {
			t.Fatalf("create legacy table: %v", err)
		}

		t0 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
		insertSQL := auditRebind(e.Kind, `INSERT INTO `+legacyTable+` (at, actor, action, resource, record_id, changes) VALUES (?, ?, ?, ?, ?, ?)`)
		if _, err := db.Exec(insertSQL, t0, "user:42", "update", "users", "42", `{"name":["Ada","Ada L"]}`); err != nil {
			t.Fatalf("insert legacy row: %v", err)
		}

		actLog := activity.New(db, driver).WithTable(actTable)
		audit := admin.NewAuditOn(db, actLog)
		if err := audit.Migrate(ctx); err != nil {
			t.Fatalf("Migrate: %v", err)
		}

		n1, err := audit.CopyFrom(ctx, legacyTable)
		if err != nil || n1 != 1 {
			t.Fatalf("CopyFrom first = %d, %v; want 1, nil", n1, err)
		}
		if err := audit.ReplaceActor(ctx, "user:42", "erased:1"); err != nil {
			t.Fatalf("ReplaceActor: %v", err)
		}
		if err := audit.Redact(ctx, "users", "42"); err != nil {
			t.Fatalf("Redact: %v", err)
		}

		n2, err := audit.CopyFrom(ctx, legacyTable)
		if err != nil || n2 != 0 {
			t.Fatalf("CopyFrom after erasure = %d, %v; want 0, nil", n2, err)
		}
		if by, err := audit.ByActor(ctx, "user:42"); err != nil || len(by) != 0 {
			t.Fatalf("erased actor resurrected: ByActor(user:42) = %+v, %v", by, err)
		}
		about, err := audit.About(ctx, "users", "42")
		if err != nil || len(about) != 1 || about[0].Actor != "erased:1" || about[0].Changes != nil {
			t.Fatalf("About(users, 42) = %+v, %v; want 1 erased redacted entry", about, err)
		}
		var left int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + legacyTable).Scan(&left); err != nil {
			t.Fatalf("count legacy table: %v", err)
		}
		if left != 0 {
			t.Fatalf("legacy table still has %d rows, want 0", left)
		}
	})
}

// Fail-first regressions (#592 Round 2 review):
//  1. Concurrent CopyFrom callers (e.g. multiple instances starting together)
//     must move each legacy row at most once (DELETE first, Record only if
//     RowsAffected == 1).
//  2. Ambient actor and request ID in ctx must not overwrite empty actor or
//     request_id on historical rows moved by CopyFrom.
func TestAuditCopyFromConcurrentAndNoAmbientCtx(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		driver := auditActivityDriver(e.Kind)
		if e.Kind != testdb.KindSQLite {
			db.SetMaxOpenConns(16)
		}
		ctx := context.Background()

		ns := time.Now().UnixNano() % 1_000_000_000
		legacyTable := fmt.Sprintf("legacy_conc_audit_%d", ns)
		actTable := fmt.Sprintf("tjo_act_conc_%d", ns)
		t.Cleanup(func() {
			_, _ = db.Exec("DROP TABLE IF EXISTS " + legacyTable)
			_, _ = db.Exec("DROP TABLE IF EXISTS " + actTable)
		})

		var legacyDDL string
		switch driver {
		case "postgres":
			legacyDDL = `CREATE TABLE ` + legacyTable + ` (
				id BIGSERIAL PRIMARY KEY, at TIMESTAMPTZ NOT NULL, actor TEXT,
				action TEXT NOT NULL, resource TEXT NOT NULL, record_id TEXT, changes TEXT)`
		case "mysql":
			legacyDDL = `CREATE TABLE ` + legacyTable + ` (
				id BIGINT AUTO_INCREMENT PRIMARY KEY, at DATETIME NOT NULL, actor VARCHAR(191),
				action VARCHAR(32) NOT NULL, resource VARCHAR(191) NOT NULL, record_id VARCHAR(191), changes TEXT)`
		default:
			legacyDDL = `CREATE TABLE ` + legacyTable + ` (
				id INTEGER PRIMARY KEY AUTOINCREMENT, at DATETIME NOT NULL, actor TEXT,
				action TEXT NOT NULL, resource TEXT NOT NULL, record_id TEXT, changes TEXT)`
		}
		if _, err := db.Exec(legacyDDL); err != nil {
			t.Fatalf("create legacy table: %v", err)
		}

		const totalRows = 300
		t0 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		insertSQL := auditRebind(e.Kind, `INSERT INTO `+legacyTable+` (at, actor, action, resource, record_id, changes) VALUES (?, ?, ?, ?, ?, ?)`)
		for i := range totalRows {
			actor := "admin:1"
			if i == 0 {
				actor = "" // must remain empty even when CopyFrom ctx carries WithActor
			}
			if _, err := tx.ExecContext(ctx, insertSQL, t0.Add(time.Duration(i)*time.Second), actor, "update", "items", fmt.Sprint(i), `{"v":["a","b"]}`); err != nil {
				t.Fatalf("seed row %d: %v", i, err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		actLog := activity.New(db, driver).WithTable(actTable)
		audit := admin.NewAuditOn(db, actLog)
		if err := audit.Migrate(ctx); err != nil {
			t.Fatalf("Migrate: %v", err)
		}

		copyCtx := activity.WithActor(activity.WithRequestID(ctx, "req-ambient"), "actor-ambient")

		const workers = 3
		start := make(chan struct{})
		var (
			wg    sync.WaitGroup
			mu    sync.Mutex
			moved int64
			errs  []error
		)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				n, err := audit.CopyFrom(copyCtx, legacyTable)
				mu.Lock()
				moved += n
				if err != nil {
					errs = append(errs, err)
				}
				mu.Unlock()
			}()
		}
		close(start)
		wg.Wait()

		if len(errs) != 0 {
			t.Fatalf("concurrent CopyFrom errors: %v", errs)
		}
		if moved != totalRows {
			t.Errorf("sum of moved counts = %d, want %d", moved, totalRows)
		}
		var actCount int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + actTable).Scan(&actCount); err != nil {
			t.Fatalf("count activity table: %v", err)
		}
		if actCount != totalRows {
			t.Errorf("activity table rows = %d, want %d (duplicate moves?)", actCount, totalRows)
		}
		var legacyLeft int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + legacyTable).Scan(&legacyLeft); err != nil {
			t.Fatalf("count legacy table: %v", err)
		}
		if legacyLeft != 0 {
			t.Errorf("legacy table rows left = %d, want 0", legacyLeft)
		}

		// Row 0 had empty actor and no request ID: ambient ctx values must not leak.
		row0, err := actLog.About(ctx, "items", "0")
		if err != nil || len(row0) != 1 {
			t.Fatalf("actLog.About(items, 0) = %+v, %v", row0, err)
		}
		if row0[0].Actor != "" || row0[0].RequestID != "" {
			t.Errorf("ambient ctx leaked onto historical row: Actor=%q RequestID=%q, want both empty", row0[0].Actor, row0[0].RequestID)
		}
	})
}
