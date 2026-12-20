package flags_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/jimmitjoo/tjo/authz"
	"github.com/jimmitjoo/tjo/flags"
	"github.com/jimmitjoo/tjo/jobs"
)

// router answers "on" or "off" for new-checkout, for the user named in the
// X-User header.
func router(s *flags.Set) http.Handler {
	r := chi.NewRouter()
	r.Use(s.Middleware(func(r *http.Request) flags.Subject {
		return flags.Subject{User: r.Header.Get("X-User")}
	}))
	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		if flags.Enabled(r.Context(), "new-checkout") {
			fmt.Fprint(w, "on")
			return
		}
		fmt.Fprint(w, "off")
	})
	return r
}

func ask(h http.Handler, userID string) string {
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-User", userID)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Body.String()
}

// Through the router, a user's answer is the same on every request, and a
// rule changed between requests is seen on the next one: nothing is kept
// from one request to the next.
func TestTheMiddlewareAnswersPerRequest(t *testing.T) {
	eachSet(t, func(t *testing.T, _ *sql.DB, _ jobs.Dialect, s *flags.Set) {
		h := router(s)
		setRule(t, s, "new-checkout", flags.Rule{Percent: 50})
		for i := range 200 {
			id := fmt.Sprint("user-", i)
			want := map[bool]string{true: "on", false: "off"}[s.Enabled(context.Background(), "new-checkout", user(id))]
			for range 3 {
				if got := ask(h, id); got != want {
					t.Fatalf("%s: the router says %s, the set says %s", id, got, want)
				}
			}
		}
		setRule(t, s, "new-checkout", flags.Rule{Percent: 0, Users: []string{"vip"}})
		if ask(h, "vip") != "on" || ask(h, "user-1") != "off" {
			t.Error("a rule changed between requests is not seen on the next request")
		}
	})
}

// Requests in flight at once each get their own subject's answer.
func TestConcurrentRequestsKeepTheirOwnSubject(t *testing.T) {
	eachSet(t, func(t *testing.T, _ *sql.DB, _ jobs.Dialect, s *flags.Set) {
		setRule(t, s, "new-checkout", flags.Rule{Users: []string{"vip"}})
		h := router(s)
		errs := make(chan error, 40)
		for i := range 40 {
			go func() {
				id, want := "someone", "off"
				if i%2 == 0 {
					id, want = "vip", "on"
				}
				if got := ask(h, id); got != want {
					errs <- fmt.Errorf("%s got %s", id, got)
					return
				}
				errs <- nil
			}()
		}
		for range 40 {
			if err := <-errs; err != nil {
				t.Error(err)
			}
		}
	})
}

// Without the middleware, flags.Enabled says no rather than guessing.
func TestEnabledWithoutTheMiddlewareIsOff(t *testing.T) {
	if flags.Enabled(context.Background(), "new-checkout") {
		t.Error("flags.Enabled is on in a context the middleware never saw")
	}
}

// ActorSubject is the authz actor: its ID is the user and its organization
// the tenant.
func TestActorSubjectReadsTheAuthzActor(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	if got := flags.ActorSubject(req); got != (flags.Subject{}) {
		t.Errorf("ActorSubject without an actor = %+v", got)
	}
	req = req.WithContext(authz.WithActor(req.Context(), authz.Actor{ID: "u-7", OrganizationID: "acme"}))
	if got := flags.ActorSubject(req); got != (flags.Subject{User: "u-7", Tenant: "acme"}) {
		t.Errorf("ActorSubject = %+v", got)
	}
}

// Middleware(nil) asks for no subject: every request is anonymous, so it
// gets rules for nobody in particular (a rollout at 100 percent, or the
// default), and not a panic.
func TestMiddlewareWithoutASubjectIsAnonymous(t *testing.T) {
	eachSet(t, func(t *testing.T, db *sql.DB, dialect jobs.Dialect, s *flags.Set) {
		h := s.Middleware(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, flags.Enabled(r.Context(), "new-checkout"))
		}))
		get := func() string {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
			return rec.Body.String()
		}
		if got := get(); got != "false" {
			t.Errorf("without a rule: %s, want false", got)
		}
		if err := s.SetRule(context.Background(), "new-checkout", flags.Rule{Percent: 100}); err != nil {
			t.Fatal(err)
		}
		if got := get(); got != "true" {
			t.Errorf("at 100 percent: %s, want true", got)
		}
	})
}
