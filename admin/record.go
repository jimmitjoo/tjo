package admin

import (
	"database/sql"
	"errors"
	"fmt"
	"reflect"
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
	value := out.Elem()
	for i := range t.NumField() {
		sf := t.Field(i)
		if !sf.IsExported() {
			continue
		}
		column := columnName(sf)
		if column == "-" {
			continue
		}
		cell, ok := row[column]
		if !ok {
			return nil, fmt.Errorf("admin: the row of %q has no column %q for %s.%s", r.slug(), column, t.Name(), sf.Name)
		}
		if err := assign(value.Field(i), cell); err != nil {
			return nil, fmt.Errorf("admin: %s.%s: %w", r.slug(), column, err)
		}
	}
	return out.Interface(), nil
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
			return fmt.Errorf("%d does not fit %s", n, dst.Type())
		}
		dst.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := cellInt(cell)
		if err != nil {
			return err
		}
		if n < 0 || dst.OverflowUint(uint64(n)) {
			return fmt.Errorf("%d does not fit %s", n, dst.Type())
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
		return strconv.ParseBool(strings.TrimSpace(v))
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
			return 0, fmt.Errorf("%w: %d is too large", errCell, v)
		}
		return int64(v), nil
	case float64:
		if v != float64(int64(v)) {
			return 0, fmt.Errorf("%w: %v is not a whole number", errCell, v)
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
		return strconv.ParseFloat(strings.TrimSpace(v), 64)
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
		return time.Time{}, fmt.Errorf("%w: %q as a time", errCell, s)
	}
	return time.Time{}, fmt.Errorf("%w: %T as a time", errCell, cell)
}
