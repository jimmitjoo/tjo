// Package authz provides explicit, fail-closed authorization gates and
// per-resource policies for handlers, APIs, templates and the admin panel.
//
// It imports only the Go standard library so any package in an application
// (including auth, render, admin and HTTP handlers) can share one Gate without
// circular imports or dependency bloat.
package authz

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
)

var (
	// ErrUnauthenticated is returned when a check denies an unauthenticated
	// request (zero Actor in context).
	ErrUnauthenticated = errors.New("authz: unauthenticated")

	// ErrDenied is returned when an authenticated Actor is not permitted to
	// perform the requested ability.
	ErrDenied = errors.New("authz: access denied")
)

// Actor identifies who is acting in a request alongside optional organization,
// role, scopes (such as API token scopes or organization permissions) and
// application-defined attributes. A zero Actor represents a guest.
type Actor struct {
	ID             string
	OrganizationID string
	Role           string
	Scopes         []string
	Attributes     map[string]any
	Raw            any
}

// IsAuthenticated reports whether the actor carries a non-empty identity.
func (a Actor) IsAuthenticated() bool {
	return a.ID != ""
}

// HasRole reports whether the actor's role matches any of roles.
func (a Actor) HasRole(roles ...string) bool {
	if a.Role == "" {
		return false
	}
	return slices.Contains(roles, a.Role)
}

// HasScope reports whether the actor holds scope (or the wildcard "*").
func (a Actor) HasScope(scope string) bool {
	if scope == "" {
		return false
	}
	for _, s := range a.Scopes {
		if s == scope || s == "*" {
			return true
		}
	}
	return false
}

// Resource identifies a named resource when checking collection-level abilities
// (such as "list" or "create" before a struct exists) or when bridging from
// generic callers such as the admin panel.
//
// Field names one column when the question is about it (the admin panel's
// field permissions); a policy reads it with FieldFrom. Record is the record
// the question is about, as the policy's own type: the admin panel fills it
// with a value of its resource's Model, read from the row. Nil means no
// record (a list, a create, a column for any record). Row is the same record
// as the panel read it, column by column, for a policy that is not typed.
type Resource struct {
	Name   string
	Field  string
	Record any
	Row    map[string]any
}

// Rule decides whether actor may perform a named gate ability on subject.
// Rules may receive a zero Actor for unauthenticated guests.
type Rule func(ctx context.Context, actor Actor, subject any) bool

// BeforeHook runs before any gate or policy for an authenticated actor. Return
// (true, true) to allow immediately, (false, true) to deny immediately, or
// (false, false) to fall through to normal gate and policy evaluation.
type BeforeHook func(ctx context.Context, actor Actor, ability string, subject any) (allow, decided bool)

type policyHandler func(ctx context.Context, actor Actor, ability string, subject any) bool

// Gate holds named gates, per-model policies and Before hooks.
// Evaluation fails closed: unregistered abilities deny (ErrUnauthenticated for
// guests, ErrDenied for signed-in actors).
//
// Register rules at startup; once configured, Gate is safe for concurrent use.
type Gate struct {
	// OnDeny, when set, handles HTTP denials from Require middleware instead of
	// the default response.
	OnDeny func(w http.ResponseWriter, r *http.Request, err error)

	// LoginURL, when set, redirects unauthenticated browser requests denied by
	// Require middleware (303 See Other). When empty, browser denials return
	// 403 Forbidden. API/JSON requests always receive 401 on
	// ErrUnauthenticated and 403 on ErrDenied unless OnDeny overrides it.
	LoginURL string

	mu            sync.RWMutex
	before        []BeforeHook
	gates         map[string]Rule
	typePolicies  map[reflect.Type]policyHandler
	namedPolicies map[string]policyHandler
}

// New returns an empty fail-closed Gate.
func New() *Gate {
	return &Gate{
		gates:         make(map[string]Rule),
		typePolicies:  make(map[reflect.Type]policyHandler),
		namedPolicies: make(map[string]policyHandler),
	}
}

