package admin

import (
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// typed returns a pointer to a new value of the resource's Model type, each
// field filled from the row's column of the same name (the db tag, as
// reflectFields reads it).
//
// This is what a policy written for the domain type is given. The panel
// reads rows as maps, because it does not know its tables at compile time,
// and authz.PolicyFor cannot judge a map: it used to judge the zero value of
// the type instead, so "not if it is published" allowed the published one.
//
// Strict on purpose. A column the row lacks, or a value that does not fit
// its field, is an error rather than a zero field, because a zero field is
// exactly the fail-open this exists to end: the caller then hands the
// policy something that is not its type, and a typed policy refuses.
func (r *Resource) typed(row map[string]any) (any, error) {
	t := reflect.TypeOf(r.Model)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("admin: the model of %q is not a struct", r.slug())
	}

	out := reflect.New(t)
	for _, mf := range modelFields(t) {
		cell, ok := row[mf.column]
		if !ok {
			return nil, fmt.Errorf("admin: the row of %q has no column %q for %s.%s", r.slug(), mf.column, t.Name(), mf.field.Name)
		}
		for _, index := range mf.every {
			dst, err := fieldAt(out.Elem(), index)
			if err != nil {
				return nil, fmt.Errorf("admin: %s.%s: %w", r.slug(), mf.column, err)
			}
			if assign(dst, cell) != nil {
				// Not the error itself: it can quote the cell, and a cell
				// is customer data on its way to a log.
				return nil, &cellError{Resource: r.slug(), Column: mf.column, Cell: fmt.Sprintf("%T", cell), Field: dst.Type().String()}
			}
		}
	}
	return out.Interface(), nil
}

// cellError is a cell that does not fit its model field. It names the
// column and the two types, never the value.
type cellError struct {
	Resource, Column, Cell, Field string
}

func (e *cellError) Error() string {
	return fmt.Sprintf("admin: %s.%s: cannot read a %s cell as %s", e.Resource, e.Column, e.Cell, e.Field)
}

// fieldAt is the field at index in v, allocating the embedded pointers on
// the way. One it cannot set (an unexported embedded *struct) is an error:
// leaving its fields zero is the fail-open typed exists to end.
func fieldAt(v reflect.Value, index []int) (reflect.Value, error) {
	for i, x := range index {
		if i > 0 && v.Kind() == reflect.Pointer {
			if v.IsNil() {
				if !v.CanSet() {
					return reflect.Value{}, fmt.Errorf("cannot fill the unexported embedded %s", v.Type())
				}
				v.Set(reflect.New(v.Type().Elem()))
			}
			v = v.Elem()
		}
		v = v.Field(x)
	}
	return v, nil
}

// modelField is one column of a model struct and where it is.
type modelField struct {
	// field is the one Go promotes: the shallowest, and the first of those.
	field  reflect.StructField
	index  []int // from the model, through any embedded structs
	column string

	// every is each field the column maps to, field's own index first: a
	// field Go shadows is still a field a policy can read, so the typed
	// record fills them all.
	every [][]int

	// narrowed is what the admin tags of the structs it is embedded in, or
	// of any field it maps to, take away: hidden, readonly, nosearch.
	narrowed narrowing
}

// narrowing is the admin tag flags that take something away from a column,
// and are carried from an embedded struct's tag to each of its fields. The
// others (label, choices, a widget) describe one field and are not.
type narrowing struct{ hidden, readonly, nosearch bool }

func narrowingOf(tag string) narrowing {
	var n narrowing
	for _, part := range strings.Split(tag, ",") {
		switch strings.TrimSpace(part) {
		case "hidden":
			n.hidden = true
		case "readonly":
			n.readonly = true
		case "nosearch":
			n.nosearch = true
		}
	}
	return n
}

func (n narrowing) or(o narrowing) narrowing {
	return narrowing{n.hidden || o.hidden, n.readonly || o.readonly, n.nosearch || o.nosearch}
}

func (n narrowing) apply(f *Field) {
	if n.hidden {
		f.Hidden = true
		f.Searchable = false
	}
	if n.readonly {
		f.ReadOnly = true
	}
	if n.nosearch {
		f.Searchable = false
	}
}

var scannerType = reflect.TypeFor[sql.Scanner]()

