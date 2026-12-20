package admin

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jimmitjoo/tjo/internal/sqlarg"
)

// FilterKind is how a list filter matches its column.
type FilterKind string

const (
	// FilterContains keeps the rows whose column contains the text, in any
	// letter case: ?f_email=ada. For text columns.
	FilterContains FilterKind = "contains"

	// FilterChoice keeps the rows whose column is one of the values:
	// ?f_status=paid&f_status=fulfilled. The values are the filter's
	// Choices, or the column's; any other is dropped.
	FilterChoice FilterKind = "choice"

	// FilterRelation keeps the rows whose belongs-to column is one of the
	// keys: ?f_customer_id=7.
	FilterRelation FilterKind = "relation"

	// FilterBool keeps the rows whose boolean column is true or false:
	// ?f_published=1 or 0.
	FilterBool FilterKind = "bool"

	// FilterRange keeps the rows whose number or time is between two
	// bounds, both included: ?f_total.from=100&f_total.to=500. A date's
	// "to" is the whole of that day in Config.Location, and a time's the
	// whole of its minute or second. ?f_total=100 is from and to at once.
	FilterRange FilterKind = "range"
)

// Filter is one of a list's filters: a column, and how it is matched.
type Filter struct {
	// Field is the column.
	Field string

	// Kind is how it is matched. Empty derives it from the column, as a
	// resource without Filters does for each of its list's columns.
	Kind FilterKind

	// Label is what the filter is called. Empty is the column's label.
	Label string

	// Choices are what a FilterChoice offers. Empty is the column's own
	// (a choices= tag, or Field.Choices).
	Choices []Choice
}

// MaxFilterValues is how many values one choice or relation filter takes.
// The rest are dropped, and the list says so: a list of keys is an IN in
// the query, and a URL is not a way to send a database ten thousand of
// them.
const MaxFilterValues = 50

// MaxTextFilterLength is the longest contains filter or search, in
// characters. A longer one is ignored, with the notice: no screen needs
// one, and SQLite refuses a LIKE pattern past 50 000 bytes.
const MaxTextFilterLength = 200

// filterKind is the kind a column gets when nobody chose one, or "" for
// none: a belongs-to is a relation, a column with choices a choice, a
// boolean a bool, a number or a time a range, and text contains. The key is
// no filter (it is the record's screen), and nor is a file.
func (r *Resource) filterKind(f Field) FilterKind {
	switch {
	case f.PrimaryKey || f.Kind == KindFile:
		return ""
	case f.Relation != nil:
		return FilterRelation
	case len(f.Choices) > 0:
		return FilterChoice
	}
	switch r.comparedKind(f) {
	case KindBool:
		return FilterBool
	case KindNumber, KindDecimal, KindTime:
		return FilterRange
	case KindText, KindLongText, KindEmail, KindURL:
		return FilterContains
	}
	return ""
}

// comparedKind is the kind a column is compared as: a select (a choice or
// a belongs-to) as the column it is stored in.
func (r *Resource) comparedKind(f Field) FieldKind {
	if f.Kind == KindSelect {
		return r.storedKind(f.Name)
	}
	return f.Kind
}

// filters are the resource's filters, each with its kind and choices
// filled in: Filters as configured, or one for each list column that has a
// kind. Who may use which is asked per request (Panel.filtersFor).
func (r *Resource) filters() []Filter {
	var out []Filter
	if r.Filters == nil {
		for _, f := range r.ListFields() {
			if kind := r.filterKind(f); kind != "" {
				out = append(out, r.resolve(Filter{Field: f.Name, Kind: kind}, f))
			}
		}
		return out
	}
	for _, flt := range r.Filters {
		f, _ := r.Field(flt.Field)
		if flt.Kind == "" {
			flt.Kind = r.filterKind(f)
		}
		out = append(out, r.resolve(flt, f))
	}
	return out
}

func (r *Resource) resolve(flt Filter, f Field) Filter {
	if flt.Kind == FilterChoice && len(flt.Choices) == 0 {
		flt.Choices = f.Choices
	}
	return flt
}

// validateFilters reports a configured filter that cannot work: a column
// the resource does not show, one filtered twice, or a kind the column
// cannot be matched by.
func (r *Resource) validateFilters() error {
	seen := map[string]bool{}
	for _, flt := range r.Filters {
		f, ok := r.Field(flt.Field)
		switch {
		case !ok:
			return fmt.Errorf("admin: a filter on %s names %q, which it does not have", r.slug(), flt.Field)
		case f.Hidden:
			return fmt.Errorf("admin: a filter on %s names %q, a column it never shows", r.slug(), flt.Field)
		case seen[flt.Field]:
			return fmt.Errorf("admin: %s has two filters on %q", r.slug(), flt.Field)
		}
		seen[flt.Field] = true

		kind := flt.Kind
		if kind == "" {
			if kind = r.filterKind(f); kind == "" {
				return fmt.Errorf("admin: the filter on %s.%s: the column has no kind of filter; say Kind", r.slug(), f.Name)
			}
		}
		compared := r.comparedKind(f)
		fits := false
		switch kind {
		case FilterContains:
			fits = compared == KindText || compared == KindLongText || compared == KindEmail || compared == KindURL
		case FilterChoice:
			fits = len(flt.Choices) > 0 || len(f.Choices) > 0
		case FilterRelation:
			fits = f.Relation != nil
		case FilterBool:
			fits = compared == KindBool
		case FilterRange:
			fits = compared == KindNumber || compared == KindDecimal || compared == KindTime
		default:
			return fmt.Errorf("admin: the filter on %s.%s has the unknown kind %q", r.slug(), f.Name, kind)
		}
		if !fits {
			return fmt.Errorf("admin: the filter on %s.%s: a %s filter does not fit a %s column", r.slug(), f.Name, kind, compared)
		}
	}
	return nil
}

