package admin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jimmitjoo/tjo/database"
)

// listParams is a decoded list request.
//
// Every column named here has been matched against the resource's own fields
// before it gets this far. Column names cannot be query parameters, so they are
// the one thing that reaches SQL as text; matching them against a known list is
// what makes ?sort=id;DROP+TABLE a 400 rather than an incident.
type listParams struct {
	Page    int
	PerPage int
	Sort    string
	Desc    bool
	Search  string

	// Filters are the filters the request applies, in the resource's
	// order, and Ignored the ones a value was dropped from.
	Filters []activeFilter
	Ignored []Filter

	// PerPageAsked: the URL chose PerPage, so the links keep it.
	PerPageAsked bool

	// SearchIgnored: the search was too long (MaxTextFilterLength) and is
	// not applied.
	SearchIgnored bool
}

// parseListParams decodes a list request's page, sort and search for a
// person who may read cols. Its filters are listParams' (Panel.listParams).
//
// The sort takes only a column in cols.read, and the search reaches only
// the searchable ones among them (columns.search). Checking Hidden alone
// is how a column the authorizer refused stayed a filter, a sort key and a
// search column: ?f_body=a narrowing the list is the body, a letter at a
// time.
func parseListParams(r *Resource, q url.Values, cols columns) listParams {
	p := listParams{
		Page:    1,
		PerPage: r.perPage(atoiOr(q.Get("per_page"), 0)),
		Search:  strings.TrimSpace(textParam(q.Get("q"))),
	}
	if utf8.RuneCountInString(p.Search) > MaxTextFilterLength {
		p.Search, p.SearchIgnored = "", true
	}
	p.PerPageAsked = p.PerPage != r.perPage(0)

	if n := atoiOr(q.Get("page"), 1); n > 0 {
		p.Page = n
	}

	// Sort: only a column this resource actually has, that may be read.
	if sort := q.Get("sort"); sort != "" {
		if f, ok := r.Field(sort); ok && cols.read[f.Name] {
			p.Sort = f.Name
		}
	}
	if p.Sort == "" && r.DefaultSort != "" && (cols.read[r.DefaultSort] || r.DefaultSort == r.key()) {
		p.Sort = r.DefaultSort
	}
	if p.Sort == "" {
		p.Sort = r.key()
		p.Desc = r.DefaultDesc || q.Get("dir") == ""
	}
	if dir := q.Get("dir"); dir != "" {
		p.Desc = strings.EqualFold(dir, "desc")
	}

	return p
}

// listParams decodes a list request for a person who may read cols: its
// page, sort and search, and the filters among those this person may use
// (filtersFor). The list, its links and the export all read one.
func (p *Panel) listParams(ctx Context, r *Resource, q url.Values, cols columns) listParams {
	params := parseListParams(r, q, cols)
	params.Filters, params.Ignored = r.parseFilters(q, p.filtersFor(ctx, r, cols), p.location)
	return params
}

// values are the list's parameters as its links carry them, canonical:
// the search, the sort, the page and the filters.
func (l listParams) values() url.Values {
	q := url.Values{}
	if l.Search != "" {
		q.Set("q", l.Search)
	}
	if l.Sort != "" {
		q.Set("sort", l.Sort)
		if l.Desc {
			q.Set("dir", "desc")
		}
	}
	if l.Page > 1 {
		q.Set("page", strconv.Itoa(l.Page))
	}
	if l.PerPageAsked {
		q.Set("per_page", strconv.Itoa(l.PerPage))
	}
	for _, f := range l.Filters {
		f.values(q)
	}
	return q
}

// textParam is a search or filter value, or "" for one no database column
// can hold as text: a NUL byte or invalid UTF-8, which PostgreSQL refuses in
// a text parameter, and which made a 500 of a hand-edited URL. Dropped, like
// a filter on a column the resource does not have.
func textParam(v string) string {
	if strings.IndexByte(v, 0) >= 0 || !utf8.ValidString(v) {
		return ""
	}
	return v
}

