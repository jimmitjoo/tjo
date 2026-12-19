package admin

import (
	"context"
	"errors"
	"fmt"

	"github.com/jimmitjoo/tjo/database"
)

// columns is one request's answer to which of a resource's columns may be
// read and written.
//
// Asked once, used everywhere. The field permission leaks this replaced were
// all a surface that asked a different question from its neighbours: the
// list dropped a refused column while its filter, sort and search kept
// reading it, and a refused value one character at a time is still the
// value.
type columns struct {
	read  map[string]bool
	write map[string]bool
}

// columnsFor asks the authorizer about each visible column of r.
//
// write is ActionCreate or ActionUpdate for a form, or "" when nothing will
// be written. record is nil on list surfaces: a column there is a column for
// any record, so a rule that depends on the record must refuse on nil.
//
// A column is writable only if it is readable too: a form cannot offer a
// column it may not show, so a POST carrying one is not from the form.
func (p *Panel) columnsFor(ctx Context, r *Resource, write Action, record map[string]any) columns {
	out := columns{read: map[string]bool{}, write: map[string]bool{}}
	for _, f := range r.VisibleFields() {
		if !p.allowField(ctx, ActionView, r.slug(), f.Name, record) {
			continue
		}
		out.read[f.Name] = true

		if write == "" || r.ReadOnly || f.ReadOnly || f.PrimaryKey {
			continue
		}
		if p.allowField(ctx, write, r.slug(), f.Name, record) {
			out.write[f.Name] = true
		}
	}
	return out
}

// fields keeps the readable ones, in order.
func (c columns) fields(fs []Field) []Field {
	out := make([]Field, 0, len(fs))
	for _, f := range fs {
		if c.read[f.Name] {
			out = append(out, f)
		}
	}
	return out
}

// search is the columns the search box reaches: searchable and readable.
func (c columns) search(r *Resource) []Field {
	return c.fields(r.SearchFields())
}

