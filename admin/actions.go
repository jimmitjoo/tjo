package admin

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"

	"github.com/jimmitjoo/tjo/database"
	"github.com/jimmitjoo/tjo/i18n"
)

// RunAction is the permission to run the action called name: a RowAction's
// or a BulkAction's. "run:" and the name, which is what the audit trail
// records as the entry's action too.
//
// DefaultPermissions maps none of them, and RoleAuthorizer refuses (and
// logs, once) an action its map does not mention, so there an action added
// to a resource is refused to everyone until somebody writes down who may
// run it:
//
//	permissions := admin.DefaultPermissions()
//	permissions[admin.RunAction("refund")] = auth.PermManageOrg
//
// An AuthorizerFunc answers what it is written to: one that refuses some
// actions and allows the rest grants every RunAction, so refuse those it
// does not name with strings.HasPrefix(string(q.Action), "run:").
func RunAction(name string) Action { return Action("run:" + name) }

// MaxActionName is the longest name an action may have: "run:" and the name
// is the audit trail's action, a VARCHAR(32) on MySQL and MariaDB, and a name
// that does not fit would make every entry of the action fail to be written.
const MaxActionName = 28

// RowAction is something a person does to one record, from its screen: mark
// an order sent, refund it, resend its receipt. With Bulk it is offered on
// the list too, for the selected rows.
//
// Who may run it is RunAction(Name), asked about the record. Whether it
// applies to the record now is When, asked again when the form is posted:
// a button that is not shown is a suggestion to the browser, not a rule.
type RowAction struct {
	// Name is the URL segment and the permission: RunAction(Name). One to
	// MaxActionName of a-z, 0-9 and _, unique among the resource's row and
	// bulk actions, and not "delete".
	Name string

	// Label is the button. Defaults to the name, humanised.
	Label string

	// Confirm asks before the action runs. Question is what is asked; without
	// one, the catalogue's admin.action_confirm on the record's screen and
	// admin.bulk_action_confirm on the list, with the label.
	Confirm  bool
	Question string

	// Danger draws the button as a destructive one: a refund, a cancel.
	Danger bool

	// Bulk offers the action on the list, for the selected rows: each one is
	// authorized first, then each is asked When and run, and the list says
	// how many were done, failed and skipped.
	Bulk bool

	// When reports whether the action applies to record now: a refund to a
	// paid order, not to a pending one. Nil applies to every record. Asked
	// to draw the button and again when the action is posted, where false
	// is a 422 on the record's screen and a skipped row in a bulk. It must
	// not write anything.
	When func(ctx Context, record map[string]any) bool

	// Run does it, to the record with the key id, which the panel has found
	// and authorized and When has allowed.
	//
	// The text of an error is never shown, except a Problem's: an error can
	// carry a query, a provider's answer or another customer's data, and the
	// person running the action is told it failed and nothing else, while
	// the error is logged. Return Problem("This order has already been
	// refunded") for something they can act on.
	Run func(ctx Context, id string, record map[string]any) error
}

// Problem is an error whose text is shown to the person who ran an action.
// Every other error is shown as "it failed" and logged on the server.
//
// The text is shown as written, on the record's screen; it never goes into a
// URL. Write it for the person reading it, and keep customer data and
// provider errors out of it.
func Problem(text string) error { return &problemError{text: text} }

type problemError struct{ text string }

func (e *problemError) Error() string { return e.text }

// problemText is the text of the Problem in err's chain, if there is one.
func problemText(err error) (string, bool) {
	var p *problemError
	if errors.As(err, &p) {
		return p.text, true
	}
	return "", false
}

func (a *RowAction) label() string {
	if a.Label != "" {
		return a.Label
	}
	return humanise(a.Name)
}

// applies asks When, which a nil When answers yes.
func (a *RowAction) applies(ctx Context, record map[string]any) bool {
	return a.When == nil || a.When(ctx, record)
}

func (b *BulkAction) label() string {
	if b.Label != "" {
		return b.Label
	}
	return humanise(b.Name)
}

