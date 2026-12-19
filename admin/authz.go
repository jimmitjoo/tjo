package admin

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/jimmitjoo/tjo/auth"
	"github.com/jimmitjoo/tjo/authz"
)

// Action is what a request is trying to do.
type Action string

const (
	ActionList   Action = "list"
	ActionView   Action = "view"
	ActionCreate Action = "create"
	ActionUpdate Action = "update"
	ActionDelete Action = "delete"

	// ActionProfile is reading a runtime profile: a heap dump, a CPU profile,
	// a goroutine trace.
	//
	// Its own action, and deliberately absent from DefaultPermissions, because
	// a heap dump contains whatever was in memory when it was taken -- session
	// identifiers, tokens, request bodies, decrypted secrets. Somebody who may
	// read the ops dashboard should not thereby be able to download the
	// process's memory, and RoleAuthorizer refuses actions its map does not
	// mention, so granting it has to be a decision somebody wrote down.
	ActionProfile Action = "profile"

	// ActionExport is downloading a resource's list as CSV: every row the
	// filters keep, at once, into a file the panel never sees again. Asked
	// with ActionList, which it needs too.
	//
	// Not in DefaultPermissions either, so RoleAuthorizer refuses it until
	// it is mapped. An AuthorizerFunc that refuses some actions and allows
	// the rest grants it, so refuse it there by name too.
	ActionExport Action = "export"
)

// The two ways to refuse, and the difference between them is what a visitor
// already knows.
//
// ErrUnauthenticated becomes 404: nobody has identified themselves, so the
// answer must not confirm that this path is an admin panel, that a resource by
// that name exists, or that the record they guessed at is real. An admin panel
// that announces itself has told a scanner where to point the credential
// stuffing.
//
// ErrForbidden becomes 403: this is a known account being told no. Hiding the
// panel from someone already looking at it buys nothing and produces support
// tickets about pages that "disappeared".
var (
	ErrUnauthenticated = errors.New("admin: not signed in")
	ErrForbidden       = errors.New("admin: not permitted")
)

// Query is one authorization question.
//
// Record is nil for a list or a create -- there is no row yet. Field is set
// only when the question is about one column, which is what makes per-field
// permissions possible without a second interface.
//
// The field contract: Action ActionView with a Field asks whether the column
// may be read, ActionCreate or ActionUpdate with a Field whether it may be
// written. Every surface that touches a column asks once per request and
// uses the one answer: list cells, sort, filters, search, form inputs, the
// fields a POST may carry, has-many blocks, belongs-to labels and the
// history. List surfaces ask with Record nil ("this column, for any
// record"), so a rule that depends on the record must refuse when Record is
// nil; the column then appears on the edit screen only.
//
// Model is the same record as Record, as a pointer to a value of the
// resource's Model type, filled from the row by db tag: what a policy
// written for the domain type judges. Nil when Record is nil, and when the
// row cannot be read as the model (a column missing, a value that does not
// fit its field); PolicyAuthorizer then refuses rather than judge an empty
// record.
type Query struct {
	Action   Action
	Resource string
	Field    string
	Record   map[string]any
	Model    any
}

// Context is what an authorizer and a bulk action are given.
type Context struct {
	context.Context

	// Request is the HTTP request behind this, for a session lookup or a
	// header. Never nil.
	Request *http.Request
}

// Authorizer decides who may do what.
//
// There is no default that allows anything. A panel without an authorizer
// refuses every request, because the failure mode of the other default is a
// CRUD interface to the whole database published to the internet.
type Authorizer interface {
	Allow(ctx Context, q Query) error
}

// AuthorizerFunc adapts a function.
type AuthorizerFunc func(ctx Context, q Query) error

func (f AuthorizerFunc) Allow(ctx Context, q Query) error { return f(ctx, q) }

// DenyAll refuses everything, invisibly. It is the zero-configuration default.
var DenyAll Authorizer = AuthorizerFunc(func(Context, Query) error {
	return ErrUnauthenticated
})

// AllowAll permits everything.
//
// For local development and for tests. Naming it this loudly is deliberate:
// it should be obvious in a diff, and it should be obvious in a review that a
// production configuration containing it is a finding.
var AllowAll Authorizer = AuthorizerFunc(func(Context, Query) error { return nil })

// Organization is how a request's account and organization are found.
//
// The panel cannot know where an application keeps them -- session, JWT, mTLS
// certificate -- so it asks. Return ("", "", ErrForbidden) for an
// unauthenticated request.
type Organization func(ctx Context) (orgID, accountID string, err error)

