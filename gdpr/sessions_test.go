package gdpr_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alexedwards/scs/v2"
	"github.com/go-chi/chi/v5"

	"github.com/jimmitjoo/tjo/gdpr"
)

// sessionApp is a router whose /login/{id} signs in as id, and whose /me
// says who the request's session is.
func sessionApp(sm *scs.SessionManager) http.Handler {
	r := chi.NewRouter()
	r.Use(sm.LoadAndSave)
	r.Get("/login/{id}", func(w http.ResponseWriter, r *http.Request) {
		var id int
		fmt.Sscan(chi.URLParam(r, "id"), &id)
		sm.Put(r.Context(), "userID", id)
	})
	r.Get("/me", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, sm.GetInt(r.Context(), "userID"))
	})
	return r
}

// signIn returns the session cookie of a new device signed in as id.
func signIn(t *testing.T, h http.Handler, id int) *http.Cookie {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", fmt.Sprint("/login/", id), nil))
	for _, c := range rec.Result().Cookies() {
		return c
	}
	t.Fatal("no session cookie")
	return nil
}

func whoIs(h http.Handler, c *http.Cookie) string {
	r := httptest.NewRequest("GET", "/me", nil)
	r.AddCookie(c)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec.Body.String()
}

// Erasing a user's sessions signs them out on every device, and no one
// else; the export lists them by a hash of the token, never the token.
func TestSessionsSignsTheSubjectOutEverywhere(t *testing.T) {
	sm := scs.New()
	h := sessionApp(sm)
	phone, laptop, other := signIn(t, h, 7), signIn(t, h, 7), signIn(t, h, 8)

	src, err := gdpr.Sessions(sm, "userID")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	got, err := src.Export(ctx, gdpr.Subject{ID: "7"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(got)
	if strings.Count(string(b), "token_sha256") != 2 || strings.Contains(string(b), phone.Value) || strings.Contains(string(b), laptop.Value) {
		t.Errorf("export: %s", b)
	}
	var listed []struct {
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(b, &listed); err != nil || len(listed) != 2 || listed[0].ExpiresAt.IsZero() {
		t.Errorf("export %s does not say when each session expires (%v)", b, err)
	}

	for range 2 { // idempotent
		if err := src.Erase(ctx, gdpr.Subject{ID: "7"}); err != nil {
			t.Fatal(err)
		}
	}
	if whoIs(h, phone) != "0" || whoIs(h, laptop) != "0" {
		t.Error("a device is still signed in after the erasure")
	}
	if whoIs(h, other) != "8" {
		t.Error("the erasure signed out someone else")
	}
}

// notIterable is a store scs cannot list, which would make Iterate panic.
type notIterable struct{ scs.Store }

// A store that cannot list its sessions cannot answer for them: refused
// when the source is made, rather than a panic in the job.
func TestSessionsNeedsAStoreThatCanListSessions(t *testing.T) {
	sm := scs.New()
	sm.Store = notIterable{sm.Store}
	if _, err := gdpr.Sessions(sm, "userID"); err == nil {
		t.Error("Sessions accepted a store it cannot list")
	}
	if _, err := gdpr.Sessions(scs.New(), ""); err == nil {
		t.Error("Sessions accepted no key")
	}
	if _, err := gdpr.Sessions(nil, "userID"); err == nil {
		t.Error("Sessions accepted no session manager")
	}
}
