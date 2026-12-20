package validate

import (
	"context"
	"errors"
	"fmt"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/i18n"
	"github.com/jimmitjoo/tjo/internal/jsonstrict"
)

// MaxJSONBytes bounds a JSON body read by Bind.
const MaxJSONBytes = 1 << 20

// maxMultipartMemory is how much of a multipart form is held in memory; the
// rest of an upload spills to temporary files.
const maxMultipartMemory = 32 << 20

// ErrBadRequest wraps input that could not be read at all (malformed JSON, a
// body that is too large), which is a 400 rather than a field error.
var ErrBadRequest = errors.New("validate: bad request")

// Bind decodes r into a new T and validates it. JSON bodies are decoded by
// json tags; forms and multipart forms by ClientName. It returns Errors for
// input that is readable but wrong, including values that do not convert (an
// age of "abc"), an error wrapping ErrBadRequest for input that cannot be
// read, and any other error from a rule that could not decide.
func Bind[T any](v *Validator, r *http.Request) (T, error) {
	var dst T
	err := v.Bind(r, &dst)
	return dst, err
}

// Bind is the non-generic form of the package-level Bind.
func (v *Validator) Bind(r *http.Request, dst any) error {
	err := Decode(r, dst)
	var errs Errors
	if err != nil && !errors.As(err, &errs) {
		return err
	}
	return v.Check(r.Context(), dst, errs)
}

// Decode is Bind without the rules: it fills dst from the body and returns
// Errors only for values that do not convert. Use it to fill more of dst (path
// and query parameters, with DecodeValues) before validating it with Struct.
func Decode(r *http.Request, dst any) error {
	ctx := r.Context()
	var errs Errors

	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType == "application/json" {
		if err := jsonstrict.DecodeRequest(r, dst, MaxJSONBytes); err != nil {
			return fmt.Errorf("%w: %v", ErrBadRequest, err)
		}
	} else {
		var err error
		if mediaType == "multipart/form-data" {
			err = r.ParseMultipartForm(maxMultipartMemory)
		} else {
			err = r.ParseForm()
		}
		if err != nil {
			return fmt.Errorf("%w: %v", ErrBadRequest, err)
		}
		errs = decodeValues(ctx, dst, func(sf reflect.StructField) (string, bool) {
			// form:"-" is set by the handler, never by the client.
			if sf.Tag.Get("form") == "-" {
				return "", false
			}
			return ClientName(sf), true
		}, r.Form, r.MultipartForm)
	}
	if errs != nil {
		return errs
	}
	return nil
}

// Check validates dst and merges in errs from decoding, which win for their
// field because a value that did not convert is the more specific message.
func (v *Validator) Check(ctx context.Context, dst any, errs Errors) error {
	err := v.Struct(ctx, dst)
	var ruleErrs Errors
	switch {
	case err == nil:
	case errors.As(err, &ruleErrs):
		// A conversion error is the more specific message for its field.
		for k, msg := range ruleErrs {
			if _, done := errs[k]; !done {
				if errs == nil {
					errs = Errors{}
				}
				errs[k] = msg
			}
		}
	default:
		return err
	}
	if len(errs) > 0 {
		return errs
	}
	return nil
}

var (
	timeType       = reflect.TypeOf(time.Time{})
	fileHeaderType = reflect.TypeOf((*multipart.FileHeader)(nil))
)

// DecodeValues fills the fields of dst that carry tag (path, query, header)
// from values, keyed by the tag's name. It returns Errors for values that do
// not convert. Validate dst with Struct afterwards.
func DecodeValues(ctx context.Context, dst any, tag string, values map[string][]string) Errors {
	return decodeValues(ctx, dst, func(sf reflect.StructField) (string, bool) {
		name, _, _ := strings.Cut(sf.Tag.Get(tag), ",")
		return name, name != "" && name != "-"
	}, values, nil)
}