// modelFields lists a model's columns: its exported fields, and the fields
// of the structs it embeds without a db tag, exported or not, as Go
// promotes them. A column's Field is the field Go promotes (the shallowest,
// the first of a tie), and every other field mapped to the same column is
// filled with it in the typed record, so no field a policy can read is left
// zero. The panel's columns and the typed record are both read from this.
func modelFields(t reflect.Type) []modelField {
	type level struct {
		t        reflect.Type
		index    []int
		narrowed narrowing
		path     []reflect.Type // the structs above, against a *T cycle
	}

	var out []*modelField
	byColumn := map[string]*modelField{}
	for current := []level{{t: t, path: []reflect.Type{t}}}; len(current) > 0; {
		var next []level
		for _, l := range current {
			for i := range l.t.NumField() {
				sf := l.t.Field(i)
				at := append(slices.Clone(l.index), i)
				if st := embeddedStruct(sf); st != nil {
					if !slices.Contains(l.path, st) {
						next = append(next, level{
							t:        st,
							index:    at,
							narrowed: l.narrowed.or(narrowingOf(sf.Tag.Get("admin"))),
							path:     append(slices.Clone(l.path), st),
						})
					}
					continue
				}
				if !sf.IsExported() {
					continue
				}
				column := columnName(sf)
				if column == "-" {
					continue
				}
				narrowed := l.narrowed.or(narrowingOf(sf.Tag.Get("admin")))
				if mf, ok := byColumn[column]; ok {
					mf.every = append(mf.every, at)
					mf.narrowed = mf.narrowed.or(narrowed)
					continue
				}
				mf := &modelField{field: sf, index: at, column: column, every: [][]int{at}, narrowed: l.narrowed}
				// The promoted field's own tag is applied as a whole by
				// reflectFields; only the others' narrowing is added.
				byColumn[column] = mf
				out = append(out, mf)
			}
		}
		current = next
	}

	slices.SortFunc(out, func(a, b *modelField) int { return slices.Compare(a.index, b.index) })
	fields := make([]modelField, len(out))
	for i, mf := range out {
		fields[i] = *mf
	}
	return fields
}

// embeddedStruct is the struct type an anonymous field embeds, when its
// fields are the model's columns: no db or json tag naming it a column of
// its own, and not a value the database fills as one (time.Time, a
// sql.Scanner).
func embeddedStruct(sf reflect.StructField) reflect.Type {
	if !sf.Anonymous {
		return nil
	}
	if name, _, _ := strings.Cut(sf.Tag.Get("db")+sf.Tag.Get("json"), ","); name != "" {
		return nil
	}
	t := sf.Type
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || t == timeType || reflect.PointerTo(t).Implements(scannerType) {
		return nil
	}
	return t
}

var timeType = reflect.TypeOf(time.Time{})

// assign stores a cell as the database driver returned it (after normalise)
// in a struct field.
func assign(dst reflect.Value, cell any) error {
	if cell == nil {
		dst.SetZero()
		return nil
	}

	if dst.CanAddr() {
		if scanner, ok := dst.Addr().Interface().(sql.Scanner); ok {
			return scanner.Scan(cell)
		}
	}

	if dst.Kind() == reflect.Pointer {
		p := reflect.New(dst.Type().Elem())
		if err := assign(p.Elem(), cell); err != nil {
			return err
		}
		dst.Set(p)
		return nil
	}

	src := reflect.ValueOf(cell)
	if src.Type().AssignableTo(dst.Type()) {
		dst.Set(src)
		return nil
	}
	if src.Kind() == dst.Kind() && src.Type().ConvertibleTo(dst.Type()) {
		// A named type over the same kind: OrderStatus from a string.
		dst.Set(src.Convert(dst.Type()))
		return nil
	}

	switch dst.Kind() {
	case reflect.Bool:
		b, err := cellBool(cell)
		if err != nil {
			return err
		}
		dst.SetBool(b)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := cellInt(cell)
		if err != nil {
			return err
		}
		if dst.OverflowInt(n) {
			return fmt.Errorf("%w: too large for %s", errCell, dst.Type())
		}
		dst.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := cellInt(cell)
		if err != nil {
			return err
		}
		if n < 0 || dst.OverflowUint(uint64(n)) {
			return fmt.Errorf("%w: too large for %s", errCell, dst.Type())
		}
		dst.SetUint(uint64(n))
	case reflect.Float32, reflect.Float64:
		f, err := cellFloat(cell)
		if err != nil {
			return err
		}
		dst.SetFloat(f)
	case reflect.String:
		s, err := cellString(cell)
		if err != nil {
			return err
		}
		dst.SetString(s)
	case reflect.Struct:
		if dst.Type() != timeType {
			return fmt.Errorf("cannot read %T as %s", cell, dst.Type())
		}
		at, err := cellTime(cell)
		if err != nil {
			return err
		}
		dst.Set(reflect.ValueOf(at))
	default:
		if src.Type().ConvertibleTo(dst.Type()) && src.Kind() == reflect.String && dst.Kind() == reflect.Slice && dst.Type().Elem().Kind() == reflect.Uint8 {
			dst.Set(src.Convert(dst.Type()))
			return nil
		}
		return fmt.Errorf("cannot read %T as %s", cell, dst.Type())
	}
	return nil
}

