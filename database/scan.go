package database

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// All runs the query and scans every row into a T.
//
// T is a struct, a pointer to one, or a single-column value such as string or
// int64. Struct fields are matched to columns by their `db` tag; options after
// a comma (`db:"id,omitempty"`) are allowed and `db:"-"` is skipped. Columns
// with no matching field are ignored, so a column added by a migration does
// not break a binary deployed before it. NULL becomes the field's zero value;
// use a pointer or sql.Null* field where NULL and zero must differ.
//
//	posts, err := database.All[Post](ctx, qb.Table("posts").Where("published", "=", true))
func All[T any](ctx context.Context, qb *QueryBuilder) ([]T, error) {
	rows, err := qb.Get(ctx)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	typ := reflect.TypeFor[T]()
	base, isPtr := typ, false
	if typ.Kind() == reflect.Pointer && !isScalar(typ.Elem()) {
		base, isPtr = typ.Elem(), true
	}

	// For a struct, the index path of the field each column lands in, or nil
	// for a column nothing wants.
	var paths [][]int
	if isScalar(base) {
		if len(columns) != 1 {
			return nil, fmt.Errorf("database: scanning %d columns into %s; select one", len(columns), base)
		}
	} else {
		byName := map[string][]int{}
		for _, f := range taggedFields(base) {
			if _, taken := byName[f.name]; !taken {
				byName[f.name] = f.index
			}
		}
		paths = make([][]int, len(columns))
		for i, c := range columns {
			paths[i] = byName[c]
		}
	}

	out := []T{}
	for rows.Next() {
		item := reflect.New(base).Elem()

		// Every target is a pointer to a pointer: database/sql sets the inner
		// one to nil for NULL, which is then left as the zero value instead
		// of failing to convert.
		targets := make([]reflect.Value, len(columns))
		dest := make([]any, len(columns))
		for i := range columns {
			switch {
			case paths == nil:
				targets[i] = reflect.New(reflect.PointerTo(base))
				dest[i] = targets[i].Interface()
			case paths[i] == nil:
				dest[i] = new(any)
			default:
				field, err := item.FieldByIndexErr(paths[i])
				if err != nil {
					return nil, fmt.Errorf("database: column %s: %w", columns[i], err)
				}
				targets[i] = reflect.New(reflect.PointerTo(field.Type()))
				dest[i] = targets[i].Interface()
			}
		}

		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}

		for i, target := range targets {
			if !target.IsValid() || target.Elem().IsNil() {
				continue
			}
			if paths == nil {
				item.Set(target.Elem().Elem())
			} else {
				item.FieldByIndex(paths[i]).Set(target.Elem().Elem())
			}
		}

		if isPtr {
			out = append(out, item.Addr().Interface().(T))
		} else {
			out = append(out, item.Interface().(T))
		}
	}

	return out, rows.Err()
}

// One runs the query for a single row and scans it into a T, the same way All
// does. It returns sql.ErrNoRows when there is none.
func One[T any](ctx context.Context, qb *QueryBuilder) (T, error) {
	var zero T

	items, err := All[T](ctx, qb.Limit(1))
	if err != nil {
		return zero, err
	}
	if len(items) == 0 {
		return zero, sql.ErrNoRows
	}
	return items[0], nil
}

// Values turns a struct, or a pointer to one, into the column map Insert and
// Update take, using the same `db` tags All reads. A field tagged omitempty is
// left out when it holds its zero value, which is how an insert leaves the id
// to the database.
//
//	id, err := qb.Table("posts").InsertGetID(ctx, database.Values(post))
func Values(v any) map[string]any {
	rv := reflect.Indirect(reflect.ValueOf(v))

	out := map[string]any{}
	for _, f := range taggedFields(rv.Type()) {
		field, err := rv.FieldByIndexErr(f.index)
		if err != nil || (f.omitEmpty && field.IsZero()) {
			continue
		}
		out[f.name] = field.Interface()
	}
	return out
}

type taggedField struct {
	name      string
	index     []int
	omitEmpty bool
}

// taggedFields lists the exported fields of a struct type that carry a db
// tag, including those promoted from embedded structs.
func taggedFields(t reflect.Type) []taggedField {
	var out []taggedField
	for _, f := range reflect.VisibleFields(t) {
		if !f.IsExported() {
			continue
		}
		name, opts, _ := strings.Cut(f.Tag.Get("db"), ",")
		if name == "" || name == "-" {
			continue
		}
		out = append(out, taggedField{
			name:      name,
			index:     f.Index,
			omitEmpty: strings.Contains(","+opts+",", ",omitempty,"),
		})
	}
	return out
}

var (
	scannerType = reflect.TypeFor[sql.Scanner]()
	timeType    = reflect.TypeFor[time.Time]()
)

// isScalar reports whether a type is scanned whole from one column rather than
// field by field: anything that is not a struct, and the structs database/sql
// already knows how to fill.
func isScalar(t reflect.Type) bool {
	return t.Kind() != reflect.Struct || t == timeType || reflect.PointerTo(t).Implements(scannerType)
}
