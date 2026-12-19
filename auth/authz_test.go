package auth

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/authz"
)

func TestActorForOrganizationPopulatesRoleAndScopes(t *testing.T) {
	store := newOrgStore()
	perms := DefaultPermissions()
	ctx := context.Background()

	if err := store.AddMember(ctx, &Membership{
		OrganizationID: "org-1",
		AccountID:      "u-owner",
		Role:           RoleOwner,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddMember(ctx, &Membership{
		OrganizationID: "org-1",
		AccountID:      "u-member",
		Role:           RoleMember,
	}); err != nil {
		t.Fatal(err)
	}

	gate := authz.New()
	gate.Define("manage-billing", func(_ context.Context, actor authz.Actor, _ any) bool {
		return actor.OrganizationID == "org-1" && actor.HasScope(string(PermManageBilling))
	})

	owner, err := ActorForOrganization(ctx, store, perms, "org-1", "u-owner")
	if err != nil {
		t.Fatal(err)
	}
	if !gate.Allows(authz.WithActor(ctx, owner), "manage-billing", nil) {
		t.Error("owner should pass manage-billing gate via PermManageBilling scope")
	}

	member, err := ActorForOrganization(ctx, store, perms, "org-1", "u-member")
	if err != nil {
		t.Fatal(err)
	}
	if gate.Allows(authz.WithActor(ctx, member), "manage-billing", nil) {
		t.Error("member should not pass manage-billing gate")
	}

	// Removing membership revokes access on the next lookup immediately.
	// Add a co-owner first so removing u-owner respects the last-owner invariant.
	if err := store.AddMember(ctx, &Membership{
		OrganizationID: "org-1",
		AccountID:      "u-co-owner",
		Role:           RoleOwner,
	}); err != nil {
		t.Fatal(err)
	}
	if err := RemoveMember(ctx, store, "org-1", "u-owner"); err != nil {
		t.Fatal(err)
	}
	revoked, err := ActorForOrganization(ctx, store, perms, "org-1", "u-owner")
	if err != nil {
		t.Fatal(err)
	}
	if revoked.OrganizationID != "" || revoked.Role != "" || len(revoked.Scopes) != 0 {
		t.Errorf("revoked member kept org/role/scopes: %+v", revoked)
	}
	if gate.Allows(authz.WithActor(ctx, revoked), "manage-billing", nil) {
		t.Error("revoked owner must not pass manage-billing gate")
	}
}

func TestActorMiddlewareReadsOrganizationFromContext(t *testing.T) {
	store := newOrgStore()
	perms := DefaultPermissions()
	if err := store.AddMember(context.Background(), &Membership{
		OrganizationID: "org-42",
		AccountID:      "u-1",
		Role:           RoleAdmin,
	}); err != nil {
		t.Fatal(err)
	}

	gate := authz.New()
	gate.Define("manage-org", func(_ context.Context, actor authz.Actor, _ any) bool {
		return actor.OrganizationID == "org-42" && actor.HasScope(string(PermManageOrg))
	})

	mw := ActorMiddleware(store, perms, func(r *http.Request) (string, string, error) {
		return "", r.Header.Get("X-Account"), nil
	})
	handler := mw(gate.Require("manage-org", nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(WithOrganization(req.Context(), "org-42"))
	req.Header.Set("X-Account", "u-1")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("admin status = %d, want 200", rec.Code)
	}

	// Non-member in org-42 gets 403.
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2 = req2.WithContext(WithOrganization(req2.Context(), "org-42"))
	req2.Header.Set("X-Account", "stranger")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)

	if rec2.Code != http.StatusForbidden {
		t.Fatalf("stranger status = %d, want 403", rec2.Code)
	}
}

func TestActorMiddlewareLogsWhoErrorsAndDenies(t *testing.T) {
	var logBuf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	gate := authz.New()
	gate.Define("manage-org", func(_ context.Context, actor authz.Actor, _ any) bool {
		return actor.IsAuthenticated()
	})

	mw := ActorMiddleware(newOrgStore(), DefaultPermissions(), func(*http.Request) (string, string, error) {
		return "", "", errors.New("session store unavailable")
	})
	h := mw(gate.Require("manage-org", nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if !strings.Contains(logBuf.String(), "auth: could not resolve actor") || !strings.Contains(logBuf.String(), "session store unavailable") {
		t.Errorf("expected who error to be logged, got %q", logBuf.String())
	}
}
