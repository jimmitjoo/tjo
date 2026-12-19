package admin

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/database"
)

// handleDashboard lists the resources this visitor may see.
//
// Filtered by the authorizer rather than listing everything and refusing on
// click: a nav entry for a resource somebody cannot open is a disclosure of
// what exists, and an annoyance.
func (p *Panel) handleDashboard(w http.ResponseWriter, r *http.Request) {
	ctx := p.context(r)

	nav := p.navFor(ctx)
	if len(nav.Resources) == 0 && len(nav.Pages) == 0 {
		p.deny(w, p.allow(ctx, Query{Action: ActionList, Resource: ""}))
		return
	}

	p.render(w, r, dashboardPage{localised: nav.localised, Nav: nav})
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
	params := parseListParams(resource, r.URL.Query(), cols)

	rows, total, err := p.list(ctx, resource, params, cols)
	if err != nil {
		p.fail(w, err)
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
		BaseURL:   p.url("r", resource.slug()),
	}

	for _, row := range visible {
		cells := make([]string, 0, len(fields))
		for _, f := range fields {
			value := formatted(f, row[f.Name])
			if label, found := labels[f.Name][display(row[f.Name])]; found {
				value = label
			}
			cells = append(cells, value)
		}
		page.Rows = append(page.Rows, listRow{
			ID:        display(row[resource.key()]),
			Cells:     cells,
			CanUpdate: !resource.ReadOnly && p.allow(ctx, Query{Action: ActionUpdate, Resource: resource.slug(), Record: row}) == nil,
			CanDelete: !resource.ReadOnly && p.allow(ctx, Query{Action: ActionDelete, Resource: resource.slug(), Record: row}) == nil,
		})
	}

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

	if creating {
		if resource.ReadOnly {
			p.deny(w, nil)
			return
		}
		if err := p.allow(ctx, Query{Action: ActionCreate, Resource: resource.slug()}); err != nil {
			p.deny(w, err)
			return
		}
	} else {
		record, err = p.find(ctx, resource, id)
		if err != nil {
			p.fail(w, err)
			return
		}
		if record == nil {
			p.deny(w, nil)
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
		p.renderFormWithProblems(w, r, ctx, resource, values, "", map[string]string{"": err.Error()})
		return
	}

	p.record(ctx, ActionCreate, resource, id, diff(nil, values, resource.Fields()))

	p.afterSave(w, r, resource)
}

func (p *Panel) handleUpdate(w http.ResponseWriter, r *http.Request) {
	ctx := p.context(r)

	resource := p.resource(r.PathValue("resource"))
	if resource == nil {
		p.deny(w, nil)
		return
	}

	id := r.PathValue("id")

	existing, err := p.find(ctx, resource, id)
	if err != nil {
		p.fail(w, err)
		return
	}
	if existing == nil {
		p.deny(w, nil)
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
	if err != nil {
		p.fail(w, err)
		return
	}

	if len(problems) > 0 {
		p.renderFormWithProblems(w, r, ctx, resource, values, id, problems)
		return
	}

	if len(values) > 0 {
		_, err = database.NewQueryBuilder(p.db).WithDialect(p.dialect).
			Table(resource.Table).Where(resource.key(), "=", id).Update(ctx, values)
		if err != nil {
			p.renderFormWithProblems(w, r, ctx, resource, values, id, map[string]string{"": err.Error()})
			return
		}
	}

	p.record(ctx, ActionUpdate, resource, id, diff(existing, values, resource.Fields()))

	p.afterSave(w, r, resource)
}

func (p *Panel) handleDelete(w http.ResponseWriter, r *http.Request) {
	ctx := p.context(r)

	resource := p.resource(r.PathValue("resource"))
	if resource == nil {
		p.deny(w, nil)
		return
	}

	id := r.PathValue("id")

	existing, err := p.find(ctx, resource, id)
	if err != nil {
		p.fail(w, err)
		return
	}
	if existing == nil {
		p.deny(w, nil)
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

	if _, err := database.NewQueryBuilder(p.db).WithDialect(p.dialect).
		Table(resource.Table).Where(resource.key(), "=", id).Delete(ctx); err != nil {
		p.fail(w, err)
		return
	}

	p.record(ctx, ActionDelete, resource, id, diff(existing, nil, resource.Fields()))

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

// handleBulk runs an action over the selected rows.
func (p *Panel) handleBulk(w http.ResponseWriter, r *http.Request) {
	ctx := p.context(r)

	resource := p.resource(r.PathValue("resource"))
	if resource == nil || resource.ReadOnly {
		p.deny(w, nil)
		return
	}
	if err := r.ParseForm(); err != nil {
		p.fail(w, err)
		return
	}

	name := r.Form.Get("action")
	ids := r.Form["ids"]

	if len(ids) == 0 {
		http.Redirect(w, r, p.url("r", resource.slug()), http.StatusSeeOther)
		return
	}
	if len(ids) > MaxPerPage {
		// The form can only offer a page's worth, so more than that is not a
		// person clicking checkboxes.
		p.deny(w, nil)
		return
	}

	action := ActionDelete
	var custom *BulkAction

	if name != "delete" {
		for i := range resource.BulkActions {
			if resource.BulkActions[i].Name == name {
				custom = &resource.BulkActions[i]
				action = ActionUpdate
				break
			}
		}
		if custom == nil {
			p.deny(w, nil)
			return
		}
	}

	// Every selected record is authorized individually before anything runs.
	// A bulk action that checked once would be a way around per-record
	// permissions -- tick the box next to a row you may not touch.
	for _, id := range ids {
		existing, err := p.find(ctx, resource, id)
		if err != nil {
			p.fail(w, err)
			return
		}
		if existing == nil {
			p.deny(w, nil)
			return
		}
		if err := p.allow(ctx, Query{Action: action, Resource: resource.slug(), Record: existing}); err != nil {
			p.deny(w, err)
			return
		}
	}

	if custom != nil {
		if err := custom.Run(ctx, ids); err != nil {
			p.fail(w, err)
			return
		}
		for _, id := range ids {
			p.record(ctx, ActionUpdate, resource, id, map[string]any{"bulk_action": custom.Name})
		}
	} else {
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
	}

	http.Redirect(w, r, p.url("r", resource.slug()), http.StatusSeeOther)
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
		p.fail(w, err)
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
	qb := database.NewQueryBuilder(p.db).WithDialect(p.dialect).Table(resource.Table)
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
	if err := r.ParseMultipartForm(MaxUploadBytes); err != nil && !strings.Contains(err.Error(), "not multipart") {
		if err := r.ParseForm(); err != nil {
			return nil, nil, err
		}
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
func (p *Panel) record(ctx Context, action Action, resource *Resource, id string, changes map[string]any) {
	if p.audit == nil {
		return
	}

	actor := ""
	if p.actor != nil {
		actor = p.actor(ctx)
	}

	_ = p.audit.Record(ctx, Entry{
		Actor:    actor,
		Action:   action,
		Resource: resource.slug(),
		RecordID: id,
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
// sorting keep the filters.
func (l listPage) queryString(overrides map[string]string) string {
	q := url.Values{}

	if l.Params.Search != "" {
		q.Set("q", l.Params.Search)
	}
	if l.Params.Sort != "" {
		q.Set("sort", l.Params.Sort)
		if l.Params.Desc {
			q.Set("dir", "desc")
		}
	}
	if l.Params.Page > 1 {
		q.Set("page", strconv.Itoa(l.Params.Page))
	}
	for column, value := range l.Params.Filters {
		q.Set("f_"+column, value)
	}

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
