package tjo

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jimmitjoo/tjo/activity"
	"github.com/jimmitjoo/tjo/internal/reqid"
	_ "modernc.org/sqlite"
)

// Regression (#592): activity.Log.Record captures the request ID of tjo's
// main router by itself. Since #596 the router's own reqid.Middleware gives
// it, and neither the router nor activity imports chi/v5/middleware.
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
		wantID = reqid.From(r.Context())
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

// tjo.RequestID reads the ID tjo's router gave the request, the incoming
// X-Request-Id when it can be logged, so an application needs neither chi's
// middleware.GetReqID nor the activity package to read it (#596).
func TestRequestIDReadsTheRoutersID(t *testing.T) {
	mux, err := newRoutableApp(false).routes()
	if err != nil {
		t.Fatal(err)
	}
	var got, gotActivity string
	mux.Get("/id", func(w http.ResponseWriter, r *http.Request) {
		got, gotActivity = RequestID(r.Context()), activity.RequestIDFrom(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})

	req := httptest.NewRequest(http.MethodGet, "/id", nil)
	req.Header.Set("X-Request-Id", "from-the-proxy-1")
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if got != "from-the-proxy-1" || gotActivity != got {
		t.Errorf("RequestID = %q, activity = %q; want the incoming from-the-proxy-1 for both", got, gotActivity)
	}

	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/id", nil))
	if got == "" || got == "from-the-proxy-1" {
		t.Errorf("RequestID = %q without an incoming ID, want a new one", got)
	}

	if id := RequestID(context.Background()); id != "" {
		t.Errorf("RequestID outside a request = %q, want empty", id)
	}
}
