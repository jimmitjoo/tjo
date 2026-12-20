// Package validate checks structs against rules declared on their fields:
//
//	type signup struct {
//	    Email string `form:"email" validate:"required,email,unique=users.email"`
//	    Age   *int   `form:"age"   validate:"required,min=18"`
//	}
//
// Errors are keyed by the name the client sent (the form tag, else the json
// tag, else the Go field name) and translated through the i18n printer on the
// context, so they can be shown next to the field or returned as JSON.
//
// It depends on the standard library and i18n only, so the root package, api
// and generated code can all use it.
package validate

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"

	"github.com/jimmitjoo/tjo/i18n"
)

// Errors maps a field name to its first message. Nil means valid.
type Errors map[string]string

func (e Errors) Error() string {
	keys := make([]string, 0, len(e))
	for k := range e {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + ": " + e[k]
	}
	return "validation failed: " + strings.Join(parts, "; ")
}

// Field is what a rule sees: the field's value and its siblings by client name.
type Field struct {
	Name   string
	Value  reflect.Value
	Arg    string
	Struct reflect.Value
	names  map[string]int // client name to field index in Struct

	v     *Validator
	abort *error
}

// Abort stops validation with an error that is not about the input, such as a
// database that cannot answer. Struct returns it instead of Errors.
func (f Field) Abort(err error) {
	if *f.abort == nil {
		*f.abort = err
	}
}

// Sibling returns another field of the same struct by its client name.
func (f Field) Sibling(name string) (reflect.Value, bool) {
	i, ok := f.names[name]
	if !ok {
		return reflect.Value{}, false
	}
	return f.Struct.Field(i), true
}

// RuleFunc checks one field. It returns the message key and its arguments for
// the failure case, and ok.
type RuleFunc func(ctx context.Context, f Field) (key string, args []any, ok bool)

// Querier is what unique and exists need; *sql.DB and *sql.Tx satisfy it.
type Querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Validator holds custom rules and, for unique and exists, a database.
type Validator struct {
	rules   map[string]RuleFunc
	db      Querier
	dialect string
}

// Option configures a Validator.
type Option func(*Validator)

// WithDB lets unique and exists query db. Dialect is "postgres", "mysql" or
// "sqlite", and decides the placeholder style.
func WithDB(db Querier, dialect string) Option {
	return func(v *Validator) { v.db, v.dialect = db, dialect }
}

// WithRule registers a custom rule usable in tags by name.
func WithRule(name string, fn RuleFunc) Option {
	return func(v *Validator) { v.rules[name] = fn }
}

// Builtin returns the sorted names of all built-in validation rules.
// Static tools such as `tjo doctor` read this list so they cannot drift from
// what Validator accepts at run time (#403).
func Builtin() []string {
	names := make([]string, 0, len(builtin))
	for name := range builtin {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// New returns a Validator with the built-in rules and the given options.
func New(opts ...Option) *Validator {
	v := &Validator{rules: map[string]RuleFunc{}}
	for name, fn := range builtin {
		v.rules[name] = fn
	}
	for _, o := range opts {
		o(v)
	}
	return v
}

// Struct validates the struct ptr points to. It returns nil, Errors when the
// input breaks a rule, or another error when a rule could not decide (a
// database that does not answer).
//
// It panics on a malformed tag or a database rule without WithDB: both are
// mistakes in code, not in input, and a rule that silently does nothing is
// worse than a crash in the first test.
func (v *Validator) Struct(ctx context.Context, ptr any) error {
	rv := reflect.ValueOf(ptr)
	for rv.Kind() == reflect.Pointer {
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		panic(fmt.Sprintf("validate: Struct needs a struct, got %T", ptr))
	}

	plan := planFor(rv.Type())
	printer := i18n.From(ctx)
	var errs Errors
	var aborted error

	for _, pf := range plan.fields {
		value := rv.Field(pf.index)
		for _, rule := range pf.rules {
			fn, ok := v.rules[rule.Name]
			if !ok {
				panic(fmt.Sprintf("validate: %s.%s: unknown rule %q", rv.Type().Name(), pf.goName, rule.Name))
			}
			if !alwaysRuns[rule.Name] && isAbsent(value) {
				continue
			}
			field := Field{Name: pf.name, Value: value, Arg: rule.Arg, Struct: rv, names: plan.names, v: v, abort: &aborted}
			key, args, ok := fn(ctx, field)
			if aborted != nil {
				return aborted
			}
			if ok {
				continue
			}
			if errs == nil {
				errs = Errors{}
			}
			errs[pf.name] = printer.T(key, args...)
			break // one message per field: the first rule that fails
		}
	}
	if errs == nil {
		return nil // a nil Errors in an error interface is not nil
	}
	return errs
}

// Rule is one parsed entry of a validate tag.
type Rule struct {
	Name string
	Arg  string
}

// Parse reads a validate tag. Other packages (api's OpenAPI schema) use it so
// there is one reading of the rules.
func Parse(tag string) ([]Rule, error) {
	if strings.TrimSpace(tag) == "" {
		return nil, nil
	}
	var rules []Rule
	for _, part := range strings.Split(tag, ",") {
		name, arg, _ := strings.Cut(strings.TrimSpace(part), "=")
		if err := checkArg(name, arg); err != nil {
			return nil, err
		}
		rules = append(rules, Rule{Name: name, Arg: arg})
	}
	return rules, nil
}

// ClientName is the name a field is sent under: form tag, json tag, path,
// query or header tag, Go name.
// A form:"-" field is never bound from a form, and keeps its Go name for
// messages.
func ClientName(f reflect.StructField) string {
	for _, key := range []string{"form", "json", "path", "query", "header"} {
		if name, _, _ := strings.Cut(f.Tag.Get(key), ","); name != "" && name != "-" {
			return name
		}
	}
	return f.Name
}

type plannedField struct {
	index  int
	name   string
	goName string
	rules  []Rule
}

type plan struct {
	fields []plannedField
	names  map[string]int
}

var plans sync.Map // reflect.Type -> *plan

func planFor(t reflect.Type) *plan {
	if p, ok := plans.Load(t); ok {
		return p.(*plan)
	}
	p := &plan{names: map[string]int{}}
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		if !sf.IsExported() {
			continue
		}
		name := ClientName(sf)
		p.names[name] = i
		rules, err := Parse(sf.Tag.Get("validate"))
		if err != nil {
			panic(fmt.Sprintf("validate: %s.%s: %v", t.Name(), sf.Name, err))
		}
		if len(rules) > 0 {
			p.fields = append(p.fields, plannedField{index: i, name: name, goName: sf.Name, rules: rules})
		}
	}
	plans.Store(t, p)
	return p
}

// isAbsent is what makes a rule other than required skip a field: a blank
// string, a nil pointer, an empty slice. A number or bool is never absent: 0
// is a value, so min=1 refuses it. A struct that wants "not sent" for a number
// uses a pointer.
func isAbsent(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.String, reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map, reflect.Array:
		return isEmpty(v)
	default:
		return false
	}
}

// isEmpty is what required means: blank after trimming, nil, or empty. A
// non-nil pointer is present even when it points at a zero.
func isEmpty(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.String:
		return strings.TrimSpace(v.String()) == ""
	case reflect.Pointer, reflect.Interface:
		return v.IsNil()
	case reflect.Slice, reflect.Map, reflect.Array:
		return v.Len() == 0
	default:
		return v.IsZero()
	}
}
