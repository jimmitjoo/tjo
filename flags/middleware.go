package flags

import (
	"context"
	"net/http"
	"sync"

	"github.com/jimmitjoo/tjo/authz"
)

// request is one request's view of the flags: its subject, and every rule,
// read once on the first question.
type request struct {
	set  *Set
	who  Subject
	ctx  context.Context
	once sync.Once
	// rules is nil when they could not be read: every flag is its default.
	rules map[string]Rule
}

func (q *request) enabled(name string) bool {
	f, ok := q.set.flag(name)
	if !ok {
		return false
	}
	q.once.Do(func() {
		rules, err := q.set.rules(q.ctx, "")
		if err != nil {
			q.set.unreadable(err)
			return
		}
		q.rules = rules
	})
	return answer(f, q.rules, q.who)
}

type requestKey struct{}

// Middleware puts the request's subject, from subject, in its context, for
// flags.Enabled. The rules are read once per request, on its first
// flags.Enabled, and never kept between requests: a rule changed in the
// admin panel is seen by every instance on its next request.
//
// A nil subject makes every request anonymous.
func (s *Set) Middleware(subject func(*http.Request) Subject) func(http.Handler) http.Handler {
	if subject == nil {
		subject = func(*http.Request) Subject { return Subject{} }
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := &request{set: s, who: subject(r), ctx: r.Context()}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestKey{}, q)))
		})
	}
}

// Enabled reports whether flag name is on for the request ctx belongs to,
// under Middleware. Outside it, every flag is off.
func Enabled(ctx context.Context, name string) bool {
	q, ok := ctx.Value(requestKey{}).(*request)
	return ok && q.enabled(name)
}

// TemplateFunc is the flag function for render.RequestFuncs, bound to the
// request being rendered: {{if flag "new-checkout"}} answers as
// flags.Enabled does in the request's handler.
//
//	app.HTTP.Render.RequestFuncs = map[string]func(*http.Request) any{"flag": flags.TemplateFunc}
func TemplateFunc(r *http.Request) any {
	ctx := r.Context()
	return func(name string) bool { return Enabled(ctx, name) }
}

// ActorSubject is the request's authz actor: its ID as the user, and its
// organization as the tenant. A request with no actor is an anonymous
// subject.
func ActorSubject(r *http.Request) Subject {
	actor, _ := authz.ActorFrom(r.Context())
	return Subject{User: actor.ID, Tenant: actor.OrganizationID}
}
