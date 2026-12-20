package admin

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/database"
	"github.com/jimmitjoo/tjo/i18n"
)

// handleDashboard lists the resources this visitor may see, under the
// metric cards they may see.
//
// Filtered by the authorizer rather than listing everything and refusing on
// click: a nav entry for a resource somebody cannot open is a disclosure of
// what exists, and an annoyance.
func (p *Panel) handleDashboard(w http.ResponseWriter, r *http.Request) {
	ctx := p.context(r)

	nav := p.navFor(ctx)
	cards := p.visibleMetrics(ctx)
	if len(nav.Resources) == 0 && len(nav.Pages) == 0 && len(cards) == 0 {
		p.deny(w, p.allow(ctx, Query{Action: ActionList, Resource: ""}))
		return
	}

	p.fillMetrics(ctx, cards)
	p.render(w, r, dashboardPage{localised: nav.localised, Nav: nav, Metrics: cards})
}

func (p *Panel) handleList(w http.ResponseWriter, r *http.Request) {
	ctx := p.context(r)

	resource := p.resource(r.PathValue("resource"))
	if resource == nil {
		p.deny(w, nil)
		return
	}
	if err := p.allow(ctx, Query{Action: ActionList, Resource: resource.slug()}); err != nil {
		p.deny(w, err)
		return
	}

	// One answer to which columns this person may read, for the cells, the
	// sort, the filters and the search alike.
	cols := p.columnsFor(ctx, resource, "", nil)
	params := p.listParams(ctx, resource, r.URL.Query(), cols)

	rows, total, err := p.list(ctx, resource, params, cols)
	if err != nil {
		// A filter value the column cannot hold (3000000000 for an INT on
		// PostgreSQL) gets here too: a plain 500, the database's words in
		// the log.
		p.serverError(w, ctx, resource, err)
		return
	}

	// Per-record authorization, applied to the page that was fetched. Filtering
	// after the query is the honest version: the alternative is asking the
	// authorizer to express itself as SQL, which most cannot, and a count that
	// includes rows the viewer may not see is a smaller lie than a screen that
	// shows them.
	visible := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if p.allow(ctx, Query{Action: ActionView, Resource: resource.slug(), Record: row}) == nil {
			visible = append(visible, row)
		}
	}

	fields := cols.fields(resource.ListFields())

	// A belongs-to column holds an id, and an id in a table is the same puzzle
	// it is in a dropdown. The related labels are loaded once per page rather
	// than once per row, which is the difference between two queries and
	// twenty-six, and for the keys on the page, however many rows the
	// related table has. They are the related resource's data, so they are
	// the labels its permissions let this person see; any other row shows
	// its key.
	labels := map[string]map[string]string{}
	for _, f := range fields {
		if f.Relation == nil {
			continue
		}
		keys := make([]any, 0, len(visible))
		for _, row := range visible {
			keys = append(keys, row[f.Name])
		}
		lookup, err := p.labels(ctx, f.Relation, keys)
		if err != nil {
			continue
		}
		labels[f.Name] = lookup
	}

	navigation := p.navFor(ctx)
	page := listPage{
		localised: navigation.localised,
		Nav:       navigation,
		Resource:  resource,
		Fields:    fields,
		Search:    cols.search(resource),
		Rows:      make([]listRow, 0, len(visible)),
		Params:    params,
		Total:     total,
		Pages:     pageCount(total, params.PerPage),
		CanWrite:  !resource.ReadOnly && p.allow(ctx, Query{Action: ActionCreate, Resource: resource.slug()}) == nil,
		CanExport: p.allow(ctx, Query{Action: ActionExport, Resource: resource.slug()}) == nil,
		BaseURL:   p.url("r", resource.slug()),
		NewURL:    p.url("new", resource.slug()),
		BulkURL:   p.url("bulk", resource.slug()),
	}
	page.filterScreen(p, ctx, resource, cols)

	// What the bulk bar offers: delete, and each bulk action, where this
	// person may do it to at least one row on the page. A row has a
	// checkbox when something there may be done to it.
	bulk := resource.bulkChoices()
	offered := make([]bool, len(bulk))
	for _, row := range visible {
		cells := make([]string, 0, len(fields))
		for _, f := range fields {
			value := formatted(f, row[f.Name])
			if label, found := labels[f.Name][display(row[f.Name])]; found {
				value = label
			}
			cells = append(cells, value)
		}
		item := listRow{
			ID:        display(row[resource.key()]),
			Cells:     cells,
			CanUpdate: !resource.ReadOnly && p.allow(ctx, Query{Action: ActionUpdate, Resource: resource.slug(), Record: row}) == nil,
			CanDelete: !resource.ReadOnly && p.allow(ctx, Query{Action: ActionDelete, Resource: resource.slug(), Record: row}) == nil,
		}
		item.Selectable = item.CanDelete
		page.CanDelete = page.CanDelete || item.CanDelete
		for i, choice := range bulk {
			if p.allow(ctx, Query{Action: RunAction(choice.Name), Resource: resource.slug(), Record: row}) == nil {
				offered[i] = true
				item.Selectable = true
			}
		}
		page.Selectable = page.Selectable || item.Selectable
		page.Rows = append(page.Rows, item)
	}
	for i, choice := range bulk {
		if !offered[i] {
			continue
		}
		switch {
		case !choice.Confirm:
			choice.Question = ""
		case choice.Question == "":
			choice.Question = page.T("admin.bulk_action_confirm", "label", choice.Label)
		}
		page.Bulk = append(page.Bulk, choice)
	}
	page.Notice, page.NoticeFailed = bulkNotice(page.localised, resource, r.URL.Query(), func(name string) bool {
		return slices.ContainsFunc(page.Bulk, func(choice actionButton) bool { return choice.Name == name })
	})

	p.render(w, r, page)
}

