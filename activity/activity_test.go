package activity_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/jimmitjoo/tjo/activity"
	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

// rebind turns ? into $n on PostgreSQL, for the test's own queries.
func rebind(e testdb.Engine, q string) string {
	if e.Kind != testdb.KindPostgres {
		return q
	}
	var b strings.Builder
	n := 0
	for _, c := range q {
		if c == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

func driverName(e testdb.Engine) string {
	switch e.Kind {
	case testdb.KindPostgres:
		return "postgres"
	case testdb.KindMySQL:
		return "mysql"
	}
	return "sqlite"
}

func newLog(t *testing.T, e testdb.Engine) (*activity.Log, *sql.DB) {
	t.Helper()
	db := e.Open(t)
	log := activity.New(db, driverName(e))
	if err := log.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return log, db
}

// Done when (#173): an order change records its actor, the request's ID and
// what changed, in the transaction that changed it, through a router.
func TestAnOrderChangeRecordsActorRequestIDAndDiff(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		log, db := newLog(t, e)
		if _, err := db.Exec(`CREATE TABLE orders (id VARCHAR(64) PRIMARY KEY, status VARCHAR(32) NOT NULL, total INT NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(rebind(e, `INSERT INTO orders (id, status, total) VALUES (?, ?, ?)`), "A-1", "pending", 500); err != nil {
			t.Fatal(err)
		}

		var requestID string
		r := chi.NewRouter()
		r.Use(middleware.RequestID)
		r.Use(func(next http.Handler) http.Handler { // the app's auth + request ID
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := activity.WithActor(r.Context(), "user:42")
				ctx = activity.WithRequestID(ctx, middleware.GetReqID(ctx))
				next.ServeHTTP(w, r.WithContext(ctx))
			})
		})
		r.Post("/orders/{id}/{status}", func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			id, status := chi.URLParam(r, "id"), chi.URLParam(r, "status")
			if status == "paid" {
				requestID = middleware.GetReqID(ctx)
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			defer tx.Rollback()
			var before string
			var total int
			if err := tx.QueryRowContext(ctx, rebind(e, `SELECT status, total FROM orders WHERE id = ?`), id).Scan(&before, &total); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			if _, err := tx.ExecContext(ctx, rebind(e, `UPDATE orders SET status = ? WHERE id = ?`), status, id); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			err = log.Record(ctx, tx, activity.Entry{
				Action: "order.status", Subject: "order", SubjectID: id,
				Changes: activity.Diff(map[string]any{"status": before, "total": total}, map[string]any{"status": status, "total": total}),
			})
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			if status == "refused" { // the change fails after the entry was written
				http.Error(w, "refused", http.StatusConflict)
				return
			}
			if err := tx.Commit(); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/orders/A-1/paid", nil))
		if w.Code != http.StatusNoContent {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/orders/A-1/refused", nil))
		if w.Code != http.StatusConflict {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}

		entries, err := log.For(context.Background(), "order", "A-1", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Fatalf("entries %+v, want only the committed change", entries)
		}
		got := entries[0]
		if got.Actor != "user:42" || got.Action != "order.status" || got.RequestID == "" || got.At.IsZero() {
			t.Errorf("entry %+v", got)
		}
		if requestID == "" || got.RequestID != requestID {
			t.Errorf("request id %q, the router gave %q", got.RequestID, requestID)
		}
		if len(got.Changes) != 1 || got.Changes["status"].From != "pending" || got.Changes["status"].To != "paid" {
			t.Errorf("changes %+v, want only status pending -> paid", got.Changes)
		}
	})
}

func TestChangesAreStoredRedacted(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		log, db := newLog(t, e)
		ctx := context.Background()
		if err := log.Record(ctx, db, activity.Entry{Action: "user.updated", Subject: "user", SubjectID: "7", Actor: "admin",
			Changes: activity.Diff(map[string]any{"password": "old-pw", "note": ""}, map[string]any{"password": "new-pw", "note": "card 4242424242424242"})}); err != nil {
			t.Fatal(err)
		}
		var raw string
		if err := db.QueryRow(`SELECT changes FROM tjo_activity`).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		for _, leak := range []string{"old-pw", "new-pw", "4242424242424242"} {
			if strings.Contains(raw, leak) {
				t.Errorf("%q stored: %s", leak, raw)
			}
		}
		if !strings.Contains(raw, "[REDACTED]") || !strings.Contains(raw, "[CARD ****4242]") {
			t.Errorf("stored %s", raw)
		}
	})
}

func TestForIsNewestFirstAndCaseSensitive(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		log, db := newLog(t, e)
		at := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		log.SetClock(func() time.Time { return at }) // every entry in the same millisecond
		ctx := context.Background()
		for _, s := range []struct{ id, action string }{{"AbC", "one"}, {"abc", "other"}, {"AbC", "two"}, {"AbC", "three"}} {
			if err := log.Record(ctx, db, activity.Entry{Action: s.action, Subject: "order", SubjectID: s.id}); err != nil {
				t.Fatal(err)
			}
		}
		entries, err := log.For(ctx, "order", "AbC", 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 2 || entries[0].Action != "three" || entries[1].Action != "two" || !entries[0].At.Equal(at) {
			t.Errorf("entries %+v, want three then two", entries)
		}
		if other, _ := log.For(ctx, "order", "abc", 10); len(other) != 1 || other[0].Action != "other" {
			t.Errorf("abc %+v", other)
		}
	})
}

// An entry with an explicit actor or request ID keeps it; a nil executor is
// refused instead of writing outside the caller's transaction; an entry
// without an action or subject is refused.
func TestRecordRefusesWhatItCannotWrite(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		log, db := newLog(t, e)
		ctx := activity.WithActor(context.Background(), "from-context")
		if err := log.Record(ctx, nil, activity.Entry{Action: "a", Subject: "s", SubjectID: "1"}); !errors.Is(err, activity.ErrNoExecer) {
			t.Errorf("nil executor: %v", err)
		}
		var nilTx *sql.Tx
		if err := log.Record(ctx, nilTx, activity.Entry{Action: "a", Subject: "s", SubjectID: "1"}); !errors.Is(err, activity.ErrNoExecer) {
			t.Errorf("nil *sql.Tx: %v", err)
		}
		for _, bad := range []activity.Entry{{Subject: "s"}, {Action: "a"}} {
			if err := log.Record(ctx, db, bad); err == nil {
				t.Errorf("%+v was recorded", bad)
			}
		}
		if err := log.Record(ctx, db, activity.Entry{Action: "a", Subject: "s", SubjectID: "1", Actor: "explicit", RequestID: "req-1"}); err != nil {
			t.Fatal(err)
		}
		entries, _ := log.For(ctx, "s", "1", 10)
		if len(entries) != 1 || entries[0].Actor != "explicit" || entries[0].RequestID != "req-1" {
			t.Errorf("entries %+v", entries)
		}
	})
}

func TestPruneAndMigrate(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		ctx := context.Background()
		// Instances starting together all migrate.
		var wg sync.WaitGroup
		errs := make([]error, 4)
		for i := range errs {
			wg.Go(func() { errs[i] = activity.New(db, driverName(e)).Migrate(ctx) })
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		log := activity.New(db, driverName(e))
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		log.SetClock(func() time.Time { return now })
		for _, age := range []time.Duration{48 * time.Hour, time.Hour} {
			now = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC).Add(-age)
			if err := log.Record(ctx, db, activity.Entry{Action: "a", Subject: "s", SubjectID: "1"}); err != nil {
				t.Fatal(err)
			}
		}
		now = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		n, err := log.Prune(ctx, 24*time.Hour)
		if err != nil || n != 1 {
			t.Fatalf("Prune = %d, %v", n, err)
		}
		if left, _ := log.For(ctx, "s", "1", 10); len(left) != 1 || !left[0].At.Equal(now.Add(-time.Hour)) {
			t.Errorf("left %+v", left)
		}
	})
}

func TestMigrateTakesTheSchemaLock(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		if e.Kind != testdb.KindPostgres {
			t.Skip("the schema lock is PostgreSQL's")
		}
		db := e.Open(t)
		testdb.SchemaLock(t, db, int64(pglock.ActivitySchema), "tjo_activity", activity.New(db, "postgres").Migrate)
	})
}

func TestDiff(t *testing.T) {
	d := activity.Diff(map[string]any{"a": 1, "b": "x", "gone": true}, map[string]any{"a": 1, "b": "y", "new": 2})
	if len(d) != 3 || d["b"].From != "x" || d["b"].To != "y" || d["gone"].To != nil || d["new"].From != nil || d["new"].To != 2 {
		t.Errorf("Diff = %+v", d)
	}
}

// SetClock(nil), as with an app whose Clock is unset, means time.Now.
func TestSetClockNilIsTimeNow(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		log, db := newLog(t, e)
		log.SetClock(nil)
		ctx := context.Background()
		if err := log.Record(ctx, db, activity.Entry{Action: "a", Subject: "s", SubjectID: "1"}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Prune(ctx, time.Hour); err != nil {
			t.Fatal(err)
		}
		entries, _ := log.For(ctx, "s", "1", 1)
		if len(entries) != 1 || time.Since(entries[0].At) > time.Minute {
			t.Errorf("entries %+v", entries)
		}
	})
}
