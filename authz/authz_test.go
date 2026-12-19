package authz_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/authz"
)

type testOrder struct {
	ID             string
	OwnerID        string
	OrganizationID string
	Public         bool
}

func TestGateFailsClosedByDefault(t *testing.T) {
	gate := authz.New()

	err := gate.Authorize(context.Background(), "anything", nil)
	if !errors.Is(err, authz.ErrUnauthenticated) {
		t.Fatalf("unauthenticated Authorize = %v, want ErrUnauthenticated", err)
	}
	if gate.Allows(context.Background(), "anything", nil) {
		t.Fatal("unauthenticated Allows = true, want false")
	}

	ctx := authz.WithActor(context.Background(), authz.Actor{ID: "u1"})
	err = gate.Authorize(ctx, "unknown-ability", nil)
	if !errors.Is(err, authz.ErrDenied) {
		t.Fatalf("unknown ability Authorize = %v, want ErrDenied", err)
	}
	if gate.Allows(ctx, "unknown-ability", nil) {
		t.Fatal("unknown ability Allows = true, want false")
	}
}

func TestRegistrationPanicsOnMistakes(t *testing.T) {
	gate := authz.New()

	cases := map[string]func(){
		"empty Define ability": func() { gate.Define("", func(context.Context, authz.Actor, any) bool { return true }) },
		"nil Define rule":      func() { gate.Define("view", nil) },
		"nil Before hook":      func() { gate.Before(nil) },
		"nil PolicyFor gate": func() {
			authz.PolicyFor[testOrder](nil, "orders", func(context.Context, authz.Actor, string, testOrder) bool { return true })
		},
		"nil PolicyFor rule": func() { authz.PolicyFor[testOrder](gate, "orders", nil) },
	}
	for name, fn := range cases {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("%s did not panic", name)
				}
			}()
			fn()
		})
	}
}

func TestGateDefineAndPolicyFor(t *testing.T) {
	gate := authz.New()
	gate.Define("access-billing", func(_ context.Context, actor authz.Actor, _ any) bool {
		return actor.HasScope("billing:manage")
	})
	authz.PolicyFor(gate, "orders", func(ctx context.Context, actor authz.Actor, ability string, o testOrder) bool {
		switch ability {
		case "list", "create":
			return actor.OrganizationID != "" && actor.HasRole("owner", "admin", "member")
		case "view":
			return o.Public || (actor.IsAuthenticated() && (o.OwnerID == actor.ID || o.OrganizationID == actor.OrganizationID))
		case "edit", "update":
			return actor.IsAuthenticated() && (o.OwnerID == actor.ID || (o.OrganizationID == actor.OrganizationID && actor.HasRole("owner", "admin")))
		case "delete":
			return actor.HasRole("owner")
		default:
			return false
		}
	})

	ownerCtx := authz.WithActor(context.Background(), authz.Actor{
		ID:             "u1",
		OrganizationID: "org-1",
		Role:           "owner",
		Scopes:         []string{"billing:manage"},
	})
	aliceCtx := authz.WithActor(context.Background(), authz.Actor{
		ID:             "alice",
		OrganizationID: "org-1",
		Role:           "member",
	})
	bobCtx := authz.WithActor(context.Background(), authz.Actor{
		ID:             "bob",
		OrganizationID: "org-1",
		Role:           "member",
	})

	if !gate.Allows(ownerCtx, "access-billing", nil) {
		t.Error("owner with billing:manage scope should pass access-billing")
	}
	if gate.Allows(aliceCtx, "access-billing", nil) {
		t.Error("member without billing:manage scope should not pass access-billing")
	}

	order := testOrder{ID: "ord-1", OwnerID: "alice", OrganizationID: "org-1", Public: true}
	if !gate.Allows(aliceCtx, "edit", order) {
		t.Error("order owner alice should be allowed to edit (value)")
	}
	if !gate.Allows(ownerCtx, "edit", &order) {
		t.Error("org owner should be allowed to edit (pointer)")
	}
	if gate.Allows(bobCtx, "edit", order) {
		t.Error("bob should not be allowed to edit alice's order")
	}
	if gate.Allows(ownerCtx, "edit", (*testOrder)(nil)) {
		t.Error("nil typed pointer must fail closed")
	}
	if !gate.Allows(aliceCtx, "list", authz.Resource{Name: "orders"}) {
		t.Error("named Resource policy should allow member to list orders")
	}
	if !gate.Allows(context.Background(), "view", order) {
		t.Error("guest should be allowed to view public order")
	}
	privateOrder := testOrder{ID: "ord-2", OwnerID: "alice", OrganizationID: "org-1", Public: false}
	if err := gate.Authorize(context.Background(), "view", privateOrder); !errors.Is(err, authz.ErrUnauthenticated) {
		t.Errorf("guest viewing private order = %v, want ErrUnauthenticated", err)
	}
}

