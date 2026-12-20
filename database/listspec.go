package database

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// DefaultMaxPerPage is used as the per_page cap when a client sends
	// per_page and ListSpec.MaxPerPage is zero.
	DefaultMaxPerPage = 100

	// DefaultPerPage is used when ListSpec.MaxPerPage is set and neither the
	// caller nor the spec sets DefaultPerPage.
	DefaultPerPage = 20

	// DefaultMaxInValues caps how many repeated values an In filter accepts,
	// keeping bound-parameter counts bounded across all SQL engines.
	DefaultMaxInValues = 100
)

// ErrInvalidListParam is wrapped by *ListSpecError whenever a client sends an
// unlisted sort/filter key, a malformed value, or an out-of-range page size.
var ErrInvalidListParam = errors.New("database: invalid list parameter")

// ListSpecError reports a rejected query-string parameter from ListSpec.Apply.
// Message is safe to return to HTTP clients and never echoes unlisted schema
// column names.
type ListSpecError struct {
	Param   string
	Message string
}

func (e *ListSpecError) Error() string {
	if e.Param == "" {
		return "database: " + e.Message
	}
	return fmt.Sprintf("database: invalid list parameter %q: %s", e.Param, e.Message)
}

func (e *ListSpecError) Unwrap() error { return ErrInvalidListParam }

// HTTPProblem lets api.Handle turn *ListSpecError into a 400 Bad Request
// problem response without api importing database.
func (e *ListSpecError) HTTPProblem() (status int, code, message string) {
	return 400, "INVALID_LIST_PARAM", e.Message
}

type filterKind int

const (
	filterEq filterKind = iota + 1
	filterIn
	filterRangeInt
	filterRangeFloat
	filterRangeTime
	filterPrefix
	filterContains
	filterBool
	filterInt
)

// Filter declares how an allowlisted query-string parameter is parsed and
// applied to a SQL column.
type Filter struct {
	kind      filterKind
	column    string
	allowed   []string
	maxValues int
}

var (
	// Eq matches column = ? from a single query parameter value.
	Eq = Filter{kind: filterEq}

	// In matches column IN (?, ...) from repeated query parameters (for example
	// ?status=paid&status=pending). Values are not split on commas and are
	// capped at DefaultMaxInValues unless overridden with In.Max(n).
	In = Filter{kind: filterIn, maxValues: DefaultMaxInValues}

	// RangeInt matches column >= ? (<key>_min) and/or column <= ? (<key>_max)
	// parsed strictly as base-10 int64.
	RangeInt = Filter{kind: filterRangeInt}

	// Range is an alias for RangeInt (the common case for integer amounts,
	// counts, and minor-unit money columns). Use RangeFloat or RangeTime for
	// floating-point or timestamp columns.
	Range = RangeInt

	// RangeFloat matches column >= ? (<key>_min) and/or column <= ? (<key>_max)
	// parsed strictly as plain decimal numbers (rejecting NaN, Inf, hex).
	RangeFloat = Filter{kind: filterRangeFloat}

	// RangeTime matches column >= ? (<key>_min) and/or column <= ? (<key>_max)
	// parsed strictly as RFC 3339 timestamps or YYYY-MM-DD UTC dates.
	RangeTime = Filter{kind: filterRangeTime}

	// Prefix matches column LIKE ? ESCAPE '!' with escaped prefix + "%".
	// Case sensitivity follows the database collation (case-sensitive on
	// PostgreSQL and non-ASCII SQLite, case-insensitive on MySQL default _ci).
	Prefix = Filter{kind: filterPrefix}

	// Contains matches column LIKE ? ESCAPE '!' with "%" + escaped value + "%".
	// Case sensitivity follows the database collation.
	Contains = Filter{kind: filterContains}

	// Bool matches column = ? parsed strictly from true, false, 1, or 0.
	Bool = Filter{kind: filterBool}

	// Int matches column = ? parsed strictly as a base-10 int64.
	Int = Filter{kind: filterInt}
)