// filtersFor are the filters this person may use: on a column they may
// read, and for a relation, into a resource they may list. Any other is
// not drawn, and its parameter is ignored exactly as one naming a column
// that does not exist, so a refused column is not an oracle: the same
// rows, the same count, and no word about it.
func (p *Panel) filtersFor(ctx Context, r *Resource, cols columns) []Filter {
	var out []Filter
	for _, flt := range r.filters() {
		if !cols.read[flt.Field] {
			continue
		}
		if flt.Kind == FilterRelation {
			f, _ := r.Field(flt.Field)
			if !p.relationListable(ctx, f.Relation) {
				continue
			}
		}
		out = append(out, flt)
	}
	return out
}

// relationListable reports whether the rows a relation points at may be
// listed by this person: those of a table the panel knows nothing about,
// or of a resource that allows ActionList.
func (p *Panel) relationListable(ctx Context, rel *BelongsTo) bool {
	related, known := p.relatedTo(rel.Resource, rel.Table)
	if !known {
		return false
	}
	return related == nil || p.allow(ctx, Query{Action: ActionList, Resource: related.slug()}) == nil
}

// activeFilter is a filter a request applies: its values as the list's
// links say them, and as the query binds them.
type activeFilter struct {
	Filter
	field Field

	// Values are the values of a contains, choice, relation or bool
	// filter, canonical: "1" for yes, a key as the database reads it.
	Values []string

	// From and To are a range's bounds as typed, canonical, either empty.
	From, To string

	in     []any
	lo, hi any
	// hiOpen: hi is the first value past the range rather than its last,
	// which is how a day, a minute or a second is "to".
	hiOpen bool
}

// parseFilters reads the filters among available that q sets. ignored are
// those a value was dropped from: one its column cannot be compared with,
// a choice the filter does not offer, a value past MaxFilterValues. An
// empty value is no filter, not an ignored one.
func (r *Resource) parseFilters(q url.Values, available []Filter, loc *time.Location) (active []activeFilter, ignored []Filter) {
	for _, flt := range available {
		f, _ := r.Field(flt.Field)
		a := activeFilter{Filter: flt, field: f}
		key := "f_" + flt.Field
		dropped := false

		switch flt.Kind {
		case FilterContains:
			if v, ok := firstValue(q[key]); ok {
				if textParam(v) == "" || utf8.RuneCountInString(v) > MaxTextFilterLength {
					dropped = true
				} else {
					a.Values = []string{v}
				}
			}

		case FilterBool:
			if v, ok := firstValue(q[key]); ok {
				if bound, fits := r.filterValue(Field{Name: f.Name, Kind: KindBool}, v); fits {
					a.in = []any{bound}
					a.Values = []string{map[bool]string{true: "1", false: "0"}[bound.(bool)]}
				} else {
					dropped = true
				}
			}

		case FilterChoice, FilterRelation:
			seen := map[string]bool{}
			for _, raw := range q[key] {
				v := strings.TrimSpace(raw)
				if v == "" {
					continue
				}
				if flt.Kind == FilterChoice && !slices.ContainsFunc(flt.Choices, func(c Choice) bool { return c.Value == v }) {
					dropped = true
					continue
				}
				bound, fits := r.filterValue(f, v)
				if !fits {
					dropped = true
					continue
				}
				canonical := v
				if flt.Kind == FilterRelation {
					canonical = display(bound)
				}
				if seen[canonical] {
					continue
				}
				if len(a.Values) == MaxFilterValues {
					dropped = true
					break
				}
				seen[canonical] = true
				a.Values = append(a.Values, canonical)
				a.in = append(a.in, bound)
			}

		case FilterRange:
			from, _ := firstValue(q[key+".from"])
			to, _ := firstValue(q[key+".to"])
			// ?f_total=100 is from 100 to 100, and ?f_created_at=<day>
			// that day.
			if same, ok := firstValue(q[key]); ok {
				if from == "" {
					from = same
				}
				if to == "" {
					to = same
				}
			}
			if from != "" {
				if lo, _, text, ok := rangeBound(r.comparedKind(f), from, loc); ok {
					a.lo, a.From = lo, text
					if beforeTheCalendar(lo) {
						// 0001-01-01 east of UTC is year 0 in UTC, which
						// MySQL refuses: and before it is no row.
						a.lo = nil
					}
				} else {
					dropped = true
				}
			}
			if to != "" {
				if last, next, text, ok := rangeBound(r.comparedKind(f), to, loc); ok {
					a.To = text
					a.hi, a.hiOpen = last, false
					if next != nil {
						a.hi, a.hiOpen = next, true
					}
					if pastTheCalendar(a.hi) {
						// The end of 9999-12-31 is year 10000, which
						// SQLite compares as text before every time and
						// MySQL refuses: and after it is no row.
						a.hi = nil
					}
				} else {
					dropped = true
				}
			}
		}

		if dropped {
			ignored = append(ignored, flt)
		}
		if len(a.Values) > 0 || a.From != "" || a.To != "" {
			active = append(active, a)
		}
	}
	return active, ignored
}

