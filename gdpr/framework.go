package gdpr

import (
	"context"
	"fmt"
)

// The sources for what the framework itself stores about a person. Each
// takes the framework's value through the few methods it needs, so that
// this package does not import, and link into every application, the
// packages it answers for.

// Notifier is what Notifications needs: *notify.Notifier.
type Notifier[N any] interface {
	All(ctx context.Context, recipientID string) ([]N, error)
	Forget(ctx context.Context, recipientID string) error
}

// Notifications is the source for the notifications stored for the subject
// as the recipient (notify's database channel): exported read or not, and
// deleted.
func Notifications[N any](n Notifier[N]) Source {
	return notifications[N]{n}
}

type notifications[N any] struct{ n Notifier[N] }

func (notifications[N]) Name() string { return "notifications" }

func (s notifications[N]) Export(ctx context.Context, sub Subject) (any, error) {
	all, err := s.n.All(ctx, sub.ID)
	if all == nil {
		all = []N{}
	}
	return all, err
}

func (s notifications[N]) Erase(ctx context.Context, sub Subject) error {
	return s.n.Forget(ctx, sub.ID)
}

// AuditTrail is what Activity needs: *activity.Log, and *admin.Audit,
// which keeps the panel's entries in the same log.
type AuditTrail[E any] interface {
	ByActor(ctx context.Context, actor string) ([]E, error)
	About(ctx context.Context, resource, recordID string) ([]E, error)
	ReplaceActor(ctx context.Context, actor, with string) error
	Redact(ctx context.Context, resource, recordID string) error
}

// Activity is the source for the activity log (*activity.Log), which holds
// the admin panel's audit trail too. It exports the entries the subject
// made, and the entries about the subject's own record in each of
// subjects: the activity subjects and admin resources whose ID is the
// subject's ID, such as "user" and "users". An entry is the subject's if
// its actor is the subject's ID or, when Jobs.Resolve gives one, the
// subject's email: the panel's actor is whatever its Actor returned.
//
// The erasure keeps the entries, because the record of what was done is
// kept for accountability (a legitimate interest): the subject's entries
// keep what they did under the request's Pseudonym, and the entries about
// their record keep what was done and when, without the changed values,
// which described them. An application that must delete the entries
// instead registers a Table with Delete.
func Activity[E any](log AuditTrail[E], subjects ...string) Source {
	return trailSource[E]{name: "activity", trail: log, resources: subjects}
}

// trailSource is a log of who did what, to what.
type trailSource[E any] struct {
	name      string
	trail     AuditTrail[E]
	resources []string
}

func (s trailSource[E]) Name() string { return s.name }

type auditExport[E any] struct {
	By    []E            `json:"by_you"`
	About map[string][]E `json:"about_you"`
}

// actors are the actor values that stand for the subject.
func actors(sub Subject) []string {
	if sub.Email != "" && sub.Email != sub.ID {
		return []string{sub.ID, sub.Email}
	}
	return []string{sub.ID}
}

func (s trailSource[E]) Export(ctx context.Context, sub Subject) (any, error) {
	ctx = subjectContext(ctx)
	out := auditExport[E]{By: []E{}, About: map[string][]E{}}
	for _, a := range actors(sub) {
		by, err := s.trail.ByActor(ctx, a)
		if err != nil {
			return nil, err
		}
		out.By = append(out.By, by...)
	}
	for _, r := range s.resources {
		about, err := s.trail.About(ctx, r, sub.ID)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r, err)
		}
		if about == nil {
			about = []E{}
		}
		out.About[r] = about
	}
	return out, nil
}

func (s trailSource[E]) Erase(ctx context.Context, sub Subject) error {
	ctx = subjectContext(ctx)
	for _, r := range s.resources {
		if err := s.trail.Redact(ctx, r, sub.ID); err != nil {
			return fmt.Errorf("%s: %w", r, err)
		}
	}
	for _, a := range actors(sub) {
		if err := s.trail.ReplaceActor(ctx, a, Pseudonym(ctx)); err != nil {
			return err
		}
	}
	return nil
}

type requestKey struct{}

// withRequest is the context an erasure job runs its sources in.
func withRequest(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestKey{}, id)
}

// Pseudonym is what a source that keeps a record about the subject puts in
// place of the subject: "erased:<request id>" in an erasure job, the same
// on every retry, so only the request row can tell whom it stood for; and
// "erased" when Registry.Erase is called outside a request.
func Pseudonym(ctx context.Context) string {
	if id, _ := ctx.Value(requestKey{}).(string); id != "" {
		return "erased:" + id
	}
	return "erased"
}