// OneOf returns an Eq filter that rejects values outside values with
// *ListSpecError.
func OneOf(values ...string) Filter {
	return Filter{
		kind:    filterEq,
		allowed: slices.Clone(values),
	}
}

// Column maps a filter's query-string key to a specific SQL column name (for
// example "orders.status" on a joined query).
func (f Filter) Column(col string) Filter {
	f.column = col
	return f
}

// Max sets the maximum number of repeated values accepted by an In filter.
func (f Filter) Max(n int) Filter {
	f.maxValues = n
	return f
}

func (f Filter) isRange() bool {
	return f.kind == filterRangeInt || f.kind == filterRangeFloat || f.kind == filterRangeTime
}

// ListSpec declares the allowlisted sort columns, filter parameters, default
// ordering, and pagination bounds for a list query.
type ListSpec struct {
	// Sort lists the query-string column names clients may pass in ?sort=.
	Sort []string

	// SortColumns optionally maps a public sort key (present in Sort or as a
	// key here) to a qualified SQL column such as "orders.created_at".
	SortColumns map[string]string

	// Filters maps public query-string filter names to Filter rules.
	// Range filters consume <key>_min and <key>_max.
	Filters map[string]Filter

	// Default is the fallback sort expression when ?sort is absent or empty
	// (for example "-created_at,id" for stable pagination).
	Default string

	// DefaultPerPage is applied when per_page is absent and pagination is
	// active. Defaults to DefaultPerPage (20) when MaxPerPage > 0.
	DefaultPerPage int

	// MaxPerPage caps per_page. Requests above MaxPerPage fail with
	// *ListSpecError (400). When zero and per_page is supplied,
	// DefaultMaxPerPage (100) is enforced.
	MaxPerPage int

	// Ignore lists extra query-string keys that Apply leaves untouched (for
	// example "cursor", "_", or prefix patterns ending with "*" like "utm_*").
	Ignore []string
}

var plainDecimalRe = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)

// Apply validates q against s and returns a cloned QueryBuilder with the
// parenthesized filter group, ORDER BY, and pagination (LIMIT/OFFSET) applied.
// qb is never mutated.
func (s ListSpec) Apply(qb *QueryBuilder, q url.Values) (*QueryBuilder, error) {
	return s.apply(qb, q, true)
}

// ApplyFilters validates q against s and returns a cloned QueryBuilder with
// only the parenthesized filter group applied (no ORDER BY, LIMIT, or OFFSET),
// so Count(ctx) works on PostgreSQL and other strict SQL engines. qb is never
// mutated.
func (s ListSpec) ApplyFilters(qb *QueryBuilder, q url.Values) (*QueryBuilder, error) {
	return s.apply(qb, q, false)
}