func TestGateBeforeHook(t *testing.T) {
	gate := authz.New()
	gate.Before(func(_ context.Context, actor authz.Actor, _ string, _ any) (bool, bool) {
		if actor.HasRole("superadmin") {
			return true, true
		}
		return false, false
	})

	super := authz.WithActor(context.Background(), authz.Actor{ID: "root", Role: "superadmin"})
	if !gate.Allows(super, "unregistered-ability", nil) {
		t.Error("superadmin Before hook should grant access")
	}

	// Before hook must never run for an unauthenticated guest.
	if gate.Allows(context.Background(), "unregistered-ability", nil) {
		t.Error("guest must fail closed even with Before hook")
	}
}

func TestRequireMiddlewareThroughRouter(t *testing.T) {
	var logBuf bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	gate := authz.New()
	authz.PolicyFor(gate, "orders", func(_ context.Context, actor authz.Actor, ability string, o testOrder) bool {
		switch ability {
		case "view":
			return o.Public || (actor.IsAuthenticated() && o.OwnerID == actor.ID)
		case "edit":
			return actor.IsAuthenticated() && o.OwnerID == actor.ID
		default:
			return false
		}
	})

	orders := map[string]testOrder{
		"1": {ID: "1", OwnerID: "alice", OrganizationID: "org-1", Public: true},
		"2": {ID: "2", OwnerID: "alice", OrganizationID: "org-1", Public: false},
	}

	r := chi.NewRouter()
	r.Use(gate.Attach)
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if user := req.Header.Get("X-User"); user != "" {
				req = req.WithContext(authz.WithActor(req.Context(), authz.Actor{ID: user}))
			}
			next.ServeHTTP(w, req)
		})
	})

	loadOrder := func(req *http.Request) (any, error) {
		return orders[chi.URLParam(req, "id")], nil
	}

	r.With(gate.Require("view", loadOrder)).Get("/orders/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	r.With(gate.Require("edit", loadOrder)).Post("/orders/{id}", func(w http.ResponseWriter, req *http.Request) {
		if !authz.Allows(req.Context(), "edit", orders[chi.URLParam(req, "id")]) {
			t.Error("context Allows returned false inside authorized handler")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	t.Run("guest allowed on public resource gets 200", func(t *testing.T) {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/orders/1", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("guest public view status = %d, want 200", rec.Code)
		}
	})

	t.Run("guest denied on API route gets 401 JSON", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/orders/1", nil)
		req.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("guest API status = %d, want 401", rec.Code)
		}
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("expected JSON 401 body, got %q: %v", rec.Body.String(), err)
		}
		if body["code"] != "UNAUTHENTICATED" {
			t.Errorf("code = %q, want UNAUTHENTICATED", body["code"])
		}
	})

	t.Run("guest denied on browser route redirects when LoginURL is set", func(t *testing.T) {
		loginGate := authz.New()
		loginGate.LoginURL = "/login"
		rr := chi.NewRouter()
		rr.With(loginGate.Require("secret", nil)).Get("/secret", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		rec := httptest.NewRecorder()
		rr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/secret", nil))

		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Fatalf("got %d Location=%q, want 303 /login", rec.Code, rec.Header().Get("Location"))
		}
	})

	t.Run("right user gets 200", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/orders/1", nil)
		req.Header.Set("X-User", "alice")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
	})

	t.Run("wrong user gets 403 JSON for API request and denial is logged", func(t *testing.T) {
		logBuf.Reset()
		req := httptest.NewRequest(http.MethodPost, "/orders/1", nil)
		req.Header.Set("X-User", "bob")
		req.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("expected JSON 403 body, got %q: %v", rec.Body.String(), err)
		}
		if body["code"] != "FORBIDDEN" {
			t.Errorf("code = %q, want FORBIDDEN", body["code"])
		}
		if !strings.Contains(logBuf.String(), "authz: access denied") || !strings.Contains(logBuf.String(), "actor=bob") {
			t.Errorf("expected denial log with actor=bob, got %q", logBuf.String())
		}
	})

	t.Run("custom OnDeny renders configured page", func(t *testing.T) {
		customGate := authz.New()
		customGate.OnDeny = func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("custom denied page"))
		}
		rr := chi.NewRouter()
		rr.With(customGate.Require("admin", nil)).Get("/secret", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		rec := httptest.NewRecorder()
		rr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/secret", nil))

		if rec.Code != http.StatusForbidden || rec.Body.String() != "custom denied page" {
			t.Fatalf("got %d %q, want 403 custom denied page", rec.Code, rec.Body.String())
		}
	})
}