// filterValue is a filter value as its column is compared with, or false
// for one it cannot be: "abc" for an integer is no match on SQLite and MySQL
// and an error on PostgreSQL, so it is dropped on all four. Go's own
// parsers are not the test, because they accept more than PostgreSQL does
// (1_0, 0x1p2, NaN, Inf); a number is a plain decimal, and is bound as a
// number, a time as a time.
func (r *Resource) filterValue(f Field, v string) (any, bool) {
	if textParam(v) == "" {
		return nil, false
	}
	kind := f.Kind
	if kind == KindSelect {
		// A belongs-to or a choice is compared as the column it is stored
		// in.
		kind = r.storedKind(f.Name)
	}
	trimmed := strings.TrimSpace(v)
	switch kind {
	case KindNumber:
		n, err := strconv.ParseInt(trimmed, 10, 64)
		return n, err == nil
	case KindDecimal:
		if !plainDecimal.MatchString(trimmed) {
			return nil, false
		}
		x, err := strconv.ParseFloat(trimmed, 64)
		return x, err == nil
	case KindBool:
		switch strings.ToLower(trimmed) {
		case "1", "true", "yes", "on":
			return true, true
		case "0", "false", "no", "off":
			return false, true
		}
		return nil, false
	case KindTime:
		if trimmed == "" {
			return nil, false
		}
		at, err := cellTime(trimmed)
		return at, err == nil
	}
	return v, true
}

// plainDecimal is a number as every database reads one: digits, a point, an
// exponent.
var plainDecimal = regexp.MustCompile(`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]+)?$`)

// query builds the list query with the filters applied but no paging, so the
// same conditions can be counted, fetched and exported.
//
// A contains filter and the search box are WhereContainsAny:
// case-insensitive on every database, with %, _ and ! taken as text, and
// ANDed as a group. The search used to be Where for its first column and
// OrWhere for the rest, which made "filter AND a LIKE ? OR b LIKE ?" and let
// every row matching b past the filters. Every value is bound: a choice or
// a relation as an IN list, a boolean as a bool, a range's bounds as the
// column's type (timeArg for a time). A whole number is a sqlarg.BigInt,
// which PostgreSQL compares with an INT column even past its range (#305).
func (p *Panel) query(r *Resource, params listParams, cols columns) *database.QueryBuilder {
	qb := database.NewQueryBuilder(p.db).WithDialect(p.dialect).Table(r.Table)

	for _, f := range params.Filters {
		column := f.Field
		switch f.Kind {
		case FilterContains:
			qb = qb.WhereContainsAny([]string{column}, f.Values[0])
		case FilterBool:
			qb = qb.Where(column, "=", f.in[0])
		case FilterChoice, FilterRelation:
			in := make([]any, len(f.in))
			for i, v := range f.in {
				in[i] = p.bindArg(v)
			}
			qb = qb.WhereIn(column, in)
		case FilterRange:
			if f.lo != nil {
				qb = qb.Where(column, ">=", p.bindArg(f.lo))
			}
			if f.hi != nil {
				op := "<="
				if f.hiOpen {
					op = "<"
				}
				qb = qb.Where(column, op, p.bindArg(f.hi))
			}
		}
	}

	if params.Search != "" {
		var names []string
		for _, f := range cols.search(r) {
			names = append(names, f.Name)
		}
		// No readable searchable column matches nothing: a search box the
		// person was not shown is not a way to list everything either.
		qb = qb.WhereContainsAny(names, params.Search)
	}

	return qb
}