// Before registers a hook that runs before normal evaluation for authenticated
// actors (for example a super-admin override). Panics if hook is nil.
func (g *Gate) Before(hook BeforeHook) {
	if g == nil {
		panic("authz: Before gate must not be nil")
	}
	if hook == nil {
		panic("authz: Before hook must not be nil")
	}
	g.mu.Lock()
	g.before = append(g.before, hook)
	g.mu.Unlock()
}

// Define registers a named gate ability (for example "view-reports" or
// "access-billing"). Panics if ability is empty or rule is nil.
func (g *Gate) Define(ability string, rule Rule) {
	if g == nil {
		panic("authz: Define gate must not be nil")
	}
	if ability == "" {
		panic("authz: Define ability must not be empty")
	}
	if rule == nil {
		panic("authz: Define rule must not be nil")
	}
	g.mu.Lock()
	g.gates[ability] = rule
	g.mu.Unlock()
}

// PolicyFor registers one typed policy for subjects of Go type T (matching
// both T and non-nil *T). When name is non-empty, Resource{Name: name} checks
// (such as collection-level checks and admin panel queries) also route to this
// policy, with Resource.Field available via FieldFrom(ctx):
//
//   - a T is passed the Resource itself;
//   - a Resource whose Record is a T (or *T) is passed the Record;
//   - a Resource with no Record is passed the zero T: the collection-level
//     question. Register the policy for *T to be told this apart from a
//     record, since the zero *T is nil;
//   - a Resource whose Record is not a T, for a T of map[string]any, is
//     passed its Row: a policy written for the row as the admin panel reads
//     it keeps working;
//   - a Resource whose Record is anything else is refused without calling
//     fn. This used to pass the zero T, and a rule such as "not if it is
//     published" then judged an empty record and allowed it.
//
// For T a pointer type, a record passed by value is passed as a pointer to
// a copy. Prefer *T for a policy that has rules for single records: the
// admin panel passes *Model, and only a pointer tells the collection-level
// question (nil) from a record whose fields are zero. A policy for a value
// T is given the zero T on a list, so a rule such as "not if it is
// published" allows the column on every row of the list.
//
// Panics if gate or fn is nil.
func PolicyFor[T any](gate *Gate, name string, fn func(ctx context.Context, actor Actor, ability string, subject T) bool) {
	if gate == nil {
		panic("authz: PolicyFor gate must not be nil")
	}
	if fn == nil {
		panic("authz: PolicyFor rule must not be nil")
	}

	targetType := baseType(reflect.TypeOf((*T)(nil)).Elem())
	typeHandler := func(ctx context.Context, actor Actor, ability string, subject any) bool {
		val, ok := unwrapTyped[T](subject)
		if !ok {
			return false
		}
		return fn(ctx, actor, ability, val)
	}

	gate.mu.Lock()
	gate.typePolicies[targetType] = typeHandler
	if name != "" {
		gate.namedPolicies[name] = func(ctx context.Context, actor Actor, ability string, subject any) bool {
			if res, ok := asResource(subject); ok {
				if res.Field != "" {
					ctx = withField(ctx, res.Field)
				}
				if val, ok := unwrapTyped[T](res); ok {
					return fn(ctx, actor, ability, val)
				}
				if res.Record != nil {
					if val, ok := unwrapTyped[T](res.Record); ok {
						return fn(ctx, actor, ability, val)
					}
					// A policy written for the row as a map (what the
					// admin panel passed before it passed its model) is
					// given the row.
					if res.Row != nil {
						if val, ok := unwrapTyped[T](res.Row); ok {
							return fn(ctx, actor, ability, val)
						}
					}
					// A record this policy cannot read is not a record
					// without fields: judging the zero T would let every
					// rule that refuses some records allow this one.
					return false
				}
				var zero T
				return fn(ctx, actor, ability, zero)
			}
			return typeHandler(ctx, actor, ability, subject)
		}
	}
	gate.mu.Unlock()
}