// handleForm renders the create or edit screen.
func (p *Panel) handleForm(w http.ResponseWriter, r *http.Request) {
	ctx := p.context(r)

	resource := p.resource(r.PathValue("resource"))
	if resource == nil {
		p.deny(w, nil)
		return
	}

	id := r.PathValue("id")
	creating := id == ""

	var (
		record map[string]any
		err    error
	)

	switch {
	case creating:
		if !p.mayCreate(w, ctx, resource) {
			return
		}
	case id == "new":
		// Where the create form used to be. A record keyed "new" that the
		// person may view is shown; otherwise this is the create form's
		// URL, answered as /new/{resource} is, so that it tells no one who
		// may not create anything, not even whether such a record exists
		// (#305).
		var failed bool
		record, id, failed = p.keyedNew(w, ctx, resource)
		if failed {
			return
		}
		if record == nil {
			if !p.mayCreate(w, ctx, resource) {
				return
			}
			to := p.url("new", resource.slug())
			if r.URL.RawQuery != "" {
				to += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, to, http.StatusSeeOther)
			return
		}
	default:
		var found bool
		record, id, found = p.load(w, ctx, resource, id)
		if !found {
			return
		}
		if err := p.allow(ctx, Query{Action: ActionView, Resource: resource.slug(), Record: record}); err != nil {
			p.deny(w, err)
			return
		}
	}

	// A new record's form may start from its URL: the foreign key of the
	// has-many Add button that opened it.
	var values map[string]any
	if creating {
		values = p.prefill(ctx, resource, r.URL.Query())
	}

	page, err := p.formPage(ctx, resource, record, id, values, nil)
	if err != nil {
		p.fail(w, err)
		return
	}
	page.withReturn(p.returnTo(r))
	if !creating {
		page.Notice = ranNotice(page.localised, resource, r.URL.Query(), func(name string) bool {
			return p.allow(ctx, Query{Action: RunAction(name), Resource: resource.slug(), Record: record}) == nil
		})
	}

	p.render(w, r, page)
}

