package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/validate"
)

// ProblemError is an error meant for the client: Handle answers it as an RFC
// 9457 ProblemDetails response (application/problem+json) with its status,
// code, and message (plus optional Type, Title, Instance, and Details). Any
// other error a handler returns becomes a 500 with a generic detail whose
// underlying message is logged and never sent.
type ProblemError struct {
	Status   int
	Code     string
	Message  string
	Type     string
	Title    string
	Instance string
	Details  map[string]any
}

func (p *ProblemError) Error() string { return p.Code + ": " + p.Message }

// Problem returns a ProblemError.
//
//	return Order{}, api.Problem(http.StatusConflict, "OUT_OF_STOCK", "That item is sold out")
func Problem(status int, code, message string) error {
	return &ProblemError{Status: status, Code: code, Message: message}
}

// paramTags are the struct tags that bind a field from somewhere other than
// the body. Such fields are set by the server from the request line and
// headers, after the body, so a body cannot override them.
var paramTags = []string{"path", "query", "header"}

// Handle turns a typed function into a described handler. In is bound from
// the request (the body by its json or form tags, and fields tagged path,
// query or header from those) and validated with v; Out is written in the
// standard envelope with op.Status (200 when zero).
//
//	type createOrder struct {
//	    ShopID int    `path:"shop"`
//	    Email  string `json:"email" validate:"required,email"`
//	}
//	r.Method("POST", "/shops/{shop}/orders", api.Handle(app.Validate,
//	    api.Op{Summary: "Create an order", Status: http.StatusCreated}, h.CreateOrder))
//
// The OpenAPI description is derived from In and Out: the request body,
// query and header parameters with their validation rules, the success body,
// and 400 and 422. Fields of Op that are set win over what is derived.
func Handle[In, Out any](v *validate.Validator, op Op, fn func(ctx context.Context, in In) (Out, error)) http.Handler {
	if v == nil {
		panic("api: Handle needs a validator, such as app.Validate")
	}
	inType := reflect.TypeOf((*In)(nil)).Elem()
	if inType.Kind() != reflect.Struct {
		panic("api: Handle needs a struct for its input, got " + inType.String())
	}
	// A malformed rule fails at startup, not on the first request.
	for i := 0; i < inType.NumField(); i++ {
		if _, err := validate.Parse(inType.Field(i).Tag.Get("validate")); err != nil {
			panic(fmt.Sprintf("api: %s.%s: %v", inType.Name(), inType.Field(i).Name, err))
		}
	}
	status := op.Status
	if status == 0 {
		status = http.StatusOK
	}
	// 204 has no body by definition, so its Out is struct{} and it is not
	// described as having one.
	noContent := status == http.StatusNoContent
	if op.Response == nil && !noContent {
		op.Response = Envelope[Out]{}
	}
	describe(&op, inType)

	return Describe(op, func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		var in In

		var errs validate.Errors
		if hasBody(r) {
			err := validate.Decode(r, &in)
			switch {
			case err == nil:
			case errors.As(err, &errs):
			case errors.Is(err, validate.ErrBadRequest):
				_ = ErrorFor(w, r, http.StatusBadRequest, "BAD_REQUEST", "The request body could not be read", nil)
				return
			default:
				internalError(w, r, err)
				return
			}
		}

		// Whatever the body said about server-side fields, value or
		// conversion error, is discarded before they are read from where
		// they belong.
		rv := reflect.ValueOf(&in).Elem()
		for i := 0; i < inType.NumField(); i++ {
			if sf := inType.Field(i); isParam(sf) {
				rv.Field(i).SetZero()
				delete(errs, validate.ClientName(sf))
			}
		}
		errs = merge(errs, validate.DecodeValues(ctx, &in, "path", pathValues(r, inType)))
		errs = merge(errs, validate.DecodeValues(ctx, &in, "query", r.URL.Query()))
		errs = merge(errs, validate.DecodeValues(ctx, &in, "header", headerValues(r, inType)))

		var invalid validate.Errors
		if err := v.Check(ctx, &in, errs); err != nil {
			if errors.As(err, &invalid) {
				_ = WriteProblemFor(w, r, invalidProblem(invalid))
				return
			}
			internalError(w, r, err)
			return
		}

		out, err := fn(ctx, in)
		if err != nil {
			var problem *ProblemError
			var hp httpProblem
			switch {
			case errors.As(err, &invalid):
				_ = WriteProblemFor(w, r, invalidProblem(invalid))
			case errors.As(err, &problem):
				if writeErr := WriteProblemFor(w, r, ProblemDetails{
					Type:     problem.Type,
					Title:    problem.Title,
					Status:   problem.Status,
					Detail:   problem.Message,
					Instance: problem.Instance,
					Code:     problem.Code,
					Details:  problem.Details,
				}); writeErr != nil {
					internalError(w, r, writeErr)
				}
			case errors.As(err, &hp):
				st, code, msg := hp.HTTPProblem()
				if writeErr := ErrorFor(w, r, st, code, msg, nil); writeErr != nil {
					internalError(w, r, writeErr)
				}
			default:
				internalError(w, r, err)
			}
			return
		}
		if noContent {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		JSON(w, status, out)
	})
}

