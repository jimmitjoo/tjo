package admin

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/i18n"
)

const (
	// DefaultExportLimit is how many rows an export may have when the
	// resource does not say.
	DefaultExportLimit = 10_000

	// MaxExportLimit is the most ExportLimit may be.
	MaxExportLimit = 100_000

	// MaxConcurrentExports is how many exports one panel runs at once. A
	// third is answered 429: each holds a database connection a page at a
	// time for as long as the browser takes to read the file.
	MaxConcurrentExports = 2

	// exportPageSize is how many rows an export reads at a time.
	exportPageSize = 500

	// ExportWriteTimeout is how long an export waits for the browser to
	// take each page. A download the browser has paused holds an export
	// slot; past this its write fails and the slot is free again.
	ExportWriteTimeout = 2 * time.Minute
)

func (r *Resource) exportLimit() int64 {
	if r.ExportLimit > 0 {
		return int64(r.ExportLimit)
	}
	return DefaultExportLimit
}

// validateExport reports an ExportLimit out of range, and ExportColumns
// naming a column the panel does not show or naming one twice.
func (r *Resource) validateExport() error {
	if r.ExportLimit < 0 || r.ExportLimit > MaxExportLimit {
		return fmt.Errorf("admin: %s has ExportLimit %d; it is 0 (for %d) to %d", r.slug(), r.ExportLimit, DefaultExportLimit, MaxExportLimit)
	}
	seen := map[string]bool{}
	for _, name := range r.ExportColumns {
		f, ok := r.Field(name)
		switch {
		case !ok:
			return fmt.Errorf("admin: %s exports %q, which it does not have", r.slug(), name)
		case f.Hidden:
			return fmt.Errorf("admin: %s exports %q, a column it never shows", r.slug(), name)
		case seen[name]:
			return fmt.Errorf("admin: %s exports %q twice", r.slug(), name)
		}
		seen[name] = true
	}
	return nil
}

// exportFields are the columns an export has for a person who may read
// cols: ExportColumns, or every column the panel shows, less the ones they
// may not read.
func (r *Resource) exportFields(cols columns) []Field {
	if len(r.ExportColumns) == 0 {
		return cols.fields(r.VisibleFields())
	}
	var out []Field
	for _, name := range r.ExportColumns {
		if f, ok := r.Field(name); ok && cols.read[name] {
			out = append(out, f)
		}
	}
	return out
}

// exportColumn is one column of the file: a field's value, or the label
// of the row its belongs-to key names.
type exportColumn struct {
	field Field
	label bool
}

