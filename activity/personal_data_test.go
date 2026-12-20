package activity_test

import (
	"context"
	"testing"

	"github.com/jimmitjoo/tjo/activity"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

// What the log holds about one person, for a data-access request, and how
// an erasure removes them from it: what they did is kept under a
// pseudonym, and what was done to their record is kept without the values.
func TestTheLogAnswersForAPerson(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		log, db := newLog(t, e)
		ctx := context.Background()
		for _, entry := range []activity.Entry{
			{Actor: "7", Action: "order.cancelled", Subject: "order", SubjectID: "1", Changes: map[string]activity.Change{"status": {From: "paid", To: "cancelled"}}},
			{Actor: "7", Action: "order.shipped", Subject: "order", SubjectID: "2"},
			{Actor: "8", Action: "user.updated", Subject: "user", SubjectID: "7", Changes: map[string]activity.Change{"name": {From: "Ada", To: "Ada L"}}},
			{Actor: "8", Action: "user.updated", Subject: "user", SubjectID: "9", Changes: map[string]activity.Change{"name": {From: "Bob", To: "Rob"}}},
		} {
			if err := log.Record(ctx, db, entry); err != nil {
				t.Fatal(err)
			}
		}

		by, err := log.ByActor(ctx, "7")
		if err != nil || len(by) != 2 || by[0].SubjectID != "2" {
			t.Fatalf("ByActor = %+v, %v; want 7's two entries, newest first", by, err)
		}
		about, err := log.About(ctx, "user", "7")
		if err != nil || len(about) != 1 || about[0].Changes["name"].From != "Ada" {
			t.Fatalf("About = %+v, %v", about, err)
		}

		for range 2 { // idempotent
			if err := log.ReplaceActor(ctx, "7", "erased:r1"); err != nil {
				t.Fatal(err)
			}
			if err := log.Redact(ctx, "user", "7"); err != nil {
				t.Fatal(err)
			}
		}
		if left, _ := log.ByActor(ctx, "7"); len(left) != 0 {
			t.Errorf("still by 7: %+v", left)
		}
		if kept, _ := log.ByActor(ctx, "erased:r1"); len(kept) != 2 || kept[1].Changes["status"].To != "cancelled" {
			t.Errorf("what 7 did, under the pseudonym: %+v", kept)
		}
		if about, _ := log.About(ctx, "user", "7"); len(about) != 1 || about[0].Changes != nil || about[0].Action != "user.updated" {
			t.Errorf("the entry about 7 after Redact: %+v; want it kept without the values", about)
		}
		if other, _ := log.About(ctx, "user", "9"); len(other) != 1 || other[0].Changes["name"].From != "Bob" {
			t.Errorf("Redact touched someone else's: %+v", other)
		}
	})
}
