# Validation

Rules go on the struct a request is bound into. One call decodes the request
and checks them; the result is either the struct, field errors, or a request
that could not be read at all.

```go
type checkoutForm struct {
	Email    string `form:"email" validate:"required,email,max=255"`
	Quantity *int   `form:"quantity" validate:"required,min=1,max=99"`
	Country  string `form:"country" validate:"required,in=SE|NO|DK|FI"`
	Company  string `form:"company"`
	VATID    string `form:"vat_id" validate:"required_with=company"`
	Terms    bool   `form:"terms" validate:"accepted"`
}

func (h *Handlers) Checkout(w http.ResponseWriter, r *http.Request) {
	form, err := validate.Bind[checkoutForm](h.App.Validate, r)
	var invalid validate.Errors
	switch {
	case errors.As(err, &invalid):
		h.App.RedirectWithErrors(w, r, "/checkout", invalid)
		return
	case errors.Is(err, validate.ErrBadRequest):
		h.App.ErrorStatus(w, http.StatusBadRequest)
		return
	case err != nil:
		h.App.Error500(w, r)
		return
	}
	// form is valid here
}
```

## Showing errors on a form

`RedirectWithErrors` answers 303 and keeps the messages and what was typed for
the next page render, once. In the template:

```html
<input name="email" value="{{ index .Old "email" }}">
{{ with index .Errors "email" }}<p class="error" role="alert">{{ . }}</p>{{ end }}
```

Fields named like passwords, secrets or tokens, files and values over 1 KB are
never flashed back:
a cookie session holds about 4 KB in all. On an edit page, prefer what was
typed after a failed submit and the stored value otherwise:

```html
<input name="title" value="{{ if .Errors }}{{ index .Old "title" }}{{ else }}{{ .Data.Post.Title }}{{ end }}">
<textarea name="content">{{ with index .Old "content" }}{{ . }}{{ else }}{{ .Data.Post.Content }}{{ end }}</textarea>
```

The textarea falls back to the stored content because a long value is not
flashed: an error on another field must not empty it.

## APIs

The same struct binds from JSON (by its `json` tags). Answer field errors with
422:

```go
if errors.As(err, &invalid) {
	api.Invalid(w, invalid)
	return
}
```

The body is an RFC 9457 Problem Details object (`application/problem+json`,
`api.ProblemDetails`) with `status: 422`, `code: "VALIDATION_ERROR"`, and
top-level `errors` as a list of `{field, message}`. Malformed
JSON, a duplicate key or a body over 1 MB wraps `validate.ErrBadRequest`:
answer 400. Unknown fields are ignored, so a newer client keeps working
against an older server.

## Rules

| Rule | Meaning |
|---|---|
| `required` | Not blank after trimming, not nil, not empty. A non-nil pointer is present even when it points at 0: use `*int` when 0 is a real answer. |
| `required_if=field:value` | Required when the sibling field equals value. |
| `required_with=field` | Required when the sibling field is not empty. |
| `accepted` | A ticked checkbox (`true`, `on`, `yes`, `1`). |
| `email` | One address, at most 254 bytes. |
| `url` | Absolute `http` or `https` URL. |
| `date` | `YYYY-MM-DD`. |
| `min=n`, `max=n` | Characters for strings (not bytes), length for slices, value for numbers. |
| `in=a\|b\|c` | One of the listed values. |
| `same=field` | Equal to a sibling, for confirmations. |
| `unique=table.column` | No row has this value. `unique=table.column:ID` ignores the row whose `id` is the struct's `ID` field, for updates. |
| `exists=table.column` | A row has this value. |

Rules other than `required`, `required_if`, `required_with` and `accepted`
skip an absent field (a blank string, a nil pointer, an empty slice): an empty
optional URL is no URL, not a bad one. A plain number or bool is never absent,
so `min=1` refuses 0; use a pointer for a number that may be left out. A value
that does not convert into its field (an age of "abc") is that field's error.

Fields are named by their `form` tag, else their `json` tag, else their
`path`, `query` or `header` tag, else the Go name,
and that is the key in `Errors`. A `form:"-"` field is never bound from the
request, so the handler can set it, as the blog starter does with the ID that
`unique` ignores.

`unique` is a pre-check for a friendly message. Two requests can both pass it
at the same moment, so keep the column's UNIQUE constraint. A database that
cannot answer comes back as an error, never as "already taken".

## Messages and languages

Messages are i18n keys (`validation.blank`, `validation.min_length` and so on)
translated with the request's printer. Override them in the application's
locale files like any other key.

## Custom rules

```go
app.Validate = validate.New(
	validate.WithDB(db, "postgres"),
	validate.WithRule("swedish_postcode", func(ctx context.Context, f validate.Field) (string, []any, bool) {
		s := strings.ReplaceAll(f.Value.String(), " ", "")
		return "validation.postcode", nil, len(s) == 5 && strings.Trim(s, "0123456789") == ""
	}),
)
```

A rule that cannot decide (a lookup that failed) calls `f.Abort(err)`, and the
error comes back from `Bind` instead of field errors.

## Mistakes in code

A malformed tag (`max=lots`), an unknown rule, or `unique` without a database
panics the first time the struct is validated. They are bugs in the program,
not in the input, and a rule that silently does nothing is worse than a crash
in the first test.

The older `app.Validator(...)` and `tjo.Validation` keep working for code
written before this package.
