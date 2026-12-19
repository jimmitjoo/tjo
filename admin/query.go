package admin

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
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
	Filters map[string]string
}

// parseListParams decodes a list request for a person who may read cols.
//
// Sort and filters take only columns in cols.read, and the search reaches
// only the searchable ones among them (columns.search). Checking Hidden alone
// is how a column the authorizer refused stayed a filter, a sort key and a
// search column: ?f_body=a narrowing the list is the body, a letter at a
// time.
func parseListParams(r *Resource, q url.Values, cols columns) listParams {
	p := listParams{
		Page:    1,
		PerPage: r.perPage(atoiOr(q.Get("per_page"), 0)),
		Search:  strings.TrimSpace(textParam(q.Get("q"))),
		Filters: map[string]string{},
	}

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

	// Filters arrive as f_<column>=value, and unknown or unreadable columns
	// are dropped rather than passed through.
	for key, values := range q {
		column, found := strings.CutPrefix(key, "f_")
		if !found || len(values) == 0 {
			continue
		}
		if f, ok := r.Field(column); ok && cols.read[f.Name] && r.filterFits(f, values[0]) {
			p.Filters[f.Name] = values[0]
		}
	}

	return p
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

// filterFits reports whether a filter value is one its column can be
// compared with. "abc" for an integer is no match on SQLite and MySQL and an
// error on PostgreSQL, so it is dropped on all four.
func (r *Resource) filterFits(f Field, v string) bool {
	if textParam(v) == "" {
		return false
	}
	kind := f.Kind
	if kind == KindSelect {
		// A belongs-to or a choice is compared as the column it is stored
		// in.
		kind = r.storedKind(f.Name)
	}
	switch kind {
	case KindNumber:
		_, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return err == nil
	case KindDecimal:
		_, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return err == nil
	case KindTime:
		_, err := cellTime(v)
		return err == nil && strings.TrimSpace(v) != ""
	}
	return true
}

// query builds the list query with the filters applied but no paging, so the
// same conditions can be counted and fetched.
//
// A text filter and the search box are WhereContainsAny: case-insensitive
// on every database, with % and _ taken as text, and ANDed as a group. The
// search used to be Where for its first column and OrWhere for the rest,
// which made "filter AND a LIKE ? OR b LIKE ?" and let every row matching b
// past the filters.
func (p *Panel) query(r *Resource, params listParams, cols columns) *database.QueryBuilder {
	qb := database.NewQueryBuilder(p.db).WithDialect(p.dialect).Table(r.Table)

	for column, value := range params.Filters {
		field, _ := r.Field(column)

		switch field.Kind {
		case KindText, KindLongText, KindEmail, KindURL:
			qb = qb.WhereContainsAny([]string{column}, value)
		case KindBool:
			qb = qb.Where(column, "=", parseBool(value))
		default:
			qb = qb.Where(column, "=", value)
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
