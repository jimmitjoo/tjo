package gdpr_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/gdpr"
	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
)

// consents returns a migrated store on the engine, on a clock the test moves.
func consents(t *testing.T, e testdb.Engine) (*gdpr.Consents, *atomic.Int64) {
	t.Helper()
	c, err := gdpr.NewConsents(e.Open(t), dialects[e.Kind])
	if err != nil {
		t.Fatal(err)
	}
	now := &atomic.Int64{}
	now.Store(time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC).UnixMilli())
	c.SetClock(func() time.Time { return time.UnixMilli(now.Load()) })
	for range 2 { // Migrate runs on every start
		if err := c.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	return c, now
}

// Consent is history: every answer is a row, the latest answers, and a
// newer version of the purpose's terms asks again.
func TestConsentIsTheLatestAnswer(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		c, now := consents(t, e)
		ctx := context.Background()
		if _, ok, err := c.Current(ctx, "7", "analytics"); err != nil || ok {
			t.Fatalf("Current before any answer = %v, %v", ok, err)
		}
		for _, a := range []struct {
			version int
			granted bool
		}{{1, true}, {1, false}, {2, true}} {
			if err := c.Record(ctx, "7", "analytics", a.version, a.granted, "banner"); err != nil {
				t.Fatal(err)
			}
			// Several answers in one millisecond still have an order.
		}
		if err := c.Record(ctx, "8", "analytics", 2, false, "banner"); err != nil {
			t.Fatal(err)
		}
		now.Add(1000)

		cur, ok, err := c.Current(ctx, "7", "analytics")
		if err != nil || !ok || cur.Version != 2 || !cur.Granted || cur.Source != "banner" || cur.Purpose != "analytics" {
			t.Fatalf("Current = %+v, %v, %v; want the version 2 grant", cur, ok, err)
		}
		if !cur.RecordedAt.Equal(time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC)) {
			t.Errorf("RecordedAt = %v", cur.RecordedAt)
		}
		for _, q := range []struct {
			subject string
			min     int
			want    bool
		}{{"7", 2, true}, {"7", 3, false}, {"8", 1, false}, {"9", 1, false}} {
			if got, err := c.Given(ctx, q.subject, "analytics", q.min); err != nil || got != q.want {
				t.Errorf("Given(%s, min %d) = %v, %v; want %v", q.subject, q.min, got, err, q.want)
			}
		}
		if history, err := c.History(ctx, "7"); err != nil || len(history) != 3 || history[0].Granted != true || history[1].Granted != false {
			t.Errorf("History = %+v, %v; want the three answers, oldest first", history, err)
		}
	})
}

// A purpose and a source are plain names, and a version is positive.
func TestConsentRefusesWhatIsNotAName(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		if e.Kind != testdb.KindSQLite {
			t.Skip("validation does not depend on the database")
		}
		c, _ := consents(t, e)
		ctx := context.Background()
		for _, bad := range []struct {
			subject, purpose, source string
			version                  int
		}{
			{"", "analytics", "banner", 1},
			{"7", "", "banner", 1},
			{"7", "Analytics Cookies", "banner", 1},
			{"7", strings.Repeat("a", 65), "banner", 1},
			{"7", "analytics", "a b", 1},
			{"7", "analytics", "banner", 0},
		} {
			if err := c.Record(ctx, bad.subject, bad.purpose, bad.version, true, bad.source); err == nil {
				t.Errorf("Record(%+v) was accepted", bad)
			}
		}
	})
}

// As a source, the history is exported and, on erasure, kept under the
// request's pseudonym: the proof that consent was given is why it is kept
// (article 7(1)), and only who gave it goes.
func TestConsentsAsASourceKeepTheProofWithoutWho(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		c, _ := consents(t, e)
		ctx := context.Background()
		for _, who := range []string{"7", "7", "8"} {
			if err := c.Record(ctx, who, "marketing", 1, true, "signup"); err != nil {
				t.Fatal(err)
			}
		}
		got, err := c.Export(ctx, gdpr.Subject{ID: "7"})
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := json.Marshal(got); strings.Count(string(b), `"marketing"`) != 2 {
			t.Errorf("export: %s", b)
		}
		for range 2 { // idempotent
			if err := c.Erase(ctx, gdpr.Subject{ID: "7"}); err != nil {
				t.Fatal(err)
			}
		}
		if h, _ := c.History(ctx, "7"); len(h) != 0 {
			t.Errorf("still under 7: %+v", h)
		}
		if h, _ := c.History(ctx, "erased"); len(h) != 2 {
			t.Errorf("under the pseudonym: %+v, want the two answers", h)
		}
		if h, _ := c.History(ctx, "8"); len(h) != 1 {
			t.Errorf("someone else's: %+v", h)
		}
		if c.Name() != "consents" {
			t.Errorf("Name = %q", c.Name())
		}
	})
}

func TestConsentsMigrateTakesTheSchemaLock(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		if e.Kind != testdb.KindPostgres {
			t.Skip("only PostgreSQL migrations take the schema lock")
		}
		db := e.Open(t)
		testdb.SchemaLock(t, db, int64(pglock.GDPRSchema), "tjo_consents", func(ctx context.Context) error {
			c, err := gdpr.NewConsents(db, jobs.DialectPostgres)
			if err != nil {
				return err
			}
			return c.Migrate(ctx)
		})
	})
}

func TestConsentsMigrateRetriesACreateThatLost(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		tried := testdb.FailCreate(t, "tjo_consents", testdb.ErrDeadlock, 1)
		c, err := gdpr.NewConsents(db, dialects[e.Kind])
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := c.Migrate(context.Background()); err != nil {
				t.Fatalf("Migrate: %v", err)
			}
		}
		if got := tried(); got != 2 {
			t.Errorf("tjo_consents was created %d times, want the lost try and one more", got)
		}
	})
}