// rowAction is the row action called name, or nil.
func (r *Resource) rowAction(name string) *RowAction {
	for i := range r.RowActions {
		if r.RowActions[i].Name == name {
			return &r.RowActions[i]
		}
	}
	return nil
}

// bulkAction is the BulkAction called name, or nil.
func (r *Resource) bulkAction(name string) *BulkAction {
	for i := range r.BulkActions {
		if r.BulkActions[i].Name == name {
			return &r.BulkActions[i]
		}
	}
	return nil
}

// bulkLabel is the label of the action the list offers as name for the
// selected rows: a BulkAction, or a row action with Bulk. ok is false for
// any other name, which is how a ?ran= naming something else is ignored.
func (r *Resource) bulkLabel(name string) (label string, ok bool) {
	if b := r.bulkAction(name); b != nil {
		return b.label(), true
	}
	if a := r.rowAction(name); a != nil && a.Bulk {
		return a.label(), true
	}
	return "", false
}

// validActionName reports whether name is one to MaxActionName of a-z, 0-9
// and _: a URL segment that needs no escaping, and an audit action that
// fits its column.
func validActionName(name string) bool {
	if name == "" || len(name) > MaxActionName {
		return false
	}
	for _, c := range name {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

// validateActions reports an action that cannot work: a name that is not
// one, two of one name, "delete" (which the bulk form already means), or no
// Run.
func (r *Resource) validateActions() error {
	seen := map[string]bool{}
	check := func(kind, name string, run bool) error {
		switch {
		case !validActionName(name):
			return fmt.Errorf("admin: the %s %q on %s: a name is 1 to %d of a-z, 0-9 and _, so run:<name> fits the audit trail's action column", kind, name, r.slug(), MaxActionName)
		case name == "delete":
			return fmt.Errorf("admin: the %s %q on %s: delete is the bulk form's own action", kind, name, r.slug())
		case seen[name]:
			return fmt.Errorf("admin: %s has two actions called %q", r.slug(), name)
		case !run:
			return fmt.Errorf("admin: the %s %q on %s has no Run", kind, name, r.slug())
		}
		seen[name] = true
		return nil
	}
	for _, a := range r.RowActions {
		if err := check("row action", a.Name, a.Run != nil); err != nil {
			return err
		}
	}
	for _, b := range r.BulkActions {
		if err := check("bulk action", b.Name, b.Run != nil); err != nil {
			return err
		}
	}
	return nil
}

// actionResult is what the audit trail records of a run: whether it
// worked, and never why it did not. An error's text is the one thing the
// panel refuses to show, so it is not written where the history shows it.
func actionResult(err error) map[string]any {
	if err != nil {
		return map[string]any{"result": "failed"}
	}
	return map[string]any{"result": "ok"}
}

// logActionError records a failed action on the server, which is the only
// place its error goes. A Problem is an answer the person was shown, not a
// fault, so it is not logged as one.
func logActionError(ctx Context, resource *Resource, name, id string, err error) {
	if _, ok := problemText(err); ok {
		return
	}
	slog.ErrorContext(ctx, "admin: an action failed", "resource", resource.slug(), "action", name, "id", id, "error", err)
}

// handleRun runs one row action on one record.
//
// In order: the action must exist, the record too, the person may run it on
// this record, and it applies to the record now. Only then Run. A Problem is
// shown on the record's screen with 422; any other error is shown as "it
// failed", with 422 too, and logged. Success goes back to the record with
// ?ran=<name>, and never with an error in the URL.
func (p *Panel) handleRun(w http.ResponseWriter, r *http.Request) {
	ctx := p.context(r)

	resource := p.resource(r.PathValue("resource"))
	if resource == nil {
		p.deny(w, nil)
		return
	}
	action := resource.rowAction(r.PathValue("action"))
	if action == nil {
		p.deny(w, nil)
		return
	}

	record, id, found := p.load(w, ctx, resource, r.PathValue("id"))
	if !found {
		return
	}

	// The record is loaded first, because a rule about who may refund
	// cannot be judged without the order.
	if err := p.allow(ctx, Query{Action: RunAction(action.Name), Resource: resource.slug(), Record: record}); err != nil {
		p.deny(w, err)
		return
	}

	t := localised{p: i18n.From(ctx)}
	if !action.applies(ctx, record) {
		p.actionProblem(w, r, ctx, resource, id, t.T("admin.action_unavailable", "label", action.label()))
		return
	}

	err := action.Run(ctx, id, record)
	p.record(ctx, RunAction(action.Name), resource, id, actionResult(err))
	if err != nil {
		logActionError(ctx, resource, action.Name, id, err)
		text, ok := problemText(err)
		if !ok {
			text = t.T("admin.action_failed", "label", action.label())
		}
		p.actionProblem(w, r, ctx, resource, id, text)
		return
	}

	query := url.Values{"ran": {action.Name}}
	if _, param := p.returnTo(r); param != "" {
		query.Set("return", param)
	}
	http.Redirect(w, r, p.url("r", resource.slug(), url.PathEscape(id))+"?"+query.Encode(), http.StatusSeeOther)
}

// actionProblem answers an action that did not run, or did not work, with
// 422: on the record's screen for someone who may view the record, and as
// the text alone for someone who may run the action and not see what it
// was run on.
func (p *Panel) actionProblem(w http.ResponseWriter, r *http.Request, ctx Context, resource *Resource, id, text string) {
	record, err := p.find(ctx, resource, id)
	if err != nil || record == nil || p.allow(ctx, Query{Action: ActionView, Resource: resource.slug(), Record: record}) != nil {
		http.Error(w, text, http.StatusUnprocessableEntity)
		return
	}
	p.renderFormWithProblems(w, r, ctx, resource, nil, id, map[string]string{"": text})
}

// handleBulk runs an action over the selected rows: delete, a BulkAction, or
// a row action with Bulk.
//
// Every selected record is authorized before anything runs, and one refusal
// refuses them all: a bulk action that checked once, or ran until it met a
// refusal, would be a way around per-record permissions (tick the box next
// to a row you may not touch). A row action then asks When of each, skips
// those it does not apply to, and runs the rest one by one; a BulkAction
// runs once over all of them. The list is told the counts, as integers,
// and never an error.
func (p *Panel) handleBulk(w http.ResponseWriter, r *http.Request) {
	ctx := p.context(r)

	resource := p.resource(r.PathValue("resource"))
	if resource == nil {
		p.deny(w, nil)
		return
	}
	if err := r.ParseForm(); err != nil {
		p.badForm(w, ctx, err)
		return
	}

	// The body only, as for every other form the panel reads. The form can
	// only offer a page's worth, so more than that is not a person clicking
	// checkboxes, and is refused before anything is looked up.
	name := r.PostForm.Get("action")
	var posted []string
	seen := map[string]bool{}
	for _, id := range r.PostForm["ids"] {
		if seen[id] {
			continue
		}
		seen[id] = true
		posted = append(posted, id)
		if len(posted) > MaxPerPage {
			p.deny(w, nil)
			return
		}
	}

	list := p.url("r", resource.slug())
	if len(posted) == 0 {
		http.Redirect(w, r, list, http.StatusSeeOther)
		return
	}

	var (
		permission Action
		bulk       *BulkAction
		row        *RowAction
	)
	switch {
	case name == "delete":
		// A ReadOnly resource is a report: it may have actions, and it never
		// loses a row.
		if resource.ReadOnly {
			p.deny(w, nil)
			return
		}
		permission = ActionDelete
	case resource.bulkAction(name) != nil:
		bulk = resource.bulkAction(name)
		permission = RunAction(name)
	case resource.rowAction(name) != nil && resource.rowAction(name).Bulk:
		row = resource.rowAction(name)
		permission = RunAction(name)
	default:
		p.deny(w, nil)
		return
	}

	// From here on each record is its key as the database holds it, once
	// however it was spelt: "2" and "02" are one record, run once.
	var (
		ids     = make([]string, 0, len(posted))
		records = make([]map[string]any, 0, len(posted))
		keys    = map[string]bool{}
	)
	for _, id := range posted {
		existing, key, found := p.load(w, ctx, resource, id)
		if !found {
			return
		}
		if keys[key] {
			continue
		}
		keys[key] = true
		if err := p.allow(ctx, Query{Action: permission, Resource: resource.slug(), Record: existing}); err != nil {
			p.deny(w, err)
			return
		}
		ids = append(ids, key)
		records = append(records, existing)
	}

	var ok, failed, skipped int
	switch {
	case bulk != nil:
		err := bulk.Run(ctx, ids)
		if err != nil {
			logActionError(ctx, resource, name, "", err)
			failed = len(ids)
		} else {
			ok = len(ids)
		}
		for _, id := range ids {
			p.record(ctx, permission, resource, id, actionResult(err))
		}

	case row != nil:
		for i, id := range ids {
			if !row.applies(ctx, records[i]) {
				skipped++
				continue
			}
			err := row.Run(ctx, id, records[i])
			p.record(ctx, permission, resource, id, actionResult(err))
			if err != nil {
				logActionError(ctx, resource, name, id, err)
				failed++
				continue
			}
			ok++
		}

	default:
		values := make([]any, 0, len(ids))
		for _, id := range ids {
			values = append(values, id)
		}
		if _, err := database.NewQueryBuilder(p.db).WithDialect(p.dialect).
			Table(resource.Table).WhereIn(resource.key(), values).Delete(ctx); err != nil {
			p.fail(w, err)
			return
		}
		for _, id := range ids {
			p.record(ctx, ActionDelete, resource, id, map[string]any{"bulk": true})
		}
		http.Redirect(w, r, list, http.StatusSeeOther)
		return
	}

	query := url.Values{
		"ran":     {name},
		"ok":      {strconv.Itoa(ok)},
		"failed":  {strconv.Itoa(failed)},
		"skipped": {strconv.Itoa(skipped)},
	}
	http.Redirect(w, r, list+"?"+query.Encode(), http.StatusSeeOther)
}

// ranNotice is what the record's screen says after ?ran=<name>: the row
// action's label and "done", or nothing for a name that is not one of the
// resource's row actions, or one that may says this person may not run on
// this record. The URL is a link anybody can send, so it never carries text
// of its own, and it tells nobody that an action they may not run was done
// (#302).
func ranNotice(t localised, resource *Resource, q url.Values, may func(name string) bool) string {
	name := q.Get("ran")
	if name == "" {
		return ""
	}
	action := resource.rowAction(name)
	if action == nil || !may(action.Name) {
		return ""
	}
	return t.T("admin.action_ran", "label", action.label())
}

// bulkNotice is what the list says after a bulk action: its label and the
// three counts, which must be integers between 0 and MaxPerPage. Anything
// else in the URL, or a name the list does not offer this person (offered
// says), says nothing.
func bulkNotice(t localised, resource *Resource, q url.Values, offered func(name string) bool) (text string, failed bool) {
	name := q.Get("ran")
	label, ok := resource.bulkLabel(name)
	if !ok || !offered(name) {
		return "", false
	}
	counts := map[string]int{}
	for _, key := range []string{"ok", "failed", "skipped"} {
		n, err := strconv.Atoi(q.Get(key))
		if err != nil || n < 0 || n > MaxPerPage {
			return "", false
		}
		counts[key] = n
	}
	return t.T("admin.bulk_ran", "label", label,
		"ok", counts["ok"], "failed", counts["failed"], "skipped", counts["skipped"]), counts["failed"] > 0
}

// bulkChoices are the actions the list's bulk bar may offer, before asking
// who may run them: the BulkActions, then the row actions with Bulk.
func (r *Resource) bulkChoices() []actionButton {
	var out []actionButton
	for _, b := range r.BulkActions {
		out = append(out, actionButton{Name: b.Name, Label: b.label(), Confirm: b.Confirm, Question: b.Question})
	}
	for _, a := range r.RowActions {
		if a.Bulk {
			out = append(out, actionButton{Name: a.Name, Label: a.label(), Confirm: a.Confirm, Question: a.Question, Danger: a.Danger})
		}
	}
	return out
}