func (s ListSpec) apply(qb *QueryBuilder, q url.Values, sortAndPaginate bool) (*QueryBuilder, error) {
	if qb == nil {
		return nil, errors.New("database: ListSpec.Apply requires a non-nil QueryBuilder")
	}

	sortMap, filterKeys, err := s.compileSpec()
	if err != nil {
		return nil, err
	}

	// 1. Fail closed on any unrecognized query-string key (sorted for determinism).
	qKeys := make([]string, 0, len(q))
	for k := range q {
		qKeys = append(qKeys, k)
	}
	slices.Sort(qKeys)
	for _, k := range qKeys {
		if k == "sort" || k == "page" || k == "per_page" || filterKeys[k] || s.isIgnored(k) {
			continue
		}
		return nil, &ListSpecError{Param: k, Message: "unsupported query parameter"}
	}

	// 2. Parse filters in deterministic key order.
	filterNames := make([]string, 0, len(s.Filters))
	for name := range s.Filters {
		filterNames = append(filterNames, name)
	}
	slices.Sort(filterNames)

	var clauses []string
	var params []interface{}
	for _, name := range filterNames {
		f := s.Filters[name]
		col := name
		if f.column != "" {
			col = f.column
		}
		c, p, err := buildFilterClause(name, col, f, q)
		if err != nil {
			return nil, err
		}
		clauses = append(clauses, c...)
		params = append(params, p...)
	}

	// 3. Parse sort (or spec.Default).
	orders, err := s.parseSort(q, sortMap)
	if err != nil {
		return nil, err
	}

	// 4. Validate pagination parameters (always validated even for ApplyFilters).
	page, perPage, applyPage, err := s.parsePagination(q)
	if err != nil {
		return nil, err
	}

	out := qb.clone()
	if len(clauses) > 0 {
		// Append as one parenthesized requiredCond so caller OrWhere chains
		// cannot widen ListSpec filters, and WithTenancy / Require stay ANDed
		// outside every filter predicate (#395).
		out.requiredConds = append(out.requiredConds, whereCondition{
			logic:  "AND",
			raw:    "(" + strings.Join(clauses, " AND ") + ")",
			params: params,
		})
	}
	if sortAndPaginate {
		for _, ord := range orders {
			out.OrderBy(ord.column, ord.dir)
		}
		if applyPage {
			out.Paginate(page, perPage)
		}
	}
	return out, nil
}

func (s ListSpec) compileSpec() (map[string]string, map[string]bool, error) {
	sortMap := make(map[string]string, len(s.Sort)+len(s.SortColumns))
	for _, col := range s.Sort {
		if !isValidIdentifier(col) {
			return nil, nil, fmt.Errorf("database: ListSpec has invalid Sort column %q", col)
		}
		sortMap[col] = col
	}
	for key, col := range s.SortColumns {
		if key == "" || !isValidIdentifier(col) {
			return nil, nil, fmt.Errorf("database: ListSpec has invalid SortColumns entry %q -> %q", key, col)
		}
		sortMap[key] = col
	}

	if strings.TrimSpace(s.Default) != "" {
		for _, tok := range strings.Split(s.Default, ",") {
			col, _, ok := parseSortToken(tok)
			if !ok {
				return nil, nil, fmt.Errorf("database: ListSpec has invalid Default sort %q", s.Default)
			}
			target := col
			if mapped, exists := sortMap[col]; exists {
				target = mapped
			}
			if !isValidIdentifier(target) {
				return nil, nil, fmt.Errorf("database: ListSpec Default sort column %q is not a valid identifier", target)
			}
		}
	}

	filterKeys := make(map[string]bool, len(s.Filters)*2)
	names := make([]string, 0, len(s.Filters))
	for name := range s.Filters {
		names = append(names, name)
	}
	slices.Sort(names)

	for _, name := range names {
		f := s.Filters[name]
		if f.kind == 0 {
			return nil, nil, fmt.Errorf("database: ListSpec filter %q has zero Filter kind", name)
		}
		if name == "sort" || name == "page" || name == "per_page" {
			return nil, nil, fmt.Errorf("database: ListSpec filter %q collides with reserved parameter", name)
		}
		col := name
		if f.column != "" {
			col = f.column
		}
		if !isValidIdentifier(col) {
			return nil, nil, fmt.Errorf("database: ListSpec filter %q has invalid SQL column %q", name, col)
		}
		if f.isRange() {
			minKey := name + "_min"
			maxKey := name + "_max"
			if filterKeys[minKey] || filterKeys[maxKey] {
				return nil, nil, fmt.Errorf("database: ListSpec range filter %q collides with another filter key", name)
			}
			filterKeys[minKey] = true
			filterKeys[maxKey] = true
		} else {
			if filterKeys[name] {
				return nil, nil, fmt.Errorf("database: ListSpec filter %q collides with a range filter key", name)
			}
			filterKeys[name] = true
		}
	}

	return sortMap, filterKeys, nil
}

