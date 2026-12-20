package notify_test

import (
	"context"
	"testing"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/notify"
)

// All is every notification a recipient has, read or not, for a data-access
// request; Forget deletes them, for an erasure, and no one else's.
func TestAllAndForgetARecipientsNotifications(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		app := &tjo.Tjo{Data: &tjo.DataService{}, Config: &config.Config{}}
		app.Data.DB.Pool = db
		app.Config.Database.Type = notifyDialect(e.Kind)
		n := notify.New(app)
		ctx := context.Background()
		if err := n.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		for _, to := range []string{"u1", "u1", "u2"} {
			if err := n.Send(ctx, notify.Recipient{ID: to}, onlyDatabase{}); err != nil {
				t.Fatal(err)
			}
		}
		unread, err := n.Unread(ctx, "u1")
		if err != nil || len(unread) != 2 {
			t.Fatalf("unread = %+v, %v", unread, err)
		}
		if err := n.MarkRead(ctx, "u1", unread[0].ID); err != nil {
			t.Fatal(err)
		}

		all, err := n.All(ctx, "u1")
		if err != nil || len(all) != 2 {
			t.Fatalf("All = %+v, %v; want both, the read one too", all, err)
		}
		read := 0
		for _, s := range all {
			if s.ReadAt != nil {
				read++
			}
			if s.Data["x"] != float64(1) {
				t.Errorf("data = %v", s.Data)
			}
		}
		if read != 1 {
			t.Errorf("%d of All are read, want 1", read)
		}

		for range 2 { // idempotent
			if err := n.Forget(ctx, "u1"); err != nil {
				t.Fatal(err)
			}
		}
		if left, err := n.All(ctx, "u1"); err != nil || len(left) != 0 {
			t.Errorf("after Forget: %+v, %v", left, err)
		}
		if other, err := n.All(ctx, "u2"); err != nil || len(other) != 1 {
			t.Errorf("Forget took someone else's: %+v, %v", other, err)
		}
	})
}