// errCell is a cell that does not fit. Its messages never quote the cell,
// and do not wrap strconv's errors, which do.
var errCell = errors.New("admin: unreadable cell")

func cellBool(cell any) (bool, error) {
	switch v := cell.(type) {
	case bool:
		return v, nil
	case int64:
		return v != 0, nil
	case int32:
		return v != 0, nil
	case int:
		return v != 0, nil
	case float64:
		return v != 0, nil
	case string:
		if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			return b, nil
		}
	}
	return false, fmt.Errorf("%w: %T as a bool", errCell, cell)
}

func cellInt(cell any) (int64, error) {
	switch v := cell.(type) {
	case int64:
		return v, nil
	case int32:
		return int64(v), nil
	case int:
		return int64(v), nil
	case uint64:
		if v > 1<<63-1 {
			return 0, fmt.Errorf("%w: too large for an int64", errCell)
		}
		return int64(v), nil
	case float64:
		if v != float64(int64(v)) {
			return 0, fmt.Errorf("%w: not a whole number", errCell)
		}
		return int64(v), nil
	case bool:
		if v {
			return 1, nil
		}
		return 0, nil
	case string:
		s := strings.TrimSpace(v)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n, nil
		}
		// MySQL returns DECIMAL as text: "12.00" is a whole number.
		if f, err := strconv.ParseFloat(s, 64); err == nil && f == float64(int64(f)) {
			return int64(f), nil
		}
	}
	return 0, fmt.Errorf("%w: %T as a whole number", errCell, cell)
}

func cellFloat(cell any) (float64, error) {
	switch v := cell.(type) {
	case float64:
		return v, nil
	case float32:
		return float64(v), nil
	case int64:
		return float64(v), nil
	case int32:
		return float64(v), nil
	case int:
		return float64(v), nil
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return f, nil
		}
	}
	return 0, fmt.Errorf("%w: %T as a number", errCell, cell)
}

func cellString(cell any) (string, error) {
	switch v := cell.(type) {
	case string:
		return v, nil
	case []byte:
		return string(v), nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	case int32:
		return strconv.FormatInt(int64(v), 10), nil
	case int:
		return strconv.Itoa(v), nil
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	case bool:
		return strconv.FormatBool(v), nil
	case time.Time:
		return v.Format(time.RFC3339Nano), nil
	}
	return "", fmt.Errorf("%w: %T as text", errCell, cell)
}

// timeLayouts are the ways the four databases' drivers hand back a time
// they did not parse themselves: SQLite stores text, in the layout of
// whoever wrote it (the Go driver, CURRENT_TIMESTAMP, an application).
var timeLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999 -0700 MST",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04", // the panel's own datetime-local input
	"2006-01-02 15:04",
	"2006-01-02",
}

func cellTime(cell any) (time.Time, error) {
	switch v := cell.(type) {
	case time.Time:
		return v, nil
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return time.Time{}, nil
		}
		for _, layout := range timeLayouts {
			if at, err := time.Parse(layout, s); err == nil {
				return at, nil
			}
		}
		return time.Time{}, fmt.Errorf("%w: text as a time", errCell)
	}
	return time.Time{}, fmt.Errorf("%w: %T as a time", errCell, cell)
}