func (s ListSpec) isIgnored(key string) bool {
	for _, pat := range s.Ignore {
		if strings.HasSuffix(pat, "*") {
			if strings.HasPrefix(key, strings.TrimSuffix(pat, "*")) {
				return true
			}
		} else if key == pat {
			return true
		}
	}
	return false
}

type sortOrder struct {
	column string
	dir    string
}

func (s ListSpec) parseSort(q url.Values, sortMap map[string]string) ([]sortOrder, error) {
	vals, has := q["sort"]
	if has && len(vals) > 1 {
		return nil, &ListSpecError{Param: "sort", Message: "sort must not be repeated"}
	}
	raw := ""
	if has {
		raw = strings.TrimSpace(vals[0])
	}
	if raw == "" {
		if strings.TrimSpace(s.Default) == "" {
			return nil, nil
		}
		return s.parseDefaultSort(sortMap), nil
	}

	parts := strings.Split(raw, ",")
	orders := make([]sortOrder, 0, len(parts))
	for _, part := range parts {
		key, dir, ok := parseSortToken(part)
		if !ok {
			return nil, &ListSpecError{Param: "sort", Message: "invalid sort expression"}
		}
		col, allowed := sortMap[key]
		if !allowed {
			return nil, &ListSpecError{Param: "sort", Message: "unsupported sort field"}
		}
		orders = append(orders, sortOrder{column: col, dir: dir})
	}
	return orders, nil
}

func (s ListSpec) parseDefaultSort(sortMap map[string]string) []sortOrder {
	parts := strings.Split(s.Default, ",")
	orders := make([]sortOrder, 0, len(parts))
	for _, part := range parts {
		key, dir, ok := parseSortToken(part)
		if !ok {
			continue
		}
		col := key
		if mapped, exists := sortMap[key]; exists {
			col = mapped
		}
		orders = append(orders, sortOrder{column: col, dir: dir})
	}
	return orders
}

func parseSortToken(tok string) (col, dir string, ok bool) {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return "", "", false
	}
	dir = "ASC"
	switch tok[0] {
	case '-':
		dir = "DESC"
		tok = tok[1:]
	case '+':
		tok = tok[1:]
	}
	if tok == "" || strings.ContainsAny(tok, " \t\r\n") {
		return "", "", false
	}
	return tok, dir, true
}

func (s ListSpec) parsePagination(q url.Values) (page, perPage int, active bool, err error) {
	pageVals, hasPage := q["page"]
	perVals, hasPer := q["per_page"]

	maxPer := s.MaxPerPage
	if maxPer <= 0 {
		maxPer = DefaultMaxPerPage
	}
	defPer := s.DefaultPerPage
	if defPer <= 0 {
		if s.MaxPerPage > 0 {
			defPer = min(DefaultPerPage, maxPer)
		} else {
			defPer = DefaultPerPage
		}
	}
	if defPer > maxPer {
		defPer = maxPer
	}

	page = 1
	perPage = defPer
	active = hasPage || hasPer || s.DefaultPerPage > 0 || s.MaxPerPage > 0

	if hasPage {
		if len(pageVals) > 1 {
			return 0, 0, false, &ListSpecError{Param: "page", Message: "page must not be repeated"}
		}
		if v := strings.TrimSpace(pageVals[0]); v != "" {
			n, perr := strconv.Atoi(v)
			if perr != nil || n < 1 {
				return 0, 0, false, &ListSpecError{Param: "page", Message: "page must be a positive integer"}
			}
			page = n
		}
	}

	if hasPer {
		if len(perVals) > 1 {
			return 0, 0, false, &ListSpecError{Param: "per_page", Message: "per_page must not be repeated"}
		}
		if v := strings.TrimSpace(perVals[0]); v != "" {
			n, perr := strconv.Atoi(v)
			if perr != nil || n < 1 {
				return 0, 0, false, &ListSpecError{Param: "per_page", Message: "per_page must be a positive integer"}
			}
			if n > maxPer {
				return 0, 0, false, &ListSpecError{
					Param:   "per_page",
					Message: fmt.Sprintf("per_page must be at most %d", maxPer),
				}
			}
			perPage = n
		}
	}

	return page, perPage, active, nil
}