// decodeValues sets dst's fields from values (and files) under the name
// nameOf gives each field. Fields absent from values keep their zero value
// (nil for pointers), which is how required tells "not sent" from "sent as 0".
func decodeValues(ctx context.Context, dst any, nameOf func(reflect.StructField) (string, bool), form map[string][]string, multi *multipart.Form) Errors {
	rv := reflect.ValueOf(dst).Elem()
	rt := rv.Type()
	printer := i18n.From(ctx)
	var errs Errors
	fail := func(name, key string) {
		if errs == nil {
			errs = Errors{}
		}
		errs[name] = printer.T(key)
	}

	for i := 0; i < rt.NumField(); i++ {
		sf := rt.Field(i)
		if !sf.IsExported() {
			continue
		}
		name, ok := nameOf(sf)
		if !ok {
			continue
		}
		field := rv.Field(i)

		// A file field only ever takes uploaded files. A text value under its
		// name leaves it unset (and required says so) rather than reaching
		// the string conversion.
		isFile := sf.Type == fileHeaderType || (sf.Type.Kind() == reflect.Slice && sf.Type.Elem() == fileHeaderType)
		if isFile {
			if multi != nil {
				if files := multi.File[name]; len(files) > 0 {
					if sf.Type == fileHeaderType {
						field.Set(reflect.ValueOf(files[0]))
					} else {
						field.Set(reflect.ValueOf(files))
					}
				}
			}
			continue
		}

		values, sent := form[name]
		if !sent || len(values) == 0 {
			continue
		}
		if key := setFromStrings(field, values); key != "" {
			fail(name, key)
		}
	}
	return errs
}

// setFromStrings converts form values into field. It returns a message key
// when the value does not convert.
func setFromStrings(field reflect.Value, values []string) string {
	t := field.Type()
	if t.Kind() == reflect.Slice && t.Elem().Kind() != reflect.Uint8 {
		out := reflect.MakeSlice(t, 0, len(values))
		for _, s := range values {
			elem := reflect.New(t.Elem()).Elem()
			if key := setOne(elem, s); key != "" {
				return key
			}
			out = reflect.Append(out, elem)
		}
		field.Set(out)
		return ""
	}
	if t.Kind() == reflect.Pointer {
		if strings.TrimSpace(values[0]) == "" {
			return "" // sent empty: nil, so required still fails
		}
		elem := reflect.New(t.Elem())
		if key := setOne(elem.Elem(), values[0]); key != "" {
			return key
		}
		field.Set(elem)
		return ""
	}
	return setOne(field, values[0])
}

func setOne(v reflect.Value, s string) string {
	if v.Kind() == reflect.String {
		// As sent, like JSON binding: trimming would change passwords and
		// content. required trims on its own to decide blankness.
		v.SetString(s)
		return ""
	}
	s = strings.TrimSpace(s)
	if v.Type() == timeType {
		if s == "" {
			return ""
		}
		t, err := time.Parse(time.DateOnly, s)
		if err != nil {
			return "validation.date"
		}
		v.Set(reflect.ValueOf(t))
		return ""
	}
	switch v.Kind() {
	case reflect.Bool:
		switch strings.ToLower(s) {
		case "", "0", "off", "false", "no":
			v.SetBool(false)
		case "1", "on", "true", "yes":
			v.SetBool(true)
		default:
			return "validation.boolean"
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if s == "" {
			return ""
		}
		n, err := strconv.ParseInt(s, 10, v.Type().Bits())
		if err != nil {
			return "validation.integer"
		}
		v.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if s == "" {
			return ""
		}
		n, err := strconv.ParseUint(s, 10, v.Type().Bits())
		if err != nil {
			return "validation.integer"
		}
		v.SetUint(n)
	case reflect.Float32, reflect.Float64:
		if s == "" {
			return ""
		}
		f, err := strconv.ParseFloat(s, v.Type().Bits())
		// ParseFloat takes "NaN" and "Inf" too, which JSON cannot send and
		// which pass any rule that does not bound the field (#546).
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return "validation.float"
		}
		v.SetFloat(f)
	default:
		panic(fmt.Sprintf("validate: cannot bind a form value into %s", v.Type()))
	}
	return ""
}
