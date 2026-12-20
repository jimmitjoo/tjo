package tjo

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/jimmitjoo/tjo/activity"
	_ "modernc.org/sqlite"
)

// Regression (#592): tjo's main router bridges chi's middleware.RequestID into
// internal/reqid so activity.Log.Record captures the request ID automatically
// without activity importing chi/v5/middleware.
func TestRoutesBridgesRequestIDToActivityLog(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	log := activity.New(db, "sqlite")
	if err := log.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	mux, err := newRoutableApp(false).routes()
	if err != nil {
		t.Fatalf("routes(): %v", err)
	}

	var wantID string
	mux.Get("/ping", func(w http.ResponseWriter, r *http.Request) {
		wantID = middleware.GetReqID(r.Context())
		if err := log.Record(r.Context(), db, activity.Entry{
			Actor:     "user:1",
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
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ping", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("GET /ping = %d %s, want 204", rec.Code, rec.Body.String())
	}
	if wantID == "" {
		t.Fatal("chi middleware.GetReqID returned empty ID")
	}

	entries, err := log.For(context.Background(), "orders", "42", 5)
	if err != nil || len(entries) != 1 {
		t.Fatalf("log.For = %+v, %v; want 1 entry", entries, err)
	}
	if entries[0].RequestID != wantID {
		t.Errorf("activity RequestID = %q, want %q", entries[0].RequestID, wantID)
	}
}
