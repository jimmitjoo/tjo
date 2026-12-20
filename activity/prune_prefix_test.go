package activity_test

import (
	"context"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/activity"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

func TestPrunePrefixDeletesOnlyMatchingPrefixOnAllEngines(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		log, db := newLog(t, e)
		ctx := context.Background()

		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		log.SetClock(func() time.Time { return now })

		oldAt := now.Add(-2 * time.Hour)
		recentAt := now.Add(-5 * time.Minute)

		entries := []activity.Entry{
			{At: oldAt, Actor: "admin:1", Action: "admin.update", Subject: "orders", SubjectID: "1"},
			{At: oldAt, Actor: "admin:1", Action: "admin.run:refund", Subject: "orders", SubjectID: "1"},
			{At: oldAt, Actor: "admin:1", Action: "ADMIN.update", Subject: "orders", SubjectID: "1"},
			{At: oldAt, Actor: "admin:1", Action: "admin_other.update", Subject: "orders", SubjectID: "1"},
			{At: oldAt, Actor: "user:2", Action: "order.cancelled", Subject: "orders", SubjectID: "1"},
			{At: recentAt, Actor: "admin:1", Action: "admin.delete", Subject: "orders", SubjectID: "1"},
			// LIKE wildcard edge case: %, _, and ! in prefix must be treated literally.
			{At: oldAt, Actor: "sys", Action: "a_b%c!d.old", Subject: "orders", SubjectID: "2"},
			{At: oldAt, Actor: "sys", Action: "aXbYc!d.old", Subject: "orders", SubjectID: "2"},
		}
		for _, entry := range entries {
			if err := log.Record(ctx, db, entry); err != nil {
				t.Fatalf("Record %s: %v", entry.Action, err)
			}
		}

		if _, err := log.PrunePrefix(ctx, "", time.Hour); err == nil {
			t.Fatal("PrunePrefix with empty prefix = nil, want error")
		}
		if _, err := log.PrunePrefix(ctx, "admin.", 0); err == nil {
			t.Fatal("PrunePrefix with zero duration = nil, want error")
		}
		if _, err := log.PrunePrefix(ctx, "admin.", -time.Second); err == nil {
			t.Fatal("PrunePrefix with negative duration = nil, want error")
		}

		n, err := log.PrunePrefix(ctx, "admin.", time.Hour)
		if err != nil {
			t.Fatalf("PrunePrefix(admin.): %v", err)
		}
		if n != 2 {
			t.Fatalf("PrunePrefix(admin.) deleted %d, want 2", n)
		}

		got, err := log.About(ctx, "orders", "1")
		if err != nil {
			t.Fatalf("About(orders, 1): %v", err)
		}
		if len(got) != 4 {
			t.Fatalf("surviving entries on orders/1 = %d (%+v), want 4", len(got), got)
		}
		seen := map[string]bool{}
		for _, g := range got {
			seen[g.Action] = true
		}
		for _, want := range []string{"ADMIN.update", "admin_other.update", "order.cancelled", "admin.delete"} {
			if !seen[want] {
				t.Errorf("missing surviving action %q in %+v", want, got)
			}
		}

		nWild, err := log.PrunePrefix(ctx, "a_b%c!d.", time.Hour)
		if err != nil {
			t.Fatalf("PrunePrefix(a_b%%c!d.): %v", err)
		}
		if nWild != 1 {
			t.Fatalf("PrunePrefix(a_b%%c!d.) deleted %d, want 1", nWild)
		}
		got2, err := log.About(ctx, "orders", "2")
		if err != nil {
			t.Fatalf("About(orders, 2): %v", err)
		}
		if len(got2) != 1 || got2[0].Action != "aXbYc!d.old" {
			t.Fatalf("surviving entries on orders/2 = %+v, want [aXbYc!d.old]", got2)
		}
	})
}