func TestGateConcurrentUseRaceFree(t *testing.T) {
	gate := authz.New()
	gate.Define("read", func(_ context.Context, actor authz.Actor, _ any) bool {
		return actor.ID != ""
	})
	ctx := authz.WithActor(context.Background(), authz.Actor{ID: "u1"})

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if !gate.Allows(ctx, "read", nil) {
					t.Error("expected read to be allowed")
				}
			}
		}()
	}
	wg.Wait()
}

// A named policy given a Resource whose Record is not its type used to be
// handed the zero value of the type, so every rule that says no for some
// records ("not if it is published") said yes. It is refused instead: a
// policy cannot judge a record it was not given.
func TestPolicyForRefusesARecordOfAnotherType(t *testing.T) {
	gate := authz.New()
	var judged []testOrder
	authz.PolicyFor(gate, "orders", func(_ context.Context, actor authz.Actor, ability string, o testOrder) bool {
		judged = append(judged, o)
		return actor.HasRole("member") && !o.Public
	})
	ctx := authz.WithActor(context.Background(), authz.Actor{ID: "alice", Role: "member"})

	public := testOrder{ID: "ord-1", Public: true}
	for name, record := range map[string]any{
		"a map":           map[string]any{"ID": "ord-1", "Public": true},
		"another struct":  struct{ Public bool }{true},
		"a nil typed map": map[string]any(nil),
		"a string":        "ord-1",
	} {
		judged = nil
		if gate.Allows(ctx, "delete", authz.Resource{Name: "orders", Record: record}) {
			t.Errorf("a Record that is %s was allowed", name)
		}
		if len(judged) != 0 {
			t.Errorf("a Record that is %s was judged as %+v", name, judged)
		}
	}

	// The record's own type, by value and by pointer, is judged.
	if gate.Allows(ctx, "delete", authz.Resource{Name: "orders", Record: public}) {
		t.Error("the public order was allowed")
	}
	if gate.Allows(ctx, "delete", authz.Resource{Name: "orders", Record: &public}) {
		t.Error("the public order, by pointer, was allowed")
	}
	if !gate.Allows(ctx, "delete", authz.Resource{Name: "orders", Record: testOrder{ID: "ord-2"}}) {
		t.Error("a private order was refused")
	}

	// No record at all is the collection-level question, judged with the
	// zero value as before.
	if !gate.Allows(ctx, "list", authz.Resource{Name: "orders"}) {
		t.Error("the collection-level question was refused")
	}
}

