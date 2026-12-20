package api_test

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jimmitjoo/tjo/activity"
	"github.com/jimmitjoo/tjo/api"
	"github.com/jimmitjoo/tjo/internal/reqid"
	_ "modernc.org/sqlite"
)

// Regression (#592): activity.Log.Record inside an API handler captures the
// request ID by itself. Since #596 api.New's own reqid.Middleware gives it.
func TestAPIBridgesRequestIDToActivityLog(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	log := activity.New(db, "sqlite")
	if err := log.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	a := api.New(nil)
	var wantID string
	a.Router.Get("/orders/42", func(w http.ResponseWriter, r *http.Request) {
		wantID = reqid.From(r.Context())
		if err := log.Record(r.Context(), db, activity.Entry{
			Actor:     "user:2",
			Action:    "order.viewed",
			Subject:   "orders",
			SubjectID: "42",
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	rec := httptest.NewRecorder()
	a.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/orders/42", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("GET /orders/42 = %d %s, want 204", rec.Code, rec.Body.String())
	}
	if wantID == "" {
		t.Fatal("reqid.From returned an empty ID")
	}

	entries, err := log.For(context.Background(), "orders", "42", 5)
	if err != nil || len(entries) != 1 {
		t.Fatalf("log.For = %+v, %v; want 1 entry", entries, err)
	}
	if entries[0].RequestID != wantID {
		t.Errorf("activity RequestID = %q, want %q", entries[0].RequestID, wantID)
	}
}