func buildFilterClause(name, col string, f Filter, q url.Values) ([]string, []interface{}, error) {
	if f.isRange() {
		return buildRangeClause(name, col, f.kind, q)
	}

	vals, exists := q[name]
	if !exists {
		return nil, nil, nil
	}

	if f.kind == filterIn {
		return buildInClause(name, col, f, vals)
	}

	if len(vals) > 1 {
		return nil, nil, &ListSpecError{Param: name, Message: "parameter must not be repeated"}
	}
	raw := vals[0]
	if raw == "" {
		return nil, nil, nil
	}
	if err := checkTextValue(name, raw); err != nil {
		return nil, nil, err
	}

	switch f.kind {
	case filterEq:
		if len(f.allowed) > 0 && !slices.Contains(f.allowed, raw) {
			return nil, nil, &ListSpecError{Param: name, Message: "value is not allowed"}
		}
		return []string{col + " = ?"}, []interface{}{raw}, nil

	case filterPrefix:
		return []string{col + " LIKE ? ESCAPE '!'"}, []interface{}{escapeLikeValue(raw) + "%"}, nil

	case filterContains:
		return []string{col + " LIKE ? ESCAPE '!'"}, []interface{}{"%" + escapeLikeValue(raw) + "%"}, nil

	case filterBool:
		b, ok := parseStrictBool(raw)
		if !ok {
			return nil, nil, &ListSpecError{Param: name, Message: "value must be true or false"}
		}
		return []string{col + " = ?"}, []interface{}{b}, nil

	case filterInt:
		n, err := parseStrictInt(raw)
		if err != nil {
			return nil, nil, &ListSpecError{Param: name, Message: "value must be an integer"}
		}
		return []string{col + " = ?"}, []interface{}{n}, nil
	}

	return nil, nil, &ListSpecError{Param: name, Message: "unsupported filter"}
}

func buildInClause(name, col string, f Filter, vals []string) ([]string, []interface{}, error) {
	capLimit := f.maxValues
	if capLimit <= 0 {
		capLimit = DefaultMaxInValues
	}
	var cleaned []interface{}
	for _, v := range vals {
		if v == "" {
			continue
		}
		if err := checkTextValue(name, v); err != nil {
			return nil, nil, err
		}
		cleaned = append(cleaned, v)
	}
	if len(cleaned) == 0 {
		return nil, nil, nil
	}
	if len(cleaned) > capLimit {
		return nil, nil, &ListSpecError{
			Param:   name,
			Message: fmt.Sprintf("at most %d values are allowed", capLimit),
		}
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(cleaned)), ", ")
	return []string{fmt.Sprintf("%s IN (%s)", col, placeholders)}, cleaned, nil
}

