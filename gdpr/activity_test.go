package gdpr_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/activity"
	"github.com/jimmitjoo/tjo/gdpr"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

// The activity log answers as the admin audit trail does: what the subject
// did (by ID or email) and what was done to their record are exported, and
// the erasure keeps both, under the pseudonym and without the values.
func TestActivityKeepsWhatHappenedWithoutWho(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		log := activity.New(db, appDialect(e.Kind))
		ctx := context.Background()
		if err := log.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		for _, entry := range []activity.Entry{
			{Actor: "7", Action: "order.cancelled", Subject: "order", SubjectID: "1"},
			{Actor: "ada@example.com", Action: "order.paid", Subject: "order", SubjectID: "2"},
			{Actor: "8", Action: "user.updated", Subject: "user", SubjectID: "7", Changes: map[string]activity.Change{"name": {From: "Ada", To: "Ada L"}}},
			{Actor: "8", Action: "order.paid", Subject: "order", SubjectID: "3"},
		} {
			if err := log.Record(ctx, db, entry); err != nil {
				t.Fatal(err)
			}
		}
		ada := gdpr.Subject{ID: "7", Email: "ada@example.com"}
		src := gdpr.Activity(log, "user")
		if src.Name() != "activity" {
			t.Errorf("Name = %q", src.Name())
		}
		got, err := src.Export(ctx, ada)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(got)
		if !strings.Contains(string(b), "order.cancelled") || !strings.Contains(string(b), "order.paid") || !strings.Contains(string(b), `"Ada L"`) || strings.Contains(string(b), `"3"`) {
			t.Errorf("export: %s", b)
		}
		if err := src.Erase(ctx, ada); err != nil {
			t.Fatal(err)
		}
		for _, who := range []string{"7", "ada@example.com"} {
			if left, _ := log.ByActor(ctx, who); len(left) != 0 {
				t.Errorf("still by %s: %+v", who, left)
			}
		}
		if kept, _ := log.ByActor(ctx, "erased"); len(kept) != 2 {
			t.Errorf("under the pseudonym: %+v", kept)
		}
		if about, _ := log.About(ctx, "user", "7"); len(about) != 1 || about[0].Changes != nil {
			t.Errorf("the entry about 7: %+v", about)
		}
		if other, _ := log.ByActor(ctx, "8"); len(other) != 2 {
			t.Errorf("someone else's: %+v", other)
		}
	})
}
