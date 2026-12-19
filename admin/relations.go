package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/jimmitjoo/tjo/database"
	"github.com/jimmitjoo/tjo/i18n"
)

// resourceForTable is the registered resource for a table, if there is one:
// the one named after the table, or else the first registered on it. A
// relation to a table the panel shows is judged by that resource's
// permissions.
func (p *Panel) resourceForTable(table string) *Resource {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.resourceForTableLocked(table)
}

func (p *Panel) resourceForTableLocked(table string) *Resource {
	if r := p.byName[table]; r != nil && r.Table == table {
		return r
	}
	for _, r := range p.resources {
		if r.Table == table {
			return r
		}
	}
	return nil
}

// relatedTo is the registered resource a relation's rows are: the one it
// names, or else resourceForTable. known is false for a name that is not a
// registered resource on that table, which Err reports, so the panel never
// serves one; a caller that gets it anyway shows nothing, rather than judge
// the rows as a table nobody registered.
func (p *Panel) relatedTo(name, table string) (r *Resource, known bool) {
	if name == "" {
		return p.resourceForTable(table), true
	}
	r = p.resource(name)
	if r == nil || r.Table != table {
		return nil, false
	}
	return r, true
}

// checkLinks reports a relation that names a resource the panel does not
// have, an OrderBy its resource lacks, or an Add with nothing to add. Asked
// by Err and Handler rather than at Register, because a relation may name a
// resource registered after its own.
func (p *Panel) checkLinksLocked() error {
	named := func(name, table string) (*Resource, error) {
		r := p.byName[name]
		if r == nil {
			return nil, fmt.Errorf("%q is not a registered resource", name)
		}
		if r.Table != table {
			return nil, fmt.Errorf("the resource %q is table %q, not %q", name, r.Table, table)
		}
		return r, nil
	}

	for _, r := range p.resources {
		for _, f := range r.Fields() {
			if f.Relation == nil || f.Relation.Resource == "" {
				continue
			}
			if _, err := named(f.Relation.Resource, f.Relation.Table); err != nil {
				return fmt.Errorf("admin: the relation on %s.%s: %w", r.slug(), f.Name, err)
			}
		}
		for _, h := range r.HasMany {
			rel := p.resourceForTableLocked(h.Table)
			if h.Resource != "" {
				var err error
				if rel, err = named(h.Resource, h.Table); err != nil {
					return fmt.Errorf("admin: the has-many %q on %s: %w", h.Table, r.slug(), err)
				}
			}
			if h.OrderBy != "" && rel != nil {
				if _, ok := rel.Field(h.OrderBy); !ok {
					return fmt.Errorf("admin: the has-many %q on %s orders by %q, which %s does not have", h.Table, r.slug(), h.OrderBy, rel.slug())
				}
			}
			// The block is shown to whoever may read the foreign key, so one
			// the resource does not show is a block nobody sees.
			if rel != nil && !visibleField(rel, h.ForeignKey) {
				return fmt.Errorf("admin: the has-many %q on %s links by %q, which %s does not show", h.Table, r.slug(), h.ForeignKey, rel.slug())
			}
			if h.Add && rel == nil {
				return fmt.Errorf("admin: the has-many %q on %s has Add, but %q is not a registered resource", h.Table, r.slug(), h.Table)
			}
		}
	}
	return nil
}

// visibleField reports whether r shows the column name: a field of it that
// is not Hidden.
func visibleField(r *Resource, name string) bool {
	for _, f := range r.VisibleFields() {
		if f.Name == name {
			return true
		}
	}
	return false
}

// optionsState is what a belongs-to column is on a form.
type optionsState int

const (
	// optionsDropdown: the related rows fit, and are the choices.
	optionsDropdown optionsState = iota
	// optionsNotListable: the related resource may not be listed, so the
	// column is a plain input for the key, with no label.
	optionsNotListable
	// optionsOverLimit: more related rows than the limit, so the column is
	// an input for the key, with the current row's label beside it.
	optionsOverLimit
)

func (rel *BelongsTo) limit() int {
	if rel.Limit > 0 {
		return rel.Limit
	}
	return DefaultOptionsLimit
}

// unregisteredLabel is the label column of a relation into a table the
// panel knows nothing about: the configured one, unless its name says it
// holds a credential.
func unregisteredLabel(rel *BelongsTo) string {
	if sensitiveColumns[rel.Label] {
		return rel.Key
	}
	return rel.Label
}