func buildRangeClause(name, col string, kind filterKind, q url.Values) ([]string, []interface{}, error) {
	minKey := name + "_min"
	maxKey := name + "_max"

	minRaw, hasMin, err := singleOptionalParam(q, minKey)
	if err != nil {
		return nil, nil, err
	}
	maxRaw, hasMax, err := singleOptionalParam(q, maxKey)
	if err != nil {
		return nil, nil, err
	}
	if !hasMin && !hasMax {
		return nil, nil, nil
	}

	var clauses []string
	var params []interface{}

	switch kind {
	case filterRangeInt:
		var minV, maxV int64
		if hasMin {
			minV, err = parseStrictInt(minRaw)
			if err != nil {
				return nil, nil, &ListSpecError{Param: minKey, Message: "value must be an integer"}
			}
			clauses = append(clauses, col+" >= ?")
			params = append(params, minV)
		}
		if hasMax {
			maxV, err = parseStrictInt(maxRaw)
			if err != nil {
				return nil, nil, &ListSpecError{Param: maxKey, Message: "value must be an integer"}
			}
			clauses = append(clauses, col+" <= ?")
			params = append(params, maxV)
		}
		if hasMin && hasMax && minV > maxV {
			return nil, nil, &ListSpecError{Param: minKey, Message: "minimum must not exceed maximum"}
		}

	case filterRangeFloat:
		var minV, maxV float64
		if hasMin {
			minV, err = parseStrictFloat(minRaw)
			if err != nil {
				return nil, nil, &ListSpecError{Param: minKey, Message: "value must be a decimal number"}
			}
			clauses = append(clauses, col+" >= ?")
			params = append(params, minV)
		}
		if hasMax {
			maxV, err = parseStrictFloat(maxRaw)
			if err != nil {
				return nil, nil, &ListSpecError{Param: maxKey, Message: "value must be a decimal number"}
			}
			clauses = append(clauses, col+" <= ?")
			params = append(params, maxV)
		}
		if hasMin && hasMax && minV > maxV {
			return nil, nil, &ListSpecError{Param: minKey, Message: "minimum must not exceed maximum"}
		}

	case filterRangeTime:
		var minV, maxV time.Time
		if hasMin {
			minV, err = parseStrictTime(minRaw, false)
			if err != nil {
				return nil, nil, &ListSpecError{Param: minKey, Message: "value must be an RFC 3339 timestamp or YYYY-MM-DD date"}
			}
			clauses = append(clauses, col+" >= ?")
			params = append(params, minV)
		}
		if hasMax {
			maxV, err = parseStrictTime(maxRaw, true)
			if err != nil {
				return nil, nil, &ListSpecError{Param: maxKey, Message: "value must be an RFC 3339 timestamp or YYYY-MM-DD date"}
			}
			clauses = append(clauses, col+" <= ?")
			params = append(params, maxV)
		}
		if hasMin && hasMax && minV.After(maxV) {
			return nil, nil, &ListSpecError{Param: minKey, Message: "minimum must not be after maximum"}
		}
	}

	return clauses, params, nil
}

func singleOptionalParam(q url.Values, key string) (string, bool, error) {
	vals, ok := q[key]
	if !ok {
		return "", false, nil
	}
	if len(vals) > 1 {
		return "", false, &ListSpecError{Param: key, Message: "parameter must not be repeated"}
	}
	v := strings.TrimSpace(vals[0])
	if v == "" {
		return "", false, nil
	}
	if err := checkTextValue(key, v); err != nil {
		return "", false, err
	}
	return v, true, nil
}

func checkTextValue(param, v string) error {
	if strings.IndexByte(v, 0) >= 0 || !utf8.ValidString(v) {
		return &ListSpecError{Param: param, Message: "value must be valid UTF-8 without NUL bytes"}
	}
	return nil
}

func parseStrictInt(s string) (int64, error) {
	if strings.ContainsRune(s, '_') {
		return 0, errors.New("underscores not allowed")
	}
	return strconv.ParseInt(s, 10, 64)
}

func parseStrictFloat(s string) (float64, error) {
	if !plainDecimalRe.MatchString(s) {
		return 0, errors.New("not a plain decimal")
	}
	return strconv.ParseFloat(s, 64)
}

func parseStrictBool(s string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "1":
		return true, true
	case "false", "0":
		return false, true
	default:
		return false, false
	}
}

func parseStrictTime(s string, endOfDay bool) (time.Time, error) {
	if len(s) == len("2006-01-02") {
		t, err := time.Parse("2006-01-02", s)
		if err != nil {
			return time.Time{}, err
		}
		if endOfDay {
			return t.UTC().Add(24*time.Hour - time.Nanosecond), nil
		}
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, errors.New("invalid time")
}

func escapeLikeValue(s string) string {
	r := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")
	return r.Replace(s)
}
