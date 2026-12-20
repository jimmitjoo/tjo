package auth

import (
	"errors"
	"net/http"

	"github.com/jimmitjoo/tjo/tenant"
)

// errNotAMemberOfTenant is TenantMembers' refusal: tenant.Middleware answers
// it with 403 and does not say why.
var errNotAMemberOfTenant = errors.New("auth: not a member of the tenant's organization")

// TenantMembers is a tenant.Config.Authorize that treats a tenant as an
// organization and lets a request act for it only when its account is a
// member (#171). account returns the signed-in account's ID; without one the
// request is unauthenticated (401). A store error refuses too. It panics
// without either, at setup rather than on the first request.
func TenantMembers(store OrganizationStore, account func(r *http.Request) (string, bool)) func(r *http.Request, orgID string) error {
	if store == nil || account == nil {
		panic("auth: TenantMembers needs a store and an account function")
	}
	return func(r *http.Request, orgID string) error {
		accountID, ok := account(r)
		if !ok || accountID == "" {
			return tenant.ErrUnauthenticated
		}
		m, err := store.MembershipOf(r.Context(), orgID, accountID)
		if err != nil {
			return err
		}
		if m == nil {
			return errNotAMemberOfTenant
		}
		return nil
	}
}
