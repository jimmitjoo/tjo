package validate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// alwaysRuns lists the rules that look at empty fields. Every other rule skips
// an empty field: an empty optional URL is no URL, not a bad one.
var alwaysRuns = map[string]bool{"required": true, "required_if": true, "required_with": true, "accepted": true}

var builtin = map[string]RuleFunc{
	"required": func(_ context.Context, f Field) (string, []any, bool) {
		return "validation.blank", nil, !isEmpty(f.Value)
	},
	// required_if=other:value: required when the sibling field equals value.
	"required_if": func(_ context.Context, f Field) (string, []any, bool) {
		other, want, _ := strings.Cut(f.Arg, ":")
		s, ok := f.Sibling(other)
		if !ok {
			panic(fmt.Sprintf("validate: required_if names unknown field %q", other))
		}
		if fmt.Sprint(deref(s).Interface()) != want {
			return "", nil, true
		}
		return "validation.blank", nil, !isEmpty(f.Value)
	},
	// required_with=other: required when the sibling field is not empty.
	"required_with": func(_ context.Context, f Field) (string, []any, bool) {
		s, ok := f.Sibling(f.Arg)
		if !ok {
			panic(fmt.Sprintf("validate: required_with names unknown field %q", f.Arg))
		}
		if isEmpty(s) {
			return "", nil, true
		}
		return "validation.blank", nil, !isEmpty(f.Value)
	},
	// accepted: a checkbox that must be ticked.
	"accepted": func(_ context.Context, f Field) (string, []any, bool) {
		v := deref(f.Value)
		ok := v.Kind() == reflect.Bool && v.Bool()
		if v.Kind() == reflect.String {
			switch strings.ToLower(v.String()) {
			case "1", "on", "yes", "true":
				ok = true
			}
		}
		return "validation.accepted", nil, ok
	},
	"email": func(_ context.Context, f Field) (string, []any, bool) {
		s := deref(f.Value).String()
		if len(s) > 254 {
			return "validation.email_too_long", nil, false
		}
		a, err := mail.ParseAddress(s)
		return "validation.email_invalid", nil, err == nil && a.Address == s
	},
	// url: absolute http or https. javascript: and data: are not links.
	"url": func(_ context.Context, f Field) (string, []any, bool) {
		u, err := url.Parse(deref(f.Value).String())
		return "validation.url", nil, err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
	},
	"date": func(_ context.Context, f Field) (string, []any, bool) {
		_, err := time.Parse(time.DateOnly, deref(f.Value).String())
		return "validation.date", nil, err == nil
	},
	"min": func(_ context.Context, f Field) (string, []any, bool) { return bound(f, true) },
	"max": func(_ context.Context, f Field) (string, []any, bool) { return bound(f, false) },
	// in=a|b|c
	"in": func(_ context.Context, f Field) (string, []any, bool) {
		s := fmt.Sprint(deref(f.Value).Interface())
		for _, allowed := range strings.Split(f.Arg, "|") {
			if s == allowed {
				return "", nil, true
			}
		}
		return "validation.in", []any{"values", strings.ReplaceAll(f.Arg, "|", ", ")}, false
	},
	// same=other: equal to a sibling, for confirmations.
	"same": func(_ context.Context, f Field) (string, []any, bool) {
		s, ok := f.Sibling(f.Arg)
		if !ok {
			panic(fmt.Sprintf("validate: same names unknown field %q", f.Arg))
		}
		return "validation.same", []any{"other", f.Arg}, reflect.DeepEqual(deref(s).Interface(), deref(f.Value).Interface())
	},
	"unique": func(ctx context.Context, f Field) (string, []any, bool) {
		return "validation.unique", nil, !f.v.found(ctx, f, true)
	},
	"exists": func(ctx context.Context, f Field) (string, []any, bool) {
		return "validation.exists", nil, f.v.found(ctx, f, false)
	},
}