// Allows reports whether the actor in ctx may perform ability on subject.
// Suitable for UI visibility checks (such as templates); it does not log
// denials. Use Authorize for enforcement.
func (g *Gate) Allows(ctx context.Context, ability string, subject any) bool {
	if g == nil {
		return false
	}
	return g.evaluate(ctx, ability, subject) == nil
}

// Authorize enforces ability on subject for the actor in ctx, returning nil on
// allow, ErrUnauthenticated when a guest is denied, or ErrDenied when an
// authenticated actor is denied. Every denial is logged via slog.Warn.
func (g *Gate) Authorize(ctx context.Context, ability string, subject any) error {
	if g == nil {
		slog.Warn("authz: access denied", "ability", ability, "reason", "no gate configured")
		return ErrDenied
	}
	err := g.evaluate(ctx, ability, subject)
	if err != nil {
		actor, _ := ActorFrom(ctx)
		reason := "denied"
		if errors.Is(err, ErrUnauthenticated) {
			reason = "unauthenticated"
		}
		slog.Warn("authz: access denied",
			"ability", ability,
			"actor", actor.ID,
			"org", actor.OrganizationID,
			"role", actor.Role,
			"reason", reason,
		)
	}
	return err
}

func (g *Gate) evaluate(ctx context.Context, ability string, subject any) error {
	actor, _ := ActorFrom(ctx)
	denyErr := ErrDenied
	if !actor.IsAuthenticated() {
		denyErr = ErrUnauthenticated
	}

	if actor.IsAuthenticated() {
		g.mu.RLock()
		before := slices.Clone(g.before)
		g.mu.RUnlock()

		for _, hook := range before {
			if allow, decided := hook(ctx, actor, ability, subject); decided {
				if allow {
					return nil
				}
				return ErrDenied
			}
		}
	}

	var (
		policy    policyHandler
		hasPolicy bool
		rule      Rule
		hasGate   bool
	)

	g.mu.RLock()
	if res, isRes := asResource(subject); isRes && res.Name != "" {
		policy, hasPolicy = g.namedPolicies[res.Name]
	} else if subject != nil {
		policy, hasPolicy = g.typePolicies[baseType(reflect.TypeOf(subject))]
	}
	if !hasPolicy {
		rule, hasGate = g.gates[ability]
	}
	g.mu.RUnlock()

	switch {
	case hasPolicy:
		if policy(ctx, actor, ability, subject) {
			return nil
		}
		return denyErr
	case hasGate:
		if rule(ctx, actor, subject) {
			return nil
		}
		return denyErr
	default:
		return denyErr
	}
}

// Attach stores g in each request's context so handlers (via authz.Allows) and
// templates (via {{ if can ... }}) can evaluate rules without global state.
func (g *Gate) Attach(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(WithGate(r.Context(), g)))
	})
}