// RoleAuthorizer permits actions by the account's role in its organization,
// using the auth package's membership lookup.
//
// The lookup happens on every request rather than being read from the session.
// A session carrying the role keeps granting it after the person has been
// removed, until they happen to log out -- which is the difference between
// revocation and a suggestion.
//
// required maps an action to the permission it needs. Actions missing from the
// map are refused, so adding an action to this package cannot silently widen
// what an existing deployment allows. A RunAction missing from it is logged,
// once per action, the first time a signed-in person is refused it: a row or
// bulk action nobody may run is otherwise a button that silently is not
// there.
func RoleAuthorizer(store auth.OrganizationStore, perms auth.Permissions, who Organization, required map[Action]auth.Permission) Authorizer {
	var unmapped sync.Map
	return AuthorizerFunc(func(ctx Context, q Query) error {
		// Who first, so an anonymous request is invisible rather than
		// informative: an unmapped action would otherwise answer 403 and
		// confirm the panel to someone who never signed in.
		orgID, accountID, err := who(ctx)
		if err != nil || orgID == "" || accountID == "" {
			return ErrUnauthenticated
		}

		permission, ok := required[q.Action]
		if !ok {
			if strings.HasPrefix(string(q.Action), "run:") {
				if _, logged := unmapped.LoadOrStore(q.Action, true); !logged {
					slog.WarnContext(ctx, "admin: "+string(q.Action)+" is not in the permissions map, so it is refused to everyone until it is mapped to a permission")
				}
			}
			return ErrForbidden
		}

		if err := auth.Authorize(ctx, store, perms, orgID, accountID, permission); err != nil {
			return ErrForbidden
		}
		return nil
	})
}

// PolicyAuthorizer implements Authorizer on top of an authz.Gate so the admin
// panel and application handlers share the same policies.
//
// resolve extracts the authz.Actor for an incoming admin request; returning an
// error or an unauthenticated Actor yields ErrUnauthenticated (404 in admin,
// keeping the panel invisible to anonymous visitors). When resolve is nil,
// PolicyAuthorizer reads the actor already attached to ctx via authz.WithActor.
func PolicyAuthorizer(gate *authz.Gate, resolve func(ctx Context) (authz.Actor, error)) Authorizer {
	return AuthorizerFunc(func(ctx Context, q Query) error {
		if gate == nil {
			return ErrUnauthenticated
		}

		var (
			actor authz.Actor
			err   error
		)
		if resolve != nil {
			actor, err = resolve(ctx)
			if err != nil || !actor.IsAuthenticated() {
				return ErrUnauthenticated
			}
		} else {
			var ok bool
			actor, ok = authz.ActorFrom(ctx)
			if !ok || !actor.IsAuthenticated() {
				return ErrUnauthenticated
			}
		}

		checkCtx := authz.WithActor(ctx, actor)
		res := authz.Resource{
			Name:   q.Resource,
			Field:  q.Field,
			Record: q.Model,
			Row:    q.Record,
		}
		if res.Record == nil && q.Record != nil {
			// The row could not be read as the model. The map is not the
			// policy's type, so authz.PolicyFor refuses it: judging the zero
			// value instead is how "not if it is published" used to allow
			// the published one.
			res.Record = q.Record
		}
		if !gate.Allows(checkCtx, string(q.Action), res) {
			return ErrForbidden
		}
		return nil
	})
}

// DefaultPermissions is the mapping most applications want: reading needs read,
// everything that writes needs write.
//
// ActionProfile is not in it. Reading a profile is reading the process's
// memory, which is a different question from reading a table, and an
// application that wants it says so:
//
//	permissions := admin.DefaultPermissions()
//	permissions[admin.ActionProfile] = auth.PermManageOrg
//
// Nor is ActionExport: reading a table a screen at a time is not taking
// all of it away in a file.
func DefaultPermissions() map[Action]auth.Permission {
	return map[Action]auth.Permission{
		ActionList:   auth.PermRead,
		ActionView:   auth.PermRead,
		ActionCreate: auth.PermWrite,
		ActionUpdate: auth.PermWrite,
		ActionDelete: auth.PermWrite,
	}
}

// allow asks the authorizer and reports whether it said yes.
//
// A question about a record also carries the record as the resource's
// Model type, read here once for every caller so no surface can forget it.
func (p *Panel) allow(ctx Context, q Query) error {
	if p.authorizer == nil {
		return ErrUnauthenticated
	}
	if q.Record != nil && q.Model == nil {
		if r := p.resource(q.Resource); r != nil {
			model, err := r.typed(q.Record)
			if err != nil {
				p.warnUntyped(r, err)
			} else {
				q.Model = model
			}
		}
	}
	return p.authorizer.Allow(ctx, q)
}

// warnUntyped says, once per resource, that its rows cannot be read as its
// model, which a typed policy then refuses: a panel that refuses
// everything for a reason nobody was told is a panel somebody turns off.
func (p *Panel) warnUntyped(r *Resource, err error) {
	if _, seen := p.untypedWarned.LoadOrStore(r.slug(), true); seen {
		return
	}
	const msg = "admin: a row cannot be read as the resource's model, so a typed policy refuses it"
	// The column and the two types, never the cell: it is customer data,
	// and the log is read by more people than the panel is.
	var cell *cellError
	if errors.As(err, &cell) {
		slog.Warn(msg, "resource", cell.Resource, "column", cell.Column, "cell_type", cell.Cell, "field_type", cell.Field)
		return
	}
	slog.Warn(msg, "resource", r.slug(), "error", err)
}

// allowField reports whether one column may be read or written.
//
// Asked per column, per request. An authorizer that does not care about fields
// ignores Query.Field and answers the same as for the record, which is why this
// costs applications that do not need it exactly nothing.
func (p *Panel) allowField(ctx Context, action Action, resource string, field string, record map[string]any) bool {
	return p.allow(ctx, Query{Action: action, Resource: resource, Field: field, Record: record}) == nil
}