// bound is min and max: runes for strings, length for slices and maps, value
// for numbers.
func bound(f Field, isMin bool) (string, []any, bool) {
	limit, _ := strconv.ParseFloat(f.Arg, 64)
	v := deref(f.Value)
	var n float64
	suffix := "_items"
	switch v.Kind() {
	case reflect.String:
		n, suffix = float64(utf8.RuneCountInString(v.String())), "_length"
	case reflect.Slice, reflect.Map, reflect.Array:
		n = float64(v.Len())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, suffix = float64(v.Int()), "_value"
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, suffix = float64(v.Uint()), "_value"
	case reflect.Float32, reflect.Float64:
		n, suffix = v.Float(), "_value"
	default:
		panic(fmt.Sprintf("validate: min/max on unsupported kind %s", v.Kind()))
	}
	if isMin {
		return "validation.min" + suffix, []any{"min", f.Arg}, n >= limit
	}
	return "validation.max" + suffix, []any{"max", f.Arg}, n <= limit
}

func deref(v reflect.Value) reflect.Value {
	for (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) && !v.IsNil() {
		v = v.Elem()
	}
	return v
}

var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// checkArg rejects malformed arguments to built-in rules when the tag is
// parsed, so a typo fails the first test rather than a request.
func checkArg(name, arg string) error {
	switch name {
	case "min", "max":
		if _, err := strconv.ParseFloat(arg, 64); err != nil {
			return fmt.Errorf("%s needs a number, got %q", name, arg)
		}
	case "in", "same", "required_with":
		if arg == "" {
			return fmt.Errorf("%s needs an argument", name)
		}
	case "required_if":
		if !strings.Contains(arg, ":") {
			return fmt.Errorf("required_if needs field:value, got %q", arg)
		}
	case "unique", "exists":
		target, ignore, _ := strings.Cut(arg, ":")
		table, column, ok := strings.Cut(target, ".")
		if !ok || !identifier.MatchString(table) || !identifier.MatchString(column) {
			return fmt.Errorf("%s needs table.column, got %q", name, arg)
		}
		if ignore != "" && (name == "exists" || !identifier.MatchString(ignore)) {
			return fmt.Errorf("%s: bad ignore field %q", name, ignore)
		}
	}
	return nil
}

// found reports whether a row with the field's value exists. For unique with
// an ignore field (unique=users.email:ID), the row whose id equals that
// sibling's value does not count, so an update does not collide with itself.
//
// This is a pre-check for a friendly message. Two requests can both pass it,
// so the column still needs its UNIQUE constraint.
func (v *Validator) found(ctx context.Context, f Field, unique bool) bool {
	rule := "exists"
	if unique {
		rule = "unique"
	}
	if v.db == nil {
		panic("validate: unique and exists need a database: validate.New(validate.WithDB(db, dialect))")
	}
	target, ignore, _ := strings.Cut(f.Arg, ":")
	table, column, _ := strings.Cut(target, ".")

	query := "SELECT 1 FROM " + table + " WHERE " + column + " = " + v.placeholder(1)
	args := []any{deref(f.Value).Interface()}
	if unique && ignore != "" {
		s := f.Struct.FieldByName(ignore)
		if !s.IsValid() {
			panic(fmt.Sprintf("validate: unique names unknown ignore field %q (use the Go field name)", ignore))
		}
		if !s.IsZero() {
			query += " AND id <> " + v.placeholder(2)
			args = append(args, deref(s).Interface())
		}
	}
	query += " LIMIT 1"

	var one int
	err := v.db.QueryRowContext(ctx, query, args...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		// A database that cannot answer is not a validation result: telling
		// a user their email is taken because the database is down would be
		// a lie. Struct returns this error instead of Errors.
		f.Abort(fmt.Errorf("validate: %s on %s: %w", rule, target, err))
		return !unique
	}
	return true
}

func (v *Validator) placeholder(n int) string {
	if v.dialect == "postgres" || v.dialect == "pgx" || v.dialect == "postgresql" {
		return "$" + strconv.Itoa(n)
	}
	return "?"
}