// list fetches one page and the total.
func (p *Panel) list(ctx context.Context, r *Resource, params listParams, cols columns) (rows []map[string]any, total int64, err error) {
	total, err = p.query(r, params, cols).Count(ctx)
	if err != nil {
		return nil, 0, err
	}

	direction := "ASC"
	if params.Desc {
		direction = "DESC"
	}

	result, err := p.query(r, params, cols).
		OrderBy(params.Sort, direction).
		Paginate(params.Page, params.PerPage).
		Get(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer result.Close()

	rows, err = scanRows(result)
	return rows, total, err
}

// find returns one record, or (nil, nil) when there is none.
func (p *Panel) find(ctx context.Context, r *Resource, id string) (map[string]any, error) {
	result, err := database.NewQueryBuilder(p.db).WithDialect(p.dialect).
		Table(r.Table).Where(r.key(), "=", id).Limit(1).Get(ctx)
	if err != nil {
		return nil, err
	}
	defer result.Close()

	rows, err := scanRows(result)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

// load finds the record id names, with its key as the database holds it,
// or answers the request itself and returns ok false.
//
// A database finds a record under more than one spelling of its key ("02",
// " 2" and "+2" are 2 to an integer column, and MySQL reads "2abc" as 2), so
// what the panel does to the record afterwards uses key, never id: the audit
// trail files the entry where the record's history looks, a redirect goes to
// the record's own URL, and a bulk that selected one record twice runs it
// once.
//
// No such record is 404, and so is an id the database refused to read as a
// key ("abc" for an integer key on PostgreSQL), logged as a warning. Any
// other error is the database failing, which is not a record that does not
// exist: a 500, logged, without the database's words.
func (p *Panel) load(w http.ResponseWriter, ctx context.Context, r *Resource, id string) (record map[string]any, key string, ok bool) {
	record, err := p.find(ctx, r, id)
	switch {
	case err != nil && unreadableKey(err):
		slog.WarnContext(ctx, "admin: a key the database cannot read, answered as not found", "resource", r.slug(), "error", err)
		p.deny(w, nil)
		return nil, "", false
	case err != nil:
		p.serverError(w, ctx, r, err)
		return nil, "", false
	case record == nil:
		p.deny(w, nil)
		return nil, "", false
	}
	key = id
	if v, present := record[r.key()]; present && v != nil {
		key = display(v)
	}
	return record, key, true
}

// keyedNew is the record keyed "new" in r, and its key, when the person
// may view it. A resource keyed by a whole number is not asked: PostgreSQL
// refuses "new" as an integer, and MySQL and MariaDB compare it as 0. A
// lookup that fails otherwise is answered with a 500, and failed is true.
func (p *Panel) keyedNew(w http.ResponseWriter, ctx Context, r *Resource) (record map[string]any, key string, failed bool) {
	if f, ok := r.Field(r.key()); ok && r.comparedKind(f) == KindNumber {
		return nil, "", false
	}
	record, err := p.find(ctx, r, "new")
	switch {
	case err != nil && unreadableKey(err):
		return nil, "", false
	case err != nil:
		p.serverError(w, ctx, r, err)
		return nil, "", true
	case record == nil:
		return nil, "", false
	}
	if p.allow(ctx, Query{Action: ActionView, Resource: r.slug(), Record: record}) != nil {
		return nil, "", false
	}
	key = "new"
	if v, present := record[r.key()]; present && v != nil {
		key = display(v)
	}
	return record, key, false
}

// mayCreate answers a create form the person may not open, and reports
// whether they may.
func (p *Panel) mayCreate(w http.ResponseWriter, ctx Context, r *Resource) bool {
	if r.ReadOnly {
		p.deny(w, nil)
		return false
	}
	if err := p.allow(ctx, Query{Action: ActionCreate, Resource: r.slug()}); err != nil {
		p.deny(w, err)
		return false
	}
	return true
}

// unreadableKey reports whether err is the database refusing the key
// itself rather than failing: invalid input or a value out of range for the
// key's type (SQLSTATE 22P02, 22003, 22007 and 22008, which PostgreSQL
// raises). MySQL, MariaDB and SQLite compare any key without an error.
func unreadableKey(err error) bool {
	var coded interface{ SQLState() string }
	if !errors.As(err, &coded) {
		return false
	}
	switch coded.SQLState() {
	case "22P02", "22003", "22007", "22008":
		return true
	}
	return false
}

// serverError answers a database that failed with a plain 500, and logs
// the error, which can carry a query or a row's data and is never shown.
func (p *Panel) serverError(w http.ResponseWriter, ctx context.Context, r *Resource, err error) {
	slog.ErrorContext(ctx, "admin: the database failed", "resource", r.slug(), "error", err)
	http.Error(w, "500 internal server error", http.StatusInternalServerError)
}

// scanRows turns a result set into maps, which is what a panel that does not
// know its tables at compile time has to work with.
func scanRows(rows *sql.Rows) ([]map[string]any, error) {
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	var out []map[string]any

	for rows.Next() {
		cells := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range cells {
			pointers[i] = &cells[i]
		}

		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}

		record := make(map[string]any, len(columns))
		for i, column := range columns {
			record[column] = normalise(cells[i])
		}
		out = append(out, record)
	}

	return out, rows.Err()
}

// normalise turns driver types into ones a template can render.
//
// []byte in particular: every string column comes back as bytes from some
// drivers and as a string from others, and a template printing the first
// renders "[104 101 108 108 111]".
func normalise(v any) any {
	switch value := v.(type) {
	case []byte:
		return string(value)
	default:
		return v
	}
}

// display renders a cell as text.
func display(v any) string {
	switch value := v.(type) {
	case nil:
		return ""
	case string:
		return value
	case []byte:
		return string(value)
	case time.Time:
		return value.Format("2006-01-02 15:04")
	case bool:
		if value {
			return "yes"
		}
		return "no"
	default:
		return fmt.Sprint(value)
	}
}

func atoiOr(s string, fallback int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return fallback
}

func parseBool(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
