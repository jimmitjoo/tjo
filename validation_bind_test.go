package tjo_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/api"
	"github.com/jimmitjoo/tjo/tjotest"
	"github.com/jimmitjoo/tjo/validate"
)

type signupForm struct {
	Email    string `form:"email" json:"email" validate:"required,email"`
	Password string `form:"password" json:"password" validate:"required,min=8"`
	Age      *int   `form:"age" json:"age" validate:"required,min=18"`
}

func formApp(t *testing.T) *tjotest.App {
	app := tjotest.New(t, func(g *tjo.Tjo) {
		g.Views = fstest.MapFS{"signup.html": {Data: []byte(
			`email=[{{ index .Old "email" }}] pw=[{{ index .Old "password" }}] ` +
				`emailErr=[{{ index .Errors "email" }}] ageErr=[{{ index .Errors "age" }}]`)}}
	})

	app.HTTP.Router.Get("/signup", func(w http.ResponseWriter, r *http.Request) {
		if err := app.HTTP.Render.Page(w, r, "signup", nil); err != nil {
			t.Error(err)
		}
	})
	app.HTTP.Router.Post("/signup", func(w http.ResponseWriter, r *http.Request) {
		_, err := validate.Bind[signupForm](app.Validate, r)
		var errs validate.Errors
		if errors.As(err, &errs) {
			app.RedirectWithErrors(w, r, "/signup", errs)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	app.HTTP.Router.Post("/api/signup", func(w http.ResponseWriter, r *http.Request) {
		_, err := validate.Bind[signupForm](app.Validate, r)
		var errs validate.Errors
		if errors.As(err, &errs) {
			api.Invalid(w, errs)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return app
}

// A form that fails validation redirects back, and the page it lands on shows
// each field's message and what was typed, except the password. Before
// #147 the generated register handler stored its errors under a session key
// nothing read, so the page came back blank.
func TestAFailedFormComesBackWithItsErrorsAndOldInput(t *testing.T) {
	app := formApp(t)

	res := app.Post("/signup", url.Values{"email": {"not-an-email"}, "password": {"hunter2hunter2"}, "age": {"abc"}})
	if res.Code != http.StatusSeeOther || res.Header().Get("Location") != "/signup" {
		t.Fatalf("POST = %d to %q, want 303 to /signup", res.Code, res.Header().Get("Location"))
	}

	page := app.Get("/signup").Body.String()
	for _, want := range []string{"email=[not-an-email]", "emailErr=[Invalid email address]", "pw=[]"} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q:\n%s", want, page)
		}
	}
	if strings.Contains(page, "hunter2") {
		t.Errorf("the password was flashed back into the page:\n%s", page)
	}
	// A value that does not convert is a field error, not a 400.
	if !strings.Contains(page, "ageErr=[This field must be an integer]") {
		t.Errorf("a non-numeric age was not reported on its field:\n%s", page)
	}

	// Flashed: the next page view no longer has them.
	if again := app.Get("/signup").Body.String(); strings.Contains(again, "not-an-email") {
		t.Errorf("errors and old input outlived one page view:\n%s", again)
	}
}

func TestAValidFormPasses(t *testing.T) {
	app := formApp(t)
	res := app.Post("/signup", url.Values{"email": {"a@example.com"}, "password": {"longenough"}, "age": {"30"}})
	if res.Code != http.StatusNoContent {
		t.Fatalf("POST = %d: %s", res.Code, res.Body.String())
	}
}

// The same struct bound from JSON on an API route answers 422 naming the field.
func TestAnAPIRequestThatFailsValidationIs422WithTheField(t *testing.T) {
	app := formApp(t)

	req := httptest.NewRequest(http.MethodPost, "/api/signup", strings.NewReader(`{"email":"nope","password":"longenough","age":30,"unknown":1}`))
	req.Header.Set("Content-Type", "application/json")
	res := app.Do(req)
	if res.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", res.Code, res.Body.String())
	}

	if ct := res.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Fatalf("Content-Type = %q, want application/problem+json", ct)
	}

	var problem api.ProblemDetails
	if err := json.Unmarshal(res.Body.Bytes(), &problem); err != nil {
		t.Fatal(err)
	}
	if problem.Status != http.StatusUnprocessableEntity || problem.Code != "VALIDATION_ERROR" ||
		len(problem.Errors) != 1 || problem.Errors[0].Field != "email" {
		t.Fatalf("body = %s", res.Body.String())
	}
}

// Malformed JSON is the client's mistake in a different way: 400, not 422.
func TestMalformedJSONIsNotAValidationError(t *testing.T) {
	app := formApp(t)
	req := httptest.NewRequest(http.MethodPost, "/api/signup", strings.NewReader(`{"email":`))
	req.Header.Set("Content-Type", "application/json")
	if res := app.Do(req); res.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", res.Code)
	}
}
