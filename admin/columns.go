package admin

import (
	"errors"
	"fmt"
	"strings"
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

// auditMeta reports whether key, with value, in an entry of action with n
// changes, is one the panel itself writes there and not a column: an
// action's result, a bulk delete's mark, and the name an update by a bulk
// action recorded before bulk actions were entries of their own. Each only
// on the entries that carry it, alone there and in the shape the panel
// writes it ("ok" or "failed", true, a name), where a column's change is an
// old and a new value: a column that happens to share its name is not shown
// past its permission.
func auditMeta(action Action, key string, value any, n int) bool {
	switch {
	case strings.HasPrefix(string(action), "run:"):
		return key == "result" && (value == "ok" || value == "failed")
	case action == ActionDelete:
		return key == "bulk" && n == 1 && value == true
	case action == ActionUpdate:
		_, name := value.(string)
		return key == "bulk_action" && n == 1 && name
	}
	return false
}

// readableHistory drops from each entry the columns the person may not read
// on this record. The trail keeps every change; who is shown which is
// decided when it is shown, the same way as for the record itself.
func readableHistory(entries []Entry, cols columns) []Entry {
	for i := range entries {
		n := len(entries[i].Changes)
		for column, value := range entries[i].Changes {
			if !cols.read[column] && !auditMeta(entries[i].Action, column, value, n) {
				delete(entries[i].Changes, column)
			}
		}
	}
	return entries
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