// firstValue is the first of values that is not blank, trimmed.
func firstValue(values []string) (string, bool) {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v, true
		}
	}
	return "", false
}

// rangeBound reads one bound of a range on a column of kind: the value,
// its canonical text, and for a time the first instant past it (next),
// which is the bound a "to" uses: a day ends at the next midnight in loc,
// a minute at the next minute.
func rangeBound(kind FieldKind, text string, loc *time.Location) (value, next any, canonical string, ok bool) {
	if textParam(text) == "" {
		return nil, nil, "", false
	}
	switch kind {
	case KindNumber:
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return nil, nil, "", false
		}
		return n, nil, strconv.FormatInt(n, 10), true
	case KindDecimal:
		if !plainDecimal.MatchString(text) {
			return nil, nil, "", false
		}
		x, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return nil, nil, "", false
		}
		return x, nil, strconv.FormatFloat(x, 'f', -1, 64), true
	case KindTime:
		at, end, canonical, ok := filterTime(text, loc)
		if !ok {
			return nil, nil, "", false
		}
		return at, end, canonical, true
	}
	return nil, nil, "", false
}

// filterTimeLayouts are the times a range reads, each with how long the
// value it names lasts: a date, the panel's own datetime-local value
// (minutes, and seconds when a browser sends them), the same with a space,
// and RFC 3339 with its own offset. A value without an offset is in
// Config.Location.
var filterTimeLayouts = []struct {
	layout string
	unit   string
}{
	{"2006-01-02", "day"},
	{"2006-01-02T15:04", "minute"},
	{"2006-01-02 15:04", "minute"},
	{"2006-01-02T15:04:05", "second"},
	{"2006-01-02 15:04:05", "second"},
	{time.RFC3339, "second"},
}

// beforeTheCalendar and pastTheCalendar report a time bound outside the
// years 1 to 9999 in UTC, which is how every database is sent one.
func beforeTheCalendar(v any) bool {
	t, ok := v.(time.Time)
	return ok && t.UTC().Year() < 1
}

func pastTheCalendar(v any) bool {
	t, ok := v.(time.Time)
	return ok && t.UTC().Year() > 9999
}

// filterTime reads a time bound. A fraction of a second is refused, not
// rounded: no screen shows one, and SQLite compares the text "15:04:05"
// that the bound is written as.
func filterTime(text string, loc *time.Location) (at, end time.Time, canonical string, ok bool) {
	for _, l := range filterTimeLayouts {
		t, err := time.ParseInLocation(l.layout, text, loc)
		if err != nil || t.Nanosecond() != 0 || t.Year() < 1 {
			continue
		}
		t = t.In(loc)
		switch l.unit {
		case "day":
			return t, time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc), t.Format("2006-01-02"), true
		case "minute":
			return t, t.Add(time.Minute), t.Format("2006-01-02T15:04"), true
		default:
			return t, t.Add(time.Second), t.Format("2006-01-02T15:04:05"), true
		}
	}
	return time.Time{}, time.Time{}, "", false
}

// values are the filter's parameters as the list's links carry them.
func (a activeFilter) values(q url.Values) {
	key := "f_" + a.Field
	switch a.Kind {
	case FilterRange:
		if a.From != "" {
			q.Set(key+".from", a.From)
		}
		if a.To != "" {
			q.Set(key+".to", a.To)
		}
	default:
		for _, v := range a.Values {
			q.Add(key, v)
		}
	}
}

// timeArg is a time as a query binds it: UTC, and on SQLite the text
// "2006-01-02 15:04:05", which compares as the time it is against each way
// SQLite holds one (CURRENT_TIMESTAMP's "2006-01-02 15:04:05", and the
// driver's "2006-01-02 15:04:05.999999999 +0000 UTC"), provided they are in
// UTC, as both of those are. A time.Time would be bound as the driver's
// text, which is longer than CURRENT_TIMESTAMP's and so sorts after it.
func (p *Panel) timeArg(t time.Time) any {
	if p.sqlite {
		return t.UTC().Format("2006-01-02 15:04:05")
	}
	return t.UTC()
}

// bindArg is a filter's value as the query binds it: a time as timeArg
// has it, and a whole number as a bigint, so that PostgreSQL compares
// 3000000000 with an INT column instead of failing to bind it as one (#305).
func (p *Panel) bindArg(v any) any {
	switch v := v.(type) {
	case time.Time:
		return p.timeArg(v)
	case int64:
		return sqlarg.BigInt(v)
	}
	return v
}
