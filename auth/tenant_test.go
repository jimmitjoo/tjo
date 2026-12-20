package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jimmitjoo/tjo/tenant"
)

type membersOnly struct {
	OrganizationStore
	members map[string]bool // orgID + "/" + accountID
}

func (m membersOnly) MembershipOf(_ context.Context, orgID, accountID string) (*Membership, error) {
	if orgID == "broken" {
		return nil, errors.New("database down")
	}
	if m.members[orgID+"/"+accountID] {
		return &Membership{OrganizationID: orgID, AccountID: accountID, Role: RoleMember}, nil
	}
	return nil, nil
}

// TenantMembers lets a request act for an organization only when its
// account is a member (#171).
func TestTenantMembersThroughTheMiddleware(t *testing.T) {
	store := membersOnly{members: map[string]bool{"org_1/ada": true}}
	account := func(r *http.Request) (string, bool) {
		id := r.Header.Get("X-Account")
		return id, id != ""
	}
	h := tenant.Middleware(tenant.Config{Resolve: tenant.Header("X-Tenant"), Authorize: TenantMembers(store, account)})(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for _, c := range []struct {
		org, account string
		code         int
	}{{"org_1", "ada", 204}, {"org_1", "bob", 403}, {"org_2", "ada", 403}, {"org_1", "", 401}, {"broken", "ada", 403}} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("X-Tenant", c.org)
		if c.account != "" {
			r.Header.Set("X-Account", c.account)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.code {
			t.Errorf("%+v: %d", c, w.Code)
		}
	}
}

func TestTenantMembersNeedsAStoreAndAnAccount(t *testing.T) {
	for name, f := range map[string]func(){
		"store":   func() { TenantMembers(nil, func(*http.Request) (string, bool) { return "", false }) },
		"account": func() { TenantMembers(membersOnly{}, nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("no %s: no panic", name)
				}
			}()
			f()
		}()
	}
}