// httpProblem lets domain packages (such as database.ListSpecError) surface a
// structured HTTP error through api.Handle without api importing them (#395).
type httpProblem interface {
	HTTPProblem() (status int, code, message string)
}

func internalError(w http.ResponseWriter, r *http.Request, err error) {
	slog.Error("api: handler failed", "method", r.Method, "path", r.URL.Path, "error", err)
	_ = ErrorFor(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Internal server error", nil)
}

// hasBody is true for any body that may have bytes: ContentLength is -1 for
// chunked requests and for HTTP/2 requests without a declared length.
func hasBody(r *http.Request) bool {
	return r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0
}

func isParam(sf reflect.StructField) bool {
	for _, tag := range paramTags {
		if name, _, _ := strings.Cut(sf.Tag.Get(tag), ","); name != "" && name != "-" {
			return true
		}
	}
	return false
}

func pathValues(r *http.Request, t reflect.Type) map[string][]string {
	values := map[string][]string{}
	for i := 0; i < t.NumField(); i++ {
		if name := t.Field(i).Tag.Get("path"); name != "" {
			v := chi.URLParam(r, name)
			if v == "" {
				v = r.PathValue(name) // the standard library's ServeMux
			}
			if v != "" {
				values[name] = []string{v}
			}
		}
	}
	return values
}

func headerValues(r *http.Request, t reflect.Type) map[string][]string {
	values := map[string][]string{}
	for i := 0; i < t.NumField(); i++ {
		if name := t.Field(i).Tag.Get("header"); name != "" {
			if v := r.Header.Values(name); len(v) > 0 {
				values[name] = v
			}
		}
	}
	return values
}

func merge(a, b validate.Errors) validate.Errors {
	for k, msg := range b {
		if a == nil {
			a = validate.Errors{}
		}
		if _, done := a[k]; !done {
			a[k] = msg
		}
	}
	return a
}

// describe fills what op leaves empty from the handler's types.
func describe(op *Op, in reflect.Type) {
	hasBodyFields := false
	for i := 0; i < in.NumField(); i++ {
		sf := in.Field(i)
		if !sf.IsExported() {
			continue
		}
		if !isParam(sf) {
			if sf.Tag.Get("json") != "-" {
				hasBodyFields = true
			}
			continue
		}
		for _, where := range []string{"query", "header"} {
			name, _, _ := strings.Cut(sf.Tag.Get(where), ",")
			if name == "" || name == "-" || hasParam(op.Params, where, name) {
				continue
			}
			rules, _ := validate.Parse(sf.Tag.Get("validate"))
			ft := sf.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			op.Params = append(op.Params, Parameter{
				Name:     name,
				In:       where,
				Required: slices.ContainsFunc(rules, func(r validate.Rule) bool { return r.Name == "required" }),
				Type:     reflect.Zero(ft).Interface(),
			})
		}
	}
	if op.Request == nil && hasBodyFields {
		op.Request = reflect.Zero(in).Interface()
	}
	for _, code := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		if !slices.Contains(op.Errors, code) {
			op.Errors = append(op.Errors, code)
		}
	}
}

func hasParam(params []Parameter, in, name string) bool {
	for _, p := range params {
		where := p.In
		if where == "" {
			where = "query"
		}
		if where == in && p.Name == name {
			return true
		}
	}
	return false
}
