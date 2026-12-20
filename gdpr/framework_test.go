package gdpr_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/gdpr"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/notify"
)

func appDialect(k testdb.Kind) string {
	switch k {
	case testdb.KindPostgres:
		return "postgres"
	case testdb.KindMySQL:
		return "mysql"
	}
	return "sqlite"
}

type hello struct{}

func (hello) Channels(notify.Recipient) []string { return []string{notify.Database} }
func (hello) ToDatabase(context.Context, notify.Recipient) map[string]any {
	return map[string]any{"text": "a greeting"}
}

// The notifications stored for the subject are exported, read or not, and
// erased; another recipient's are not touched.
func TestNotificationsAnswersForTheRecipient(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		app := &tjo.Tjo{Data: &tjo.DataService{}, Config: &config.Config{}}
		app.Data.DB.Pool = e.Open(t)
		app.Config.Database.Type = appDialect(e.Kind)
		n := notify.New(app)
		ctx := context.Background()
		if err := n.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		for _, to := range []string{"7", "7", "8"} {
			if err := n.Send(ctx, notify.Recipient{ID: to}, hello{}); err != nil {
				t.Fatal(err)
			}
		}

		src := gdpr.Notifications(n)
		got, err := src.Export(ctx, gdpr.Subject{ID: "7"})
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := json.Marshal(got); strings.Count(string(b), "a greeting") != 2 {
			t.Errorf("export: %s", b)
		}
		if err := src.Erase(ctx, gdpr.Subject{ID: "7"}); err != nil {
			t.Fatal(err)
		}
		if left, _ := n.All(ctx, "7"); len(left) != 0 {
			t.Errorf("left after the erasure: %+v", left)
		}
		if other, _ := n.All(ctx, "8"); len(other) != 1 {
			t.Errorf("the erasure took someone else's: %+v", other)
		}
	})
}

// The admin panel's audit trail is an Activity source like the activity
// log: it exports what the subject did and what was done to their record,
// and the erasure keeps both under the pseudonym, without the values that
// described the subject.
func TestTheAdminAuditIsAnActivitySource(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		table := fmt.Sprintf("tjo_admin_audit_g%d", time.Now().UnixNano()%1_000_000_000)
		t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })
		audit := admin.NewAudit(db, appDialect(e.Kind)).WithTable(table)
		ctx := context.Background()
		if err := audit.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		at := time.Now().UTC()
		for _, entry := range []admin.Entry{
			{At: at, Actor: "7", Action: admin.ActionUpdate, Resource: "products", RecordID: "1", Changes: map[string]any{"price": []any{1, 2}}},
			{At: at, Actor: "8", Action: admin.ActionUpdate, Resource: "users", RecordID: "7", Changes: map[string]any{"email": []any{"ada@example.com", "ada@new.example"}}},
		} {
			if err := audit.Record(ctx, entry); err != nil {
				t.Fatal(err)
			}
		}

		src := gdpr.Activity(audit, "users")
		got, err := src.Export(ctx, gdpr.Subject{ID: "7"})
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := json.Marshal(got); !strings.Contains(string(b), "price") || !strings.Contains(string(b), "ada@example.com") {
			t.Errorf("export: %s; want what 7 did and what was done to 7", b)
		}
		if err := src.Erase(ctx, gdpr.Subject{ID: "7"}); err != nil {
			t.Fatal(err)
		}
		if by, _ := audit.ByActor(ctx, "7"); len(by) != 0 {
			t.Errorf("still by 7: %+v", by)
		}
		if kept, _ := audit.ByActor(ctx, "erased"); len(kept) != 1 {
			t.Errorf("what 7 did is not kept under the pseudonym: %+v", kept)
		}
		if about, _ := audit.About(ctx, "users", "7"); len(about) != 1 || about[0].Changes != nil {
			t.Errorf("the entry about 7: %+v; want it kept without the values", about)
		}
	})
}

// The panel's actor is whatever the application's Actor returns, and the
// admin guide's example returns the email: the trail is searched for both.
func TestTheAdminAuditFindsAnActorRecordedByEmail(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		table := fmt.Sprintf("tjo_admin_audit_m%d", time.Now().UnixNano()%1_000_000_000)
		t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })
		audit := admin.NewAudit(db, appDialect(e.Kind)).WithTable(table)
		ctx := context.Background()
		if err := audit.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		for _, actor := range []string{"7", "ada@example.com", "grace@example.com"} {
			if err := audit.Record(ctx, admin.Entry{At: time.Now().UTC(), Actor: actor, Action: admin.ActionDelete, Resource: "products", RecordID: "1"}); err != nil {
				t.Fatal(err)
			}
		}
		ada := gdpr.Subject{ID: "7", Email: "ada@example.com"}
		src := gdpr.Activity(audit)
		got, err := src.Export(ctx, ada)
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := json.Marshal(got); strings.Count(string(b), `"Action"`) != 2 || strings.Contains(string(b), "grace") {
			t.Errorf("export: %s; want the entries by 7 and by ada@example.com", b)
		}
		if err := src.Erase(ctx, ada); err != nil {
			t.Fatal(err)
		}
		if left, _ := audit.ByActor(ctx, "ada@example.com"); len(left) != 0 {
			t.Errorf("still by the email: %+v", left)
		}
		if kept, _ := audit.ByActor(ctx, "erased"); len(kept) != 2 {
			t.Errorf("under the pseudonym: %+v", kept)
		}
		if other, _ := audit.ByActor(ctx, "grace@example.com"); len(other) != 1 {
			t.Errorf("someone else's: %+v", other)
		}
	})
}