// handleExport answers POST /export/{resource}?<the list's query> with
// the list as CSV: the same filters and search, every row and not a page.
//
// It needs ActionList and ActionExport, which DefaultPermissions does not
// map: an export is every row at once, out of the panel and its audit
// trail's sight. It is a POST, so the application's CSRF middleware and
// the panel's cross-origin protection both stand in front of it, and a
// link or an image cannot start one.
//
// The columns are the ones the person may read, of ExportColumns; the rows
// those they may View. More rows than ExportLimit (counted before View, as
// the list counts them) is a 422 with the count: a file cut short would
// look whole. The rows are read in key order, exportPageSize at a time by
// key (pk > last ORDER BY pk), not by the list's sort: an offset or a sort
// that is not unique repeats and skips rows when the table changes between
// pages. The export is audited, once it has ended, with its query, its
// columns and how many rows it sent.
func (p *Panel) handleExport(w http.ResponseWriter, r *http.Request) {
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
	if err := p.allow(ctx, Query{Action: ActionExport, Resource: resource.slug()}); err != nil {
		p.deny(w, err)
		return
	}
	// The body is the CSRF token, and the query the list's. ParseForm reads
	// both, and either one Go cannot read is a 400.
	if err := r.ParseForm(); err != nil {
		p.badForm(w, ctx, err)
		return
	}

	t := localised{p: i18n.From(ctx)}
	cols := p.columnsFor(ctx, resource, "", nil)
	params := p.listParams(ctx, resource, r.URL.Query(), cols)

	select {
	case p.exports <- struct{}{}:
		defer func() { <-p.exports }()
	default:
		w.Header().Set("Retry-After", "10")
		p.refuseExport(w, r, ctx, resource, params, http.StatusTooManyRequests, t.T("admin.export_busy"))
		return
	}

	total, err := p.query(resource, params, cols).Count(ctx)
	if err != nil {
		p.serverError(w, ctx, resource, err)
		return
	}
	if limit := resource.exportLimit(); total > limit {
		p.refuseExport(w, r, ctx, resource, params, http.StatusUnprocessableEntity, t.T("admin.export_too_many", "count", total, "limit", limit))
		return
	}

	var (
		columnsOut []exportColumn
		heading    []string
		names      []string
	)
	for _, f := range resource.exportFields(cols) {
		columnsOut = append(columnsOut, exportColumn{field: f})
		label := t.Label(resource, f)
		heading = append(heading, neutralise(label))
		names = append(names, f.Name)
		// The label after the key, where the list would show it: the
		// related resource's data, so only when its permissions let this
		// person read it.
		if f.Relation != nil && p.labelReadable(ctx, f.Relation) {
			columnsOut = append(columnsOut, exportColumn{field: f, label: true})
			heading = append(heading, neutralise(t.T("admin.export_label", "field", label)))
		}
	}

	query := params.values()
	query.Del("page")
	query.Del("per_page")
	sent := 0
	defer func() {
		// Recorded whatever happened, with what was sent: a browser that
		// went away has the rows it was sent. Not under the request's
		// context, which is cancelled by then.
		quiet := Context{Context: context.WithoutCancel(ctx), Request: ctx.Request}
		p.record(quiet, ActionExport, resource, "", map[string]any{
			"query": query.Encode(), "rows": sent, "columns": names,
		})
	}()

	// The export is of the rows there are now: bounded by the largest key
	// at the start, so rows written while it runs (a busy table's new
	// orders) are not read, and the file is the rows that were counted.
	// The bound and the first page are read before the file begins, so a
	// table they fail on (a SQLite time key on a view or a table WITHOUT
	// ROWID, which has no rowid to page by) is a 500 page, not a download
	// that fails.
	page := p.exportKeyset(resource)
	bound, err := p.exportBound(ctx, resource, params, cols, page)
	if err != nil {
		p.serverError(w, ctx, resource, err)
		return
	}
	var rows []map[string]any
	if bound != nil {
		if rows, err = p.exportPage(ctx, resource, params, cols, page, bound, nil); err != nil {
			p.serverError(w, ctx, resource, err)
			return
		}
	}

	h := w.Header()
	h.Set("Content-Type", "text/csv; charset=utf-8")
	h.Set("Content-Disposition", `attachment; filename="`+exportFilename(resource.slug(), p.now().In(p.location))+`"`)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")

	// From here the file has begun: any panic (an authorizer's, a label
	// lookup's) breaks the connection off, whatever recoverer the
	// application has around the panel. One that answers a panic with a
	// 500 and returns would end the file cleanly, cut short.
	defer func() {
		if v := recover(); v != nil {
			if v != http.ErrAbortHandler {
				slog.ErrorContext(ctx, "admin: an export panicked after it began", "resource", resource.slug(), "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
			}
			panic(http.ErrAbortHandler)
		}
	}()
	w.WriteHeader(http.StatusOK)

	// A BOM, or Excel reads UTF-8 as the system's code page and every å is
	// two letters.
	if _, err := w.Write([]byte("\uFEFF")); err != nil {
		return
	}
	// Lines end in \n, not \r\n: with UseCRLF the writer drops a
	// carriage return inside a cell, and a cell is exported as it is.
	out := csv.NewWriter(w)
	_ = out.Write(heading)

	control := http.NewResponseController(w)
	// More rows read than were counted, by more than a page, is a page that
	// does not advance (or rows written below the bound meanwhile, by the
	// hundred): broken off, never a file that repeats until the memory runs
	// out.
	readCap := total + exportPageSize
	var (
		last any
		read int64
	)
	for len(rows) > 0 {
		next := rows[len(rows)-1][page.value]
		read += int64(len(rows))
		switch {
		case next == nil:
			p.abortExport(ctx, resource, errors.New("a row has no key"))
			return
		case last != nil && sameKey(next, last):
			p.abortExport(ctx, resource, fmt.Errorf("the page after key %v ends on the same key: the database does not compare the key as it was read", display(last)))
			return
		case read > readCap:
			p.abortExport(ctx, resource, fmt.Errorf("read %d rows of %d counted: the pages do not advance", read, total))
			return
		}
		last = next
		if page.selectAs != "" {
			for _, row := range rows {
				delete(row, page.value)
			}
		}

		// A browser that stops reading (a paused download) would hold its
		// export slot as long as its connection stays open. A deadline
		// that cannot be set is a file that could hang: broken off.
		if err := control.SetWriteDeadline(time.Now().Add(p.exportWriteTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			p.abortExport(ctx, resource, fmt.Errorf("the write deadline: %w", err))
			return
		}

		visible := rows[:0:0]
		for _, row := range rows {
			if p.allow(ctx, Query{Action: ActionView, Resource: resource.slug(), Record: row}) == nil {
				visible = append(visible, row)
			}
		}

		labels := map[string]map[string]string{}
		for _, c := range columnsOut {
			if !c.label {
				continue
			}
			keys := make([]any, 0, len(visible))
			for _, row := range visible {
				keys = append(keys, row[c.field.Name])
			}
			lookup, err := p.labels(ctx, c.field.Relation, keys)
			if err != nil {
				p.abortExport(ctx, resource, err)
				return
			}
			labels[c.field.Name] = lookup
		}

		for _, row := range visible {
			record := make([]string, 0, len(columnsOut))
			for _, c := range columnsOut {
				if c.label {
					record = append(record, neutralise(labels[c.field.Name][display(row[c.field.Name])]))
					continue
				}
				record = append(record, exportCell(resource, c.field, row[c.field.Name]))
			}
			if err := out.Write(record); err != nil {
				return
			}
			sent++
		}
		out.Flush()
		if out.Error() != nil {
			// The browser went away, or did not take the page in time.
			return
		}
		_ = control.Flush()

		if len(rows) < exportPageSize || ctx.Err() != nil {
			break
		}
		if rows, err = p.exportPage(ctx, resource, params, cols, page, bound, last); err != nil {
			p.abortExport(ctx, resource, err)
			return
		}
	}
	out.Flush()
}

// exportBound is the largest key (or rowid) of the rows the export is of,
// nil when there are none.
//
// On SQLite it is MAX(key): a DATETIME text key read as its own column
// comes back as a time and binds back as other text than the row holds,
// while MAX's result is the text itself. Elsewhere it is the last key in
// key order, since PostgreSQL has no max() for a uuid or a bytea.
func (p *Panel) exportBound(ctx Context, r *Resource, params listParams, cols columns, page exportKeyset) (any, error) {
	qb := p.query(r, params, cols)
	if p.sqlite {
		qb = qb.Select("MAX(" + page.column + ") AS " + exportMax)
	} else {
		qb = qb.Select(page.column+" AS "+exportMax).OrderBy(page.column, "DESC").Limit(1)
	}
	result, err := qb.Get(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := scanRows(result)
	result.Close()
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0][exportMax], nil
}

// exportMax is the name the largest key is read under.
const exportMax = "tjo_export_max"

// exportPage reads the page after last (from the start when nil), up to
// bound.
func (p *Panel) exportPage(ctx Context, r *Resource, params listParams, cols columns, page exportKeyset, bound, last any) ([]map[string]any, error) {
	qb := p.query(r, params, cols)
	if page.selectAs != "" {
		qb = qb.Select("*", page.selectAs)
	}
	qb = qb.Where(page.column, "<=", bound)
	if last != nil {
		qb = qb.Where(page.column, ">", last)
	}
	result, err := qb.OrderBy(page.column, "ASC").Limit(exportPageSize).Get(ctx)
	if err != nil {
		return nil, err
	}
	defer result.Close()
	return scanRows(result)
}

// exportKeyset is the column an export pages by, and the name its value
// comes back under.
type exportKeyset struct {
	column, value string
	// selectAs is the extra select that reads it, when it is not a column
	// of the row.
	selectAs string
}

// exportKeyset is the key, except for a time key on SQLite. The driver
// reads a DATETIME column's text as a time and binds it back in its own
// format, which compares as other text than the row holds (an RFC 3339
// "2026-12-19T10:00:00Z" is after "2026-12-19 10:00:00 +0000 UTC"), so
// "key > last" would find the same page again. Such a table is paged by
// its rowid, which comes back exactly as stored; the file is then in
// rowid order. A table WITHOUT ROWID fails on the first page, and the
// export is broken off.
func (p *Panel) exportKeyset(r *Resource) exportKeyset {
	key := r.key()
	if f, ok := r.Field(key); ok && p.sqlite && r.comparedKind(f) == KindTime {
		return exportKeyset{column: "rowid", value: exportRowID, selectAs: "rowid AS " + exportRowID}
	}
	return exportKeyset{column: key, value: key}
}

// exportRowID is the name a SQLite rowid is read under.
const exportRowID = "tjo_export_rowid"

// sameKey reports whether two keys an export read are the same value.
func sameKey(a, b any) bool {
	if at, ok := a.(time.Time); ok {
		bt, ok := b.(time.Time)
		return ok && at.Equal(bt)
	}
	return display(a) == display(b)
}

// refuseExport answers an export that is not made with a page of the
// panel: why, and a link back to the list as it was, since the button
// posted a form and the browser shows whatever comes back.
func (p *Panel) refuseExport(w http.ResponseWriter, r *http.Request, ctx Context, resource *Resource, params listParams, status int, reason string) {
	navigation := p.navFor(ctx)
	back := p.url("r", resource.slug())
	q := params.values()
	q.Del("page")
	if len(q) > 0 {
		back += "?" + q.Encode()
	}
	body := `<div class="note" role="alert">` + template.HTMLEscapeString(reason) + `</div>` +
		`<p><a href="` + template.HTMLEscapeString(back) + `">` + template.HTMLEscapeString(navigation.T("admin.back")) + `</a></p>`
	p.renderStatus(w, r, status, customPage{localised: navigation.localised, Nav: navigation, Title: navigation.T("admin.export"), Body: Content(body)})
}

// abortExport ends an export the database failed in the middle of. The
// file has begun, so this cannot be a 500: the connection is broken off
// instead, and the browser reports a download that failed rather than
// keeping one that looks whole and is not. The error is logged, never sent.
func (p *Panel) abortExport(ctx Context, r *Resource, err error) {
	if ctx.Err() != nil {
		// The browser went away while the page was read: nobody is left
		// to tell, and nothing failed.
		return
	}
	slog.ErrorContext(ctx, "admin: an export failed after it began", "resource", r.slug(), "error", err)
	panic(http.ErrAbortHandler)
}

// labelReadable reports whether this person may read the labels of the
// rows rel points at, the way Panel.labels decides: the configured label
// of a table the panel knows nothing about (not a credential), or the
// label column of a resource they may list and read it on.
func (p *Panel) labelReadable(ctx Context, rel *BelongsTo) bool {
	related, known := p.relatedTo(rel.Resource, rel.Table)
	switch {
	case !known:
		return false
	case related == nil:
		return unregisteredLabel(rel) != rel.Key
	case p.allow(ctx, Query{Action: ActionList, Resource: related.slug()}) != nil:
		return false
	}
	return p.readableLabel(ctx, related, rel) != rel.Key
}

// exportFilename is <slug>-<yyyymmdd>.csv, with anything in the slug that
// is not a letter, a digit, - or _ made a -, so the header needs no
// quoting rules beyond its quotes.
func exportFilename(slug string, day time.Time) string {
	clean := strings.Map(func(c rune) rune {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
			return c
		}
		return '-'
	}, slug)
	return clean + "-" + day.Format("20060102") + ".csv"
}

// exportCell is a value as the file holds it: the database's, never
// Field.Format's (money stays in minor units, which a spreadsheet can add
// up). A time in UTC as RFC 3339, a boolean as true or false, NULL as
// nothing, a number as its digits, and text neutralised.
func exportCell(r *Resource, f Field, v any) string {
	if v == nil {
		return ""
	}
	kind := r.comparedKind(f)
	switch kind {
	case KindTime:
		if at, err := cellTime(v); err == nil && !at.IsZero() {
			return at.UTC().Format(time.RFC3339Nano)
		}
	case KindBool:
		if b, err := cellBool(v); err == nil {
			return strconv.FormatBool(b)
		}
	}
	switch value := v.(type) {
	case int64:
		return strconv.FormatInt(value, 10)
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(value)
	case time.Time:
		return value.UTC().Format(time.RFC3339Nano)
	case string:
		// A number the driver returns as text (MySQL's DECIMAL) is a
		// number, and "-1.50" is not a formula.
		if (kind == KindNumber || kind == KindDecimal) && plainDecimal.MatchString(value) {
			return value
		}
		return neutralise(value)
	}
	return neutralise(display(v))
}

// neutralise keeps a spreadsheet from running text as a formula: a cell
// that starts with =, +, -, @, a tab or a carriage return gets a ' first,
// which a spreadsheet shows as text. "=1+1@example.com" is an address
// mail.ParseAddress accepts, so a customer can put one in an order, and the
// person who opens the export is the one it runs for.
func neutralise(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}