// Require returns net/http middleware that enforces ability against an optional
// subject resolved from the request (pass nil when no subject is needed).
// Denials are logged and answered via OnDeny, 401/403 JSON for API clients,
// redirect to LoginURL for unauthenticated browser requests, or 403 Forbidden.
func (g *Gate) Require(ability string, subjectFn func(*http.Request) (any, error)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := WithGate(r.Context(), g)
			r = r.WithContext(ctx)

			var subject any
			if subjectFn != nil {
				var err error
				subject, err = subjectFn(r)
				if err != nil {
					if errors.Is(err, ErrDenied) || errors.Is(err, ErrUnauthenticated) {
						g.deny(w, r, err)
						return
					}
					slog.Error("authz: could not load subject", "ability", ability, "error", err)
					http.Error(w, "internal server error", http.StatusInternalServerError)
					return
				}
			}

			if err := g.Authorize(ctx, ability, subject); err != nil {
				g.deny(w, r, err)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

func (g *Gate) deny(w http.ResponseWriter, r *http.Request, err error) {
	if g != nil && g.OnDeny != nil {
		g.OnDeny(w, r, err)
		return
	}
	if errors.Is(err, ErrUnauthenticated) {
		if wantsJSON(r) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthenticated","code":"UNAUTHENTICATED"}`))
			return
		}
		if g != nil && g.LoginURL != "" {
			http.Redirect(w, r, g.LoginURL, http.StatusSeeOther)
			return
		}
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if wantsJSON(r) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"forbidden","code":"FORBIDDEN"}`))
		return
	}
	http.Error(w, "forbidden", http.StatusForbidden)
}

func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json") ||
		r.Header.Get("X-Requested-With") == "XMLHttpRequest"
}

type actorContextKey struct{}
type gateContextKey struct{}
type fieldContextKey struct{}

// WithActor attaches actor to ctx.
func WithActor(ctx context.Context, actor Actor) context.Context {
	return context.WithValue(ctx, actorContextKey{}, actor)
}

// ActorFrom returns the actor attached to ctx, if any.
func ActorFrom(ctx context.Context) (Actor, bool) {
	if ctx == nil {
		return Actor{}, false
	}
	a, ok := ctx.Value(actorContextKey{}).(Actor)
	return a, ok
}

// WithGate attaches gate to ctx.
func WithGate(ctx context.Context, gate *Gate) context.Context {
	return context.WithValue(ctx, gateContextKey{}, gate)
}

// GateFrom returns the Gate attached to ctx, if any.
func GateFrom(ctx context.Context) (*Gate, bool) {
	if ctx == nil {
		return nil, false
	}
	g, ok := ctx.Value(gateContextKey{}).(*Gate)
	return g, ok && g != nil
}

func withField(ctx context.Context, field string) context.Context {
	return context.WithValue(ctx, fieldContextKey{}, field)
}

// FieldFrom returns the field name when a policy check originated from a
// per-field Resource query (such as the admin panel checking column access).
func FieldFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	f, _ := ctx.Value(fieldContextKey{}).(string)
	return f
}

// Allows evaluates ability on subject using the Gate attached to ctx. Returns
// false when no Gate is present (fail closed).
func Allows(ctx context.Context, ability string, subject any) bool {
	gate, ok := GateFrom(ctx)
	if !ok {
		return false
	}
	return gate.Allows(ctx, ability, subject)
}

// Authorize enforces ability on subject using the Gate attached to ctx.
// Returns ErrDenied when no Gate is present (fail closed).
func Authorize(ctx context.Context, ability string, subject any) error {
	gate, ok := GateFrom(ctx)
	if !ok {
		slog.Warn("authz: access denied", "ability", ability, "reason", "no gate in context")
		return ErrDenied
	}
	return gate.Authorize(ctx, ability, subject)
}

func baseType(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

func unwrapTyped[T any](subject any) (T, bool) {
	var zero T
	if subject == nil {
		return zero, false
	}
	if v, ok := subject.(T); ok {
		return v, true
	}
	if p, ok := subject.(*T); ok && p != nil {
		return *p, true
	}
	// A policy for *T given a T: a pointer to a copy, so T and *T are one
	// policy either way round.
	if t := reflect.TypeFor[T](); t.Kind() == reflect.Pointer {
		if v := reflect.ValueOf(subject); v.Type() == t.Elem() {
			p := reflect.New(t.Elem())
			p.Elem().Set(v)
			return p.Interface().(T), true
		}
	}
	return zero, false
}

func asResource(subject any) (Resource, bool) {
	if r, ok := subject.(Resource); ok {
		return r, true
	}
	if p, ok := subject.(*Resource); ok && p != nil {
		return *p, true
	}
	return Resource{}, false
}