// A policy registered for *T is given nil for a collection-level question,
// which is how a field rule that depends on the record tells "no record"
// from a record whose fields are zero.
func TestPolicyForAPointerTypeGetsNilWithoutARecord(t *testing.T) {
	gate := authz.New()
	var got []*testOrder
	authz.PolicyFor(gate, "orders", func(_ context.Context, _ authz.Actor, _ string, o *testOrder) bool {
		got = append(got, o)
		return o != nil && o.Public
	})
	ctx := authz.WithActor(context.Background(), authz.Actor{ID: "alice"})

	if gate.Allows(ctx, "view", authz.Resource{Name: "orders", Field: "email"}) {
		t.Error("the column without a record was allowed")
	}
	if !gate.Allows(ctx, "view", authz.Resource{Name: "orders", Field: "email", Record: &testOrder{Public: true}}) {
		t.Error("the column of a public order was refused")
	}
	if len(got) != 2 || got[0] != nil || got[1] == nil {
		t.Errorf("the policy was given %v, want nil and then the order", got)
	}
}

// A policy written for the row as a map, which is what the admin panel
// passed before it passed the typed record, is given Resource.Row when the
// Record is a struct: it is not refused for every record.
func TestPolicyForAMapIsGivenTheRow(t *testing.T) {
	gate := authz.New()
	var got []map[string]any
	authz.PolicyFor(gate, "orders", func(_ context.Context, _ authz.Actor, _ string, row map[string]any) bool {
		got = append(got, row)
		return row == nil || row["public"] != true
	})
	ctx := authz.WithActor(context.Background(), authz.Actor{ID: "alice"})

	private := authz.Resource{Name: "orders", Record: &testOrder{ID: "ord-1"}, Row: map[string]any{"id": "ord-1", "public": false}}
	public := authz.Resource{Name: "orders", Record: &testOrder{ID: "ord-2", Public: true}, Row: map[string]any{"id": "ord-2", "public": true}}
	if !gate.Allows(ctx, "delete", private) {
		t.Error("the private order was refused: the map policy was not given the row")
	}
	if gate.Allows(ctx, "delete", public) {
		t.Error("the public order was allowed")
	}
	if len(got) != 2 || got[0]["id"] != "ord-1" || got[1]["id"] != "ord-2" {
		t.Errorf("the policy was given %v", got)
	}

	// A struct record without a row is still refused, not judged as nil.
	got = nil
	if gate.Allows(ctx, "delete", authz.Resource{Name: "orders", Record: &testOrder{ID: "ord-3"}}) || len(got) != 0 {
		t.Errorf("a record with no row was allowed or judged as %v", got)
	}
}

// A policy registered for *T is given a record passed by value too, as a
// pointer to a copy: T and *T are one policy either way round.
func TestPolicyForAPointerTypeTakesARecordByValue(t *testing.T) {
	gate := authz.New()
	authz.PolicyFor(gate, "orders", func(_ context.Context, _ authz.Actor, _ string, o *testOrder) bool {
		return o != nil && !o.Public
	})
	ctx := authz.WithActor(context.Background(), authz.Actor{ID: "alice"})

	if !gate.Allows(ctx, "delete", authz.Resource{Name: "orders", Record: testOrder{ID: "ord-1"}}) {
		t.Error("a private order by value was refused")
	}
	if gate.Allows(ctx, "delete", authz.Resource{Name: "orders", Record: testOrder{ID: "ord-2", Public: true}}) {
		t.Error("a public order by value was allowed")
	}
	if !gate.Allows(ctx, "delete", testOrder{ID: "ord-1"}) {
		t.Error("a private order passed directly by value was refused")
	}
}
