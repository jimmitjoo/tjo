package auth

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/jimmitjoo/tjo/authz"
)

// ActorForOrganization resolves an account's live membership in orgID from
// store and returns an authz.Actor carrying the account ID, organization ID,
// role and granted permissions as scopes.
//
// Membership is looked up on every call rather than cached in a session, for
// the same reason Authorize does: removing a member revokes access immediately.
// When the account is not a member of orgID, the returned Actor carries ID
// only (empty OrganizationID, Role and Scopes) so organization policies deny.
func ActorForOrganization(ctx context.Context, store OrganizationStore, perms Permissions, orgID, accountID string) (authz.Actor, error) {
	actor := authz.Actor{ID: accountID}
	if accountID == "" || orgID == "" || store == nil {
		return actor, nil
	}

	m, err := store.MembershipOf(ctx, orgID, accountID)
	if err != nil {
		return authz.Actor{}, err
	}
	if m == nil {
		return actor, nil
	}

	granted := perms[m.Role]
	scopes := make([]string, len(granted))
	for i, p := range granted {
		scopes[i] = string(p)
	}

	actor.OrganizationID = orgID
	actor.Role = string(m.Role)
	actor.Scopes = scopes
	return actor, nil
}

// ActorMiddleware resolves the incoming request's authenticated account and
// active organization into an authz.Actor and attaches it to the request
// context via authz.WithActor.
//
// who returns (orgID, accountID, err) for the request. If orgID is empty, the
// middleware checks auth.OrganizationFrom(r.Context()). If err is non-nil or
// accountID is empty, the request proceeds unauthenticated (so downstream
// authz.Require fails closed).
func ActorMiddleware(store OrganizationStore, perms Permissions, who func(*http.Request) (orgID, accountID string, err error)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if who == nil {
				next.ServeHTTP(w, r)
				return
			}

			orgID, accountID, err := who(r)
			if err != nil {
				slog.Error("auth: could not resolve actor", "error", err)
				next.ServeHTTP(w, r)
				return
			}
			if accountID == "" {
				next.ServeHTTP(w, r)
				return
			}
			if orgID == "" {
				if fromCtx, ctxErr := OrganizationFrom(r.Context()); ctxErr == nil {
					orgID = fromCtx
				}
			}

			actor, err := ActorForOrganization(r.Context(), store, perms, orgID, accountID)
			if err != nil {
				http.Error(w, "internal server error", http.StatusInternalServerError)
				return
			}

			ctx := authz.WithActor(r.Context(), actor)
			if actor.OrganizationID != "" {
				ctx = WithOrganization(ctx, actor.OrganizationID)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