// readableLabel is the related resource's label column if this person may
// read it, and the key otherwise.
func (p *Panel) readableLabel(ctx Context, related *Resource, rel *BelongsTo) string {
	if f, ok := related.Field(rel.Label); ok && !f.Hidden &&
		p.allowField(ctx, ActionView, related.slug(), rel.Label, nil) {
		return rel.Label
	}
	return rel.Key
}

// options loads the choices for a belongs-to column.
//
// When the related table is a registered resource, its permissions decide:
// no ActionList on it and there are no choices at all (optionsNotListable,
// and the column is a plain key input); rows it refuses to View are not
// offered; and the label is shown only where its column may be read, the key
// otherwise. A label is the related row's data, and an id-to-name dropdown
// of rows the person may not open is that data published sideways.
//
// More rows than the relation's limit are not a dropdown at all
// (optionsOverLimit): the first 500 of a larger table is a dropdown that
// cannot offer most of the rows, and saving it would unlink them.
func (p *Panel) options(ctx Context, rel *BelongsTo) ([]Choice, optionsState, error) {
	limit := rel.limit()
	related, known := p.relatedTo(rel.Resource, rel.Table)
	if !known {
		return nil, optionsNotListable, nil
	}

	if related == nil {
		label := unregisteredLabel(rel)
		rows, err := p.relationRows(ctx, database.NewQueryBuilder(p.db).WithDialect(p.dialect).
			Table(rel.Table).Select(rel.Key, label).OrderBy(label, "ASC").Limit(limit+1))
		if err != nil {
			return nil, optionsDropdown, err
		}
		if len(rows) > limit {
			return nil, optionsOverLimit, nil
		}
		out := make([]Choice, 0, len(rows))
		for _, row := range rows {
			out = append(out, choiceOf(row, rel.Key, label))
		}
		return out, optionsDropdown, nil
	}

	if p.allow(ctx, Query{Action: ActionList, Resource: related.slug()}) != nil {
		return nil, optionsNotListable, nil
	}
	label := p.readableLabel(ctx, related, rel)

	// Every column, not just the two shown: the per-row View check is given
	// the row as the related resource's model, and a policy judging half a
	// record is judging zero values for the rest. Ordered by the label only
	// when it may be read: an order is a little of the column too.
	rows, err := p.relationRows(ctx, database.NewQueryBuilder(p.db).WithDialect(p.dialect).
		Table(related.Table).OrderBy(label, "ASC").Limit(limit+1))
	if err != nil {
		return nil, optionsDropdown, err
	}
	if len(rows) > limit {
		return nil, optionsOverLimit, nil
	}

	out := make([]Choice, 0, len(rows))
	for _, row := range rows {
		if p.allow(ctx, Query{Action: ActionView, Resource: related.slug(), Record: row}) != nil {
			continue
		}
		out = append(out, choiceOf(row, rel.Key, label))
	}
	return out, optionsDropdown, nil
}

// labels reads the label of each key, in one query: WHERE key IN (keys).
// It is how a list labels its page and a form its current value, however
// many rows the related table has.
//
// The answer is the one options gives: for a registered resource, a label
// only if it may be listed, its label column read and the row viewed; any
// other key is missing from the map, and its caller shows the key.
func (p *Panel) labels(ctx Context, rel *BelongsTo, keys []any) (map[string]string, error) {
	out := map[string]string{}

	seen := map[string]bool{}
	in := make([]any, 0, len(keys))
	for _, k := range keys {
		if k == nil || seen[display(k)] {
			continue
		}
		seen[display(k)] = true
		in = append(in, k)
	}
	if len(in) == 0 {
		return out, nil
	}

	related, known := p.relatedTo(rel.Resource, rel.Table)
	if !known {
		return out, nil
	}

	if related == nil {
		label := unregisteredLabel(rel)
		if label == rel.Key {
			return out, nil
		}
		rows, err := p.relationRows(ctx, database.NewQueryBuilder(p.db).WithDialect(p.dialect).
			Table(rel.Table).Select(rel.Key, label).WhereIn(rel.Key, in))
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if text := display(row[label]); text != "" {
				out[display(row[rel.Key])] = text
			}
		}
		return out, nil
	}

	if p.allow(ctx, Query{Action: ActionList, Resource: related.slug()}) != nil {
		return out, nil
	}
	label := p.readableLabel(ctx, related, rel)
	if label == rel.Key {
		return out, nil
	}
	rows, err := p.relationRows(ctx, database.NewQueryBuilder(p.db).WithDialect(p.dialect).
		Table(related.Table).WhereIn(rel.Key, in))
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if p.allow(ctx, Query{Action: ActionView, Resource: related.slug(), Record: row}) != nil {
			continue
		}
		if text := display(row[label]); text != "" {
			out[display(row[rel.Key])] = text
		}
	}
	return out, nil
}