// resourceForTable is the registered resource for a table, if there is one:
// the one named after the table, or else the first registered on it. A
// relation to a table the panel shows is judged by that resource's
// permissions.
func (p *Panel) resourceForTable(table string) *Resource {
	p.mu.RLock()
	defer p.mu.RUnlock()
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

// relationLimit bounds a belongs-to select.
//
// A dropdown of every row in a million-row table is a page that never
// finishes loading, and the honest fix for that is a picker, not a bigger
// limit.
const relationLimit = 500

// options loads the choices for a belongs-to column.
//
// When the related table is a registered resource, its permissions decide:
// no ActionList on it and there are no choices at all (listable is false,
// and the column is a plain key input); rows it refuses to View are not
// offered; and the label is shown only where its column may be read, the key
// otherwise. A label is the related row's data, and an id-to-name dropdown
// of rows the person may not open is that data published sideways.
func (p *Panel) options(ctx Context, rel *BelongsTo) (choices []Choice, listable bool, err error) {
	related := p.resourceForTable(rel.Table)

	if related == nil {
		label := rel.Label
		if sensitiveColumns[label] {
			label = rel.Key
		}
		result, err := database.NewQueryBuilder(p.db).WithDialect(p.dialect).
			Table(rel.Table).Select(rel.Key, label).OrderBy(label, "ASC").Limit(relationLimit).Get(ctx)
		if err != nil {
			return nil, true, err
		}
		defer result.Close()
		rows, err := scanRows(result)
		if err != nil {
			return nil, true, err
		}
		out := make([]Choice, 0, len(rows))
		for _, row := range rows {
			out = append(out, choiceOf(row, rel.Key, label))
		}
		return out, true, nil
	}

	if p.allow(ctx, Query{Action: ActionList, Resource: related.slug()}) != nil {
		return nil, false, nil
	}

	label := rel.Key
	if f, ok := related.Field(rel.Label); ok && !f.Hidden &&
		p.allowField(ctx, ActionView, related.slug(), rel.Label, nil) {
		label = rel.Label
	}

	// Every column, not just the two shown: the per-row View check is given
	// the row as the related resource's model, and a policy judging half a
	// record is judging zero values for the rest. Ordered by the label only
	// when it may be read: an order is a little of the column too.
	result, err := database.NewQueryBuilder(p.db).WithDialect(p.dialect).
		Table(related.Table).OrderBy(label, "ASC").Limit(relationLimit).Get(ctx)
	if err != nil {
		return nil, true, err
	}
	defer result.Close()
	rows, err := scanRows(result)
	if err != nil {
		return nil, true, err
	}

	out := make([]Choice, 0, len(rows))
	for _, row := range rows {
		if p.allow(ctx, Query{Action: ActionView, Resource: related.slug(), Record: row}) != nil {
			continue
		}
		out = append(out, choiceOf(row, rel.Key, label))
	}
	return out, true, nil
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
	related := p.resourceForTable(rel.Table)
	table := rel.Table
	if related != nil {
		table = related.Table
	}

	result, err := database.NewQueryBuilder(p.db).WithDialect(p.dialect).
		Table(table).Where(rel.Key, "=", key).Limit(1).Get(ctx)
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

// auditMeta are the keys the panel itself writes into an entry's changes
// that are not columns.
var auditMeta = map[string]bool{"bulk_action": true, "bulk": true}

// readableHistory drops from each entry the columns the person may not read
// on this record. The trail keeps every change; who is shown which is
// decided when it is shown, the same way as for the record itself.
func readableHistory(entries []Entry, cols columns) []Entry {
	for i := range entries {
		for column := range entries[i].Changes {
			if !cols.read[column] && !auditMeta[column] {
				delete(entries[i].Changes, column)
			}
		}
	}
	return entries
}

// related loads a has-many block.
//
// When the related table is a registered resource it is judged by that
// resource: no ActionList on it and there is no block (ok is false); its
// columns are the ones it lets this person read in a list; and its rows the
// ones it lets them View. For a table the panel knows nothing about, the
// configured columns are shown less any whose name says it holds a
// credential.
func (p *Panel) related(ctx Context, h HasMany, id string) (block relatedBlock, ok bool, err error) {
	limit := h.Limit
	if limit <= 0 {
		limit = DefaultHasManyLimit
	}

	block.Title = h.Title
	if block.Title == "" {
		block.Title = humanise(h.Table)
	}

	rel := p.resourceForTable(h.Table)
	if rel == nil {
		rows, found, err := p.relatedRows(ctx, h, id, limit, h.Columns)
		if err != nil {
			return block, false, err
		}
		// Last defence, for a table this panel knows nothing about: a column
		// whose name says it holds a credential is dropped whatever the query
		// returned.
		for _, column := range found {
			if sensitiveColumns[column] {
				for _, row := range rows {
					delete(row, column)
				}
				continue
			}
			block.Columns = append(block.Columns, column)
		}
		block.Rows = rows
		return block, true, nil
	}

	if p.allow(ctx, Query{Action: ActionList, Resource: rel.slug()}) != nil {
		return block, false, nil
	}

	cols := p.columnsFor(ctx, rel, "", nil)
	if len(h.Columns) > 0 {
		for _, c := range h.Columns {
			if cols.read[c] {
				block.Columns = append(block.Columns, c)
			}
		}
	} else {
		for _, f := range cols.fields(rel.ListFields()) {
			block.Columns = append(block.Columns, f.Name)
		}
	}

	// Whole rows, for the same reason as options: the View check is given
	// the row as the related model.
	rows, _, err := p.relatedRows(ctx, h, id, limit, nil)
	if err != nil {
		return block, false, err
	}
	for _, row := range rows {
		if p.allow(ctx, Query{Action: ActionView, Resource: rel.slug(), Record: row}) != nil {
			continue
		}
		shown := make(map[string]any, len(block.Columns))
		for _, c := range block.Columns {
			shown[c] = row[c]
		}
		block.Rows = append(block.Rows, shown)
	}
	return block, true, nil
}

func (p *Panel) relatedRows(ctx context.Context, h HasMany, id string, limit int, columns []string) ([]map[string]any, []string, error) {
	qb := database.NewQueryBuilder(p.db).WithDialect(p.dialect).Table(h.Table)
	if len(columns) > 0 {
		qb = qb.Select(columns...)
	}

	result, err := qb.Where(h.ForeignKey, "=", id).Limit(limit).Get(ctx)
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

// errFieldRefused is a POST carrying a column the person may not write.
var errFieldRefused = errors.New("admin: a posted field may not be written")

// checkChoice reports whether a select's value is one of its choices.
func checkChoice(f Field, value string) error {
	for _, c := range f.Choices {
		if c.Value == value {
			return nil
		}
	}
	return fmt.Errorf("%s must be one of the choices", f.Label)
}