// afterSave sends the browser on from a saved form: to the record its
// return parameter names, or to the list.
func (p *Panel) afterSave(w http.ResponseWriter, r *http.Request, resource *Resource) {
	target, _ := p.returnTo(r)
	if target == "" {
		target = p.url("r", resource.slug())
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// saveFailed answers an insert or update the database refused. Its error
// names tables, columns and constraints, so it is logged, and the form is
// shown again with what was typed and a sentence that says it was not saved
// (#300).
func (p *Panel) saveFailed(w http.ResponseWriter, r *http.Request, ctx Context, resource *Resource, values map[string]any, id string, err error) {
	slog.ErrorContext(ctx, "admin: a record was not saved", "resource", resource.slug(), "id", id, "error", err)
	t := localised{p: i18n.From(ctx)}
	p.renderFormWithProblems(w, r, ctx, resource, values, id, map[string]string{"": t.T("admin.save_failed")})
}

func (p *Panel) handleCreate(w http.ResponseWriter, r *http.Request) {
	ctx := p.context(r)

	resource := p.resource(r.PathValue("resource"))
	if resource == nil {
		p.deny(w, nil)
		return
	}
	if resource.ReadOnly {
		p.deny(w, nil)
		return
	}
	if err := p.allow(ctx, Query{Action: ActionCreate, Resource: resource.slug()}); err != nil {
		p.deny(w, err)
		return
	}

	values, problems, err := p.readForm(ctx, r, resource, nil)
	if errors.Is(err, errFieldRefused) {
		p.deny(w, ErrForbidden)
		return
	}
	if errors.As(err, new(*formError)) {
		p.badForm(w, ctx, err)
		return
	}
	if err != nil {
		p.fail(w, err)
		return
	}

	if len(problems) > 0 {
		p.renderFormWithProblems(w, r, ctx, resource, values, "", problems)
		return
	}

	id, err := p.insert(ctx, resource, values)
	if err != nil {
		p.saveFailed(w, r, ctx, resource, values, "", err)
		return
	}

	p.record(ctx, ActionCreate, resource, id, diff(nil, values, resource.Fields()), values)

	p.afterSave(w, r, resource)
}

func (p *Panel) handleUpdate(w http.ResponseWriter, r *http.Request) {
	ctx := p.context(r)

	resource := p.resource(r.PathValue("resource"))
	if resource == nil {
		p.deny(w, nil)
		return
	}

	existing, id, found := p.load(w, ctx, resource, r.PathValue("id"))
	if !found {
		return
	}
	if resource.ReadOnly {
		p.deny(w, nil)
		return
	}

	// The record is loaded before the check, because a per-record rule cannot
	// be evaluated without the record. This is the difference between hiding
	// the button and enforcing the permission.
	if err := p.allow(ctx, Query{Action: ActionUpdate, Resource: resource.slug(), Record: existing}); err != nil {
		p.deny(w, err)
		return
	}

	values, problems, err := p.readForm(ctx, r, resource, existing)
	if errors.Is(err, errFieldRefused) {
		p.deny(w, ErrForbidden)
		return
	}
	if errors.As(err, new(*formError)) {
		p.badForm(w, ctx, err)
		return
	}
	if err != nil {
		p.fail(w, err)
		return
	}
	if staleBulkForm(r, resource) {
		// The bulk form moved to /bulk/{resource}; a page from before
		// posts it here, to the record keyed "bulk", and saving that
		// would blank every field it has.
		p.badForm(w, ctx, errors.New("a bulk form posted to a record's form"))
		return
	}

	if len(problems) > 0 {
		p.renderFormWithProblems(w, r, ctx, resource, values, id, problems)
		return
	}

	if len(values) > 0 {
		_, err = p.builder().
			Table(resource.Table).Where(resource.key(), "=", id).Update(ctx, values)
		if err != nil {
			p.saveFailed(w, r, ctx, resource, values, id, err)
			return
		}
	}

	p.record(ctx, ActionUpdate, resource, id, diff(existing, values, resource.Fields()), values, existing)

	p.afterSave(w, r, resource)
}

func (p *Panel) handleDelete(w http.ResponseWriter, r *http.Request) {
	ctx := p.context(r)

	resource := p.resource(r.PathValue("resource"))
	if resource == nil {
		p.deny(w, nil)
		return
	}

	existing, id, found := p.load(w, ctx, resource, r.PathValue("id"))
	if !found {
		return
	}
	if resource.ReadOnly {
		p.deny(w, nil)
		return
	}
	if err := p.allow(ctx, Query{Action: ActionDelete, Resource: resource.slug(), Record: existing}); err != nil {
		p.deny(w, err)
		return
	}

	if _, err := p.builder().
		Table(resource.Table).Where(resource.key(), "=", id).Delete(ctx); err != nil {
		p.fail(w, err)
		return
	}

	p.record(ctx, ActionDelete, resource, id, diff(existing, nil, resource.Fields()), existing)

	// Back where the screen came from, as a save goes, unless that is the
	// row just deleted: by table and key, since two resources on one table
	// are one row.
	target, param := p.returnTo(r)
	if name, key, _ := strings.Cut(param, "/"); target == "" ||
		(p.resource(name).Table == resource.Table && p.resource(name).key() == resource.key() && key == id) {
		target = p.url("r", resource.slug())
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// handlePageSubtree serves a path below a page, for a page that owns one.
//
// Only a page with a Handler has a subtree. A Body page renders one screen, so
// a request below it is a request for something that does not exist -- refused
// the same invisible way as an unknown page rather than rendering the page at
// any suffix somebody tries.
func (p *Panel) handlePageSubtree(w http.ResponseWriter, r *http.Request) {
	ctx := p.context(r)

	page := p.page(r.PathValue("page"))
	if page == nil || page.Handler == nil {
		p.deny(w, nil)
		return
	}

	// The page's own action, not PostAction: the suffix is part of the page,
	// not a way around its permission.
	if err := p.allow(ctx, Query{Action: page.Action, Resource: page.Path}); err != nil {
		p.deny(w, err)
		return
	}

	page.Handler.ServeHTTP(w, r)
}

func (p *Panel) handlePage(w http.ResponseWriter, r *http.Request) {
	ctx := p.context(r)

	page := p.page(r.PathValue("page"))
	if page == nil {
		p.deny(w, nil)
		return
	}
	if err := p.allow(ctx, Query{Action: page.Action, Resource: page.Path}); err != nil {
		p.deny(w, err)
		return
	}

	if page.Handler != nil {
		page.Handler.ServeHTTP(w, r)
		return
	}
	if page.Body == nil {
		p.fail(w, fmt.Errorf("admin: page %q has neither Body nor Handler", page.Path))
		return
	}

	body, err := page.Body(ctx)
	if err != nil {
		p.fail(w, err)
		return
	}

	navigation := p.navFor(ctx)
	p.render(w, r, customPage{localised: navigation.localised, Nav: navigation, Title: page.Title, Body: body})
}

// handlePagePost runs a custom page's form handler.
func (p *Panel) handlePagePost(w http.ResponseWriter, r *http.Request) {
	ctx := p.context(r)

	page := p.page(r.PathValue("page"))
	if page == nil {
		p.deny(w, nil)
		return
	}

	if page.Handler != nil {
		if err := p.allow(ctx, Query{Action: page.PostAction, Resource: page.Path}); err != nil {
			p.deny(w, err)
			return
		}
		page.Handler.ServeHTTP(w, r)
		return
	}

	// A page with no Post has no POST endpoint. Answering 404 rather than 405
	// keeps it indistinguishable from a page that does not exist.
	if page.Post == nil {
		p.deny(w, nil)
		return
	}

	if err := p.allow(ctx, Query{Action: page.PostAction, Resource: page.Path}); err != nil {
		p.deny(w, err)
		return
	}

	if err := r.ParseForm(); err != nil {
		p.badForm(w, ctx, err)
		return
	}

	redirect, err := page.Post(ctx)
	if err != nil {
		p.fail(w, err)
		return
	}
	if redirect == "" {
		redirect = p.url("p", page.Path)
	}

	http.Redirect(w, r, redirect, http.StatusSeeOther)
}

// insert writes a new record and returns its key, for the audit trail.
//
// The key comes back from the database, as written: with RETURNING on
// PostgreSQL and SQLite, which reads a key a sequence, a default or a
// trigger gave the row, whatever its name or type. sql.Result.LastInsertId
// is not that: pgx does not implement it (every create on PostgreSQL was
// audited with an empty record id), SQLite returns the rowid, which is the
// key only for an INTEGER PRIMARY KEY, and MySQL returns 0 for a table
// without AUTO_INCREMENT. On MySQL and MariaDB it is used for an integer key
// when it is not 0; otherwise the key is unknown and audited empty, never
// as a value the row does not have.
func (p *Panel) insert(ctx Context, resource *Resource, values map[string]any) (string, error) {
	qb := p.builder().Table(resource.Table)
	key := resource.key()
	_, modelled := resource.Field(key)

	if modelled && (p.dialect == database.DialectDollar || p.sqlite) {
		var written any
		if err := qb.InsertReturning(ctx, key, &written, values); err != nil {
			return "", err
		}
		return display(written), nil
	}

	result, err := qb.Insert(ctx, values)
	if err != nil {
		return "", err
	}
	if v, ok := values[key]; ok {
		return display(v), nil
	}
	if f, ok := resource.Field(key); ok && f.Kind == KindNumber {
		if inserted, err := result.LastInsertId(); err == nil && inserted > 0 {
			return strconv.FormatInt(inserted, 10), nil
		}
	}
	return "", nil
}

// readForm turns a submitted form into column values.
//
// A POST that carries a column this person may not write is refused with
// errFieldRefused, and nothing is written: not the column, and not the rest
// of the form either. It used to be ignored while the rest was saved, which
// told a client that tried nothing about what it had tried, and left a form
// half applied. Not writable is every reason at once: the authorizer, a
// ReadOnly field, the primary key, a hidden column. The panel's own forms
// render those as text, never as inputs, so only a hand-made POST has one.
//
// Only the body is read: values in the URL's query are not part of the
// form.
//
// A select must post one of its choices and a belongs-to key a row that
// exists (and that the person may view, when the related table is a
// registered resource); otherwise it is a problem with the form, 422. A
// value unchanged from the stored one is not checked again, so a record
// linked to a row the person cannot see can still be saved.
func (p *Panel) readForm(ctx Context, r *http.Request, resource *Resource, existing map[string]any) (map[string]any, map[string]string, error) {
	// A form that cannot be read is refused whole: read as far as it got,
	// it would be saved as a form with fields missing. ParseForm first,
	// because ParseMultipartForm drops its error for a form that is not
	// multipart.
	if err := r.ParseForm(); err != nil {
		return nil, nil, &formError{err}
	}
	if err := r.ParseMultipartForm(MaxUploadBytes); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		return nil, nil, &formError{err}
	}

	action := ActionCreate
	if existing != nil {
		action = ActionUpdate
	}

	cols := p.columnsFor(ctx, resource, action, existing)

	posted := make([]string, 0, len(r.PostForm))
	for name := range r.PostForm {
		posted = append(posted, name)
	}
	if r.MultipartForm != nil {
		for name := range r.MultipartForm.File {
			posted = append(posted, name)
		}
	}
	for _, name := range posted {
		if _, isColumn := resource.Field(name); isColumn && !cols.write[name] {
			return nil, nil, errFieldRefused
		}
	}

	values := map[string]any{}
	problems := map[string]string{}

	for _, field := range resource.EditableFields() {
		if !cols.write[field.Name] {
			continue
		}

		if field.Kind == KindFile {
			value, err := p.readFile(ctx, r, field)
			if err != nil {
				problems[field.Name] = err.Error()
				continue
			}
			if value == "" {
				// No new file: leave whatever is stored alone rather than
				// blanking it, which is what an empty file input means.
				continue
			}
			values[field.Name] = value
			continue
		}

		raw := strings.TrimSpace(r.PostForm.Get(field.Name))

		if field.Kind == KindBool {
			values[field.Name] = parseBool(raw)
			continue
		}

		if raw == "" {
			if field.Required {
				problems[field.Name] = field.Label + " is required"
				continue
			}
			values[field.Name] = nil
			continue
		}

		unchanged := existing != nil && display(existing[field.Name]) == raw
		switch {
		case unchanged:
		case field.Relation != nil:
			if err := p.checkRelated(ctx, field.Relation, raw); errors.Is(err, errNoSuchRelated) {
				problems[field.Name] = field.Label + ": no such record"
				continue
			} else if err != nil {
				return nil, nil, err
			}
		case len(field.Choices) > 0:
			if err := checkChoice(field, raw); err != nil {
				problems[field.Name] = err.Error()
				continue
			}
		}

		value, err := coerce(field, raw)
		if err != nil {
			problems[field.Name] = err.Error()
			continue
		}
		values[field.Name] = value
	}

	return values, problems, nil
}

func (p *Panel) readFile(ctx Context, r *http.Request, field Field) (string, error) {
	if r.MultipartForm == nil {
		return strings.TrimSpace(r.PostForm.Get(field.Name)), nil
	}

	file, header, err := r.FormFile(field.Name)
	if err != nil {
		// No file chosen. Fall back to whatever the text input carried, which
		// is how a path is edited when there is no uploader configured.
		return strings.TrimSpace(r.PostForm.Get(field.Name)), nil
	}
	defer file.Close()

	if p.uploads == nil {
		return "", fmt.Errorf("admin: no uploader is configured, so %s cannot accept a file", field.Label)
	}

	return p.uploads.Upload(ctx, field.Name, file, header)
}

// coerce converts a form string to the type the column wants.
func coerce(field Field, raw string) (any, error) {
	switch field.Kind {
	case KindNumber:
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s must be a whole number", field.Label)
		}
		return n, nil

	case KindDecimal:
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return nil, fmt.Errorf("%s must be a number", field.Label)
		}
		return f, nil

	case KindTime:
		for _, layout := range []string{"2006-01-02T15:04", "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
			if t, err := time.Parse(layout, raw); err == nil {
				return t.UTC(), nil
			}
		}
		return nil, fmt.Errorf("%s must be a date and time", field.Label)

	default:
		return raw, nil
	}
}

// record writes an audit entry, and does not fail the request if it cannot.
//
// A trail that could block a delete would be a trail people turn off.
func (p *Panel) record(ctx Context, action Action, resource *Resource, id string, changes map[string]any, rows ...map[string]any) {
	if p.audit == nil {
		return
	}

	actor := ""
	if p.actor != nil {
		actor = p.actor(ctx)
	}

	var tenantID string
	if p.tenantMode != nil && p.tenantMode.cross && p.tenancy != nil {
		tenantID = recordTenant(p.tenancy, resource, rows...)
	}

	_ = p.audit.Record(ctx, Entry{
		Actor:    actor,
		Action:   action,
		Resource: resource.slug(),
		RecordID: id,
		Tenant:   tenantID,
		Changes:  changes,
	})
}

func pageCount(total int64, perPage int) int {
	if perPage <= 0 {
		return 1
	}
	pages := int((total + int64(perPage) - 1) / int64(perPage))
	if pages < 1 {
		return 1
	}
	return pages
}

// queryString rebuilds the list URL with one parameter changed, so paging and
// sorting keep the search and the filters.
func (l listPage) queryString(overrides map[string]string) string {
	q := l.Params.values()

	for key, value := range overrides {
		if value == "" {
			q.Del(key)
			continue
		}
		q.Set(key, value)
	}

	if len(q) == 0 {
		return ""
	}
	return "?" + q.Encode()
}

// staleBulkForm reports a POST to a record that is the bulk form's: ids or
// an action, and none of the resource's own fields.
//
// A resource with a field of its own named ids or action is not caught: its
// form and the bulk form look alike, and a stale bulk form there updates
// the record keyed "bulk" as before the bulk form moved. Telling them apart
// would need a marker in the bulk form, which a page from before the move
// does not have.
func staleBulkForm(r *http.Request, resource *Resource) bool {
	if !r.PostForm.Has("ids") && !r.PostForm.Has("action") {
		return false
	}
	for _, f := range resource.Fields() {
		if r.PostForm.Has(f.Name) {
			return false
		}
		if r.MultipartForm != nil && len(r.MultipartForm.File[f.Name]) > 0 {
			return false
		}
	}
	return true
}