func (p *Panel) relationRows(ctx context.Context, qb *database.QueryBuilder) ([]map[string]any, error) {
	result, err := qb.Get(ctx)
	if err != nil {
		return nil, err
	}
	defer result.Close()
	return scanRows(result)
}

func choiceOf(row map[string]any, key, label string) Choice {
	value := display(row[key])
	text := display(row[label])
	if text == "" {
		text = value
	}
	return Choice{Value: value, Label: text}
}

// errNoSuchRelated is a belongs-to key that names no row the person may see.
var errNoSuchRelated = errors.New("admin: no such related record")

// checkRelated reports whether a posted belongs-to key names a row that
// exists, and that the person may View when the related table is a
// registered resource. The two are one answer, so the form cannot be used
// to learn which ids exist behind a refusal.
func (p *Panel) checkRelated(ctx Context, rel *BelongsTo, key string) error {
	related, known := p.relatedTo(rel.Resource, rel.Table)
	if !known {
		return errNoSuchRelated
	}

	result, err := database.NewQueryBuilder(p.db).WithDialect(p.dialect).
		Table(rel.Table).Where(rel.Key, "=", key).Limit(1).Get(ctx)
	if err != nil {
		// A key the column cannot hold ("abc" for an integer on
		// PostgreSQL) is an error there and no match elsewhere.
		return errNoSuchRelated
	}
	defer result.Close()
	rows, err := scanRows(result)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return errNoSuchRelated
	}
	if related != nil && p.allow(ctx, Query{Action: ActionView, Resource: related.slug(), Record: rows[0]}) != nil {
		return errNoSuchRelated
	}
	return nil
}

// related loads a has-many block.
//
// When the related table is a registered resource it is judged by that
// resource: no ActionList on it and there is no block (ok is false); its
// columns are the ones it lets this person read in a list; its rows the
// ones it lets them View, each a link to its screen; and they are ordered
// by OrderBy (the key, descending, by default) before Limit cuts them, so
// the block is the newest rows rather than whichever the database found
// first. For a table the panel knows nothing about, the configured columns
// are shown less any whose name says it holds a credential.
func (p *Panel) related(ctx Context, parent *Resource, h HasMany, id string) (block relatedBlock, ok bool, err error) {
	limit := h.Limit
	if limit <= 0 {
		limit = DefaultHasManyLimit
	}

	block.Title = h.Title
	if block.Title == "" {
		block.Title = humanise(h.Table)
	}

	rel, known := p.relatedTo(h.Resource, h.Table)
	if !known {
		return block, false, nil
	}

	if rel == nil {
		rows, found, err := p.relatedRows(ctx, h.Table, h, id, limit, h.Columns, h.OrderBy, h.Desc)
		if err != nil {
			return block, false, err
		}
		// Last defence, for a table this panel knows nothing about: a column
		// whose name says it holds a credential is dropped whatever the query
		// returned.
		var shown []string
		for _, column := range found {
			if sensitiveColumns[column] {
				continue
			}
			shown = append(shown, column)
			block.Headers = append(block.Headers, humanise(column))
		}
		for _, row := range rows {
			cells := make([]string, 0, len(shown))
			for _, c := range shown {
				cells = append(cells, display(row[c]))
			}
			block.Rows = append(block.Rows, relatedRow{Cells: cells})
		}
		return block, true, nil
	}

	if p.allow(ctx, Query{Action: ActionList, Resource: rel.slug()}) != nil {
		return block, false, nil
	}

	cols := p.columnsFor(ctx, rel, "", nil)
	// The block says which rows point at this record, and that is their
	// foreign key: no block for someone who may not read it.
	if !cols.read[h.ForeignKey] {
		return block, false, nil
	}
	var fields []Field
	if len(h.Columns) > 0 {
		for _, c := range h.Columns {
			if f, ok := rel.Field(c); ok && cols.read[c] {
				fields = append(fields, f)
			}
		}
	} else {
		fields = cols.fields(rel.ListFields())
	}

	l := localised{p: i18n.From(ctx)}
	for _, f := range fields {
		block.Headers = append(block.Headers, l.Label(rel, f))
	}

	// The order is a little of the column it is by, so a column the person
	// may not read orders nothing, and the key does.
	order, desc := rel.key(), true
	if h.OrderBy != "" && (h.OrderBy == rel.key() || cols.read[h.OrderBy]) {
		order, desc = h.OrderBy, h.Desc
	}

	// Whole rows, for the same reason as options: the View check is given
	// the row as the related model.
	rows, _, err := p.relatedRows(ctx, rel.Table, h, id, limit, nil, order, desc)
	if err != nil {
		return block, false, err
	}

	back := url.Values{"return": {parent.slug() + "/" + id}}.Encode()
	for _, row := range rows {
		if p.allow(ctx, Query{Action: ActionView, Resource: rel.slug(), Record: row}) != nil {
			continue
		}
		out := relatedRow{
			URL:       p.url("r", rel.slug(), url.PathEscape(display(row[rel.key()]))) + "?" + back,
			CanUpdate: !rel.ReadOnly && p.allow(ctx, Query{Action: ActionUpdate, Resource: rel.slug(), Record: row}) == nil,
		}
		for _, f := range fields {
			out.Cells = append(out.Cells, formatted(f, row[f.Name]))
		}
		block.Rows = append(block.Rows, out)
	}

	if h.Add && !rel.ReadOnly &&
		p.allow(ctx, Query{Action: ActionCreate, Resource: rel.slug()}) == nil &&
		p.columnsFor(ctx, rel, ActionCreate, nil).write[h.ForeignKey] {
		q := url.Values{h.ForeignKey: {id}, "return": {parent.slug() + "/" + id}}
		block.AddURL = p.url("r", rel.slug(), "new") + "?" + q.Encode()
		block.AddLabel = l.T("admin.add_resource", "resource", l.Singular(rel))
	}
	return block, true, nil
}

