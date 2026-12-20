package admin

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/internal/testdb"
)

func auditDriver(k testdb.Kind) string {
	switch k {
	case testdb.KindPostgres:
		return "postgres"
	case testdb.KindMySQL:
		return "mysql"
	}
	return "sqlite"
}

// What the trail holds about one person, for a data-access request, and how
// an erasure removes them from it: the entries they made keep what happened
// under a pseudonym, and the entries about their own record keep what
// happened and when, without the values.
func TestTheTrailAnswersForAPerson(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		table := fmt.Sprintf("tjo_admin_audit_p%d", time.Now().UnixNano()%1_000_000_000)
		t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })
		a := NewAudit(db, auditDriver(e.Kind)).WithTable(table)
		ctx := context.Background()
		if err := a.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		at := time.Now().UTC().Truncate(time.Second)
		for _, entry := range []Entry{
			{At: at, Actor: "7", Action: ActionUpdate, Resource: "products", RecordID: "1", Changes: map[string]any{"price": []any{1, 2}}},
			{At: at.Add(time.Second), Actor: "7", Action: ActionDelete, Resource: "products", RecordID: "2"},
			{At: at.Add(2 * time.Second), Actor: "8", Action: ActionUpdate, Resource: "users", RecordID: "7", Changes: map[string]any{"email": []any{"ada@example.com", "ada@new.example"}}},
			{At: at.Add(3 * time.Second), Actor: "8", Action: ActionUpdate, Resource: "users", RecordID: "9", Changes: map[string]any{"email": []any{"x@example.com", "y@example.com"}}},
		} {
			if err := a.Record(ctx, entry); err != nil {
				t.Fatal(err)
			}
		}

		by, err := a.ByActor(ctx, "7")
		if err != nil || len(by) != 2 || by[0].RecordID != "2" || by[0].Resource != "products" {
			t.Fatalf("ByActor = %+v, %v; want the two entries 7 made, newest first", by, err)
		}
		about, err := a.About(ctx, "users", "7")
		if err != nil || len(about) != 1 || about[0].Changes["email"] == nil {
			t.Fatalf("About = %+v, %v", about, err)
		}

		for range 2 { // idempotent
			if err := a.ReplaceActor(ctx, "7", "erased:r1"); err != nil {
				t.Fatal(err)
			}
			if err := a.Redact(ctx, "users", "7"); err != nil {
				t.Fatal(err)
			}
		}
		if left, _ := a.ByActor(ctx, "7"); len(left) != 0 {
			t.Errorf("still by 7: %+v", left)
		}
		if kept, _ := a.ByActor(ctx, "erased:r1"); len(kept) != 2 || kept[1].Changes["price"] == nil {
			t.Errorf("what 7 did is not kept under the pseudonym: %+v", kept)
		}
		if about, _ := a.About(ctx, "users", "7"); len(about) != 1 || about[0].Changes != nil || about[0].Actor != "8" {
			t.Errorf("the entry about 7 after Redact: %+v; want it kept, without the values", about)
		}
		if other, _ := a.About(ctx, "users", "9"); len(other) != 1 || other[0].Changes["email"] == nil {
			t.Errorf("Redact touched someone else's entry: %+v", other)
		}
	})
}
