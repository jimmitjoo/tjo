package payments_test

import (
	"context"
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/payments"
	"github.com/jimmitjoo/tjo/webhook"
)

// A sweep that reconciles what a lost webhook left unsettled reads intents
// still pending or requiring action, created in a window, and pages through
// them in (created_at, id) order without skipping or repeating one, even when
// several share a timestamp (#266).
func TestListUnsettledIntents(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		now := base
		db := e.Open(t)
		if e.Kind == testdb.KindSQLite {
			db.SetMaxOpenConns(1)
		}
		mgr, err := payments.NewManager(db, paymentsDialect(e.Kind), payments.WithClock(func() time.Time { return now }))
		if err != nil {
			t.Fatal(err)
		}
		if err := mgr.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		fake := payments.NewFakeDriver()
		if err := mgr.RegisterDriver(fake); err != nil {
			t.Fatal(err)
		}

		create := func(at time.Time, status payments.Status) string {
			t.Helper()
			now = at
			in, err := mgr.CreateIntent(ctx, "fake", payments.CreateIntentRequest{Amount: money.New(100, "SEK")})
			if err != nil {
				t.Fatal(err)
			}
			if status != payments.StatusPending {
				b, _ := json.Marshal(payments.FakeWebhookPayload{ProviderIntentID: in.ProviderID, Status: status})
				if err := mgr.ApplyWebhook(ctx, "fake", &webhook.InboundEvent{EventType: "payment.update", Payload: b}); err != nil {
					t.Fatal(err)
				}
			}
			return in.ID
		}

		before := create(base.Add(-time.Minute), payments.StatusPending) // before the window
		first := create(base, payments.StatusPending)                    // at from: in
		tied := []string{
			create(base.Add(time.Minute), payments.StatusPending),
			create(base.Add(time.Minute), payments.StatusRequiresAction),
			create(base.Add(time.Minute), payments.StatusPending),
		}
		create(base.Add(2*time.Minute), payments.StatusSucceeded) // settled: out
		create(base.Add(2*time.Minute), payments.StatusFailed)    // settled: out
		// Finer than the databases keep: the cursor must still move past it.
		last := create(base.Add(3*time.Minute+123456789*time.Nanosecond), payments.StatusRequiresAction)
		atTo := create(base.Add(4*time.Minute), payments.StatusPending) // at to: out

		// The window is given in another zone: it is the same instants.
		zone := time.FixedZone("UTC+5", 5*3600)
		from, to := base.In(zone), base.Add(4*time.Minute).In(zone)

		var got []string
		var after payments.IntentCursor
		for pages := 0; ; pages++ {
			if pages > 10 {
				t.Fatal("paging did not end")
			}
			page, err := mgr.ListUnsettledIntents(ctx, from, to, after, 2)
			if err != nil {
				t.Fatal(err)
			}
			if len(page) > 2 {
				t.Fatalf("page of %d, limit 2", len(page))
			}
			if len(page) == 0 {
				break
			}
			for _, in := range page {
				got = append(got, in.ID)
				if in.Status != payments.StatusPending && in.Status != payments.StatusRequiresAction {
					t.Errorf("%s is %s, not unsettled", in.ID, in.Status)
				}
			}
			end := page[len(page)-1]
			after = payments.IntentCursor{CreatedAt: end.CreatedAt, ID: end.ID}
		}

		sortedTied := append([]string(nil), tied...)
		sort.Strings(sortedTied)
		want := append(append([]string{first}, sortedTied...), last)
		if len(got) != len(want) {
			t.Fatalf("got %v, want %v (before %s and at-to %s are outside the window)", got, want, before, atTo)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("got %v, want %v", got, want)
			}
		}
	})
}