func (p *Panel) relatedRows(ctx context.Context, table string, h HasMany, id string, limit int, columns []string, order string, desc bool) ([]map[string]any, []string, error) {
	qb := database.NewQueryBuilder(p.db).WithDialect(p.dialect).Table(table)
	if len(columns) > 0 {
		qb = qb.Select(columns...)
	}
	qb = qb.Where(h.ForeignKey, "=", id)
	if order != "" {
		direction := "ASC"
		if desc {
			direction = "DESC"
		}
		qb = qb.OrderBy(order, direction)
	}

	result, err := qb.Limit(limit).Get(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer result.Close()

	found, err := result.Columns()
	if err != nil {
		return nil, nil, err
	}
	rows, err := scanRows(result)
	if err != nil {
		return nil, nil, err
	}
	return rows, found, nil
}

// formatted renders a cell for reading: the field's Format when it has one,
// and empty for NULL.
func formatted(f Field, v any) string {
	if v == nil {
		return ""
	}
	if f.Format != nil {
		return f.Format(v)
	}
	return display(v)
}

// maxReturnLength caps a return parameter: a resource name and a key fit
// in it many times over, and a longer one is no return at all rather than
// a Location header of whatever length a link chose.
const maxReturnLength = 512

// returnTo is where a form goes back to: the record its return parameter
// names, as "<resource>/<id>", or "" for none.
//
// The URL is built here, from a registered resource and an escaped id, and
// never taken from the request: return=https://evil.example, //evil,
// ../../logout and a slash hidden in the id, encoded or not, are not a
// resource and a key, and are ignored. So is an id with a % in it: it would
// be a path with an escape in it, which is one proxy decoding it twice away
// from a slash. A redirect that goes wherever a link says is a phishing
// page's best friend, and the panel's login is worth phishing for.
func (p *Panel) returnTo(r *http.Request) (target, param string) {
	raw := r.URL.Query().Get("return")
	if len(raw) > maxReturnLength {
		return "", ""
	}
	name, id, found := strings.Cut(raw, "/")
	if !found || id == "" || id == "." || id == ".." || textParam(id) == "" ||
		strings.ContainsAny(id, "/\\%") || strings.ContainsFunc(id, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
		return "", ""
	}
	if p.resource(name) == nil {
		return "", ""
	}
	return p.url("r", name, url.PathEscape(id)), name + "/" + id
}

// prefill is the create form's starting values from its URL: the
// foreign key an Add button sets, or any column the person may write on a
// new record. Only where the form starts: the POST is read and checked like
// any other, and a column the person may not write is not filled in.
func (p *Panel) prefill(ctx Context, r *Resource, q url.Values) map[string]any {
	cols := p.columnsFor(ctx, r, ActionCreate, nil)
	out := map[string]any{}
	for _, f := range r.EditableFields() {
		if !cols.write[f.Name] || f.Kind == KindFile {
			continue
		}
		if v := q.Get(f.Name); textParam(v) != "" {
			out[f.Name] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
