package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/validate"
)

// TestReadJSONRejectsDuplicateKeys pins the strictness encoding/json does not
// provide and is not going to.
//
// json.Unmarshal silently takes the last occurrence of a repeated member, so
// {"role":"user","role":"admin"} decodes to "admin" with no error. Whenever
// anything else in the request path parses the same body (a proxy, a WAF, an
// audit log) and resolves the conflict the other way, the two disagree about
// what the request said.
//
// encoding/json/v2 rejects duplicates, but Go 1.27 keeps v1's semantics behind
// the v1 API deliberately, so this does not arrive on its own.
func TestReadJSONRejectsDuplicateKeys(t *testing.T) {
	t.Run("top level", func(t *testing.T) {
		var got struct {
			Role string `json:"role"`
		}
		r := httptest.NewRequest("POST", "/", strings.NewReader(`{"role":"user","role":"admin"}`))

		err := ReadJSON(httptest.NewRecorder(), r, &got)
		if !errors.Is(err, ErrDuplicateJSONKey) {
			t.Fatalf("err = %v, want ErrDuplicateJSONKey (decoded role=%q)", err, got.Role)
		}
	})

	t.Run("nested object", func(t *testing.T) {
		var got map[string]any
		r := httptest.NewRequest("POST", "/", strings.NewReader(`{"user":{"id":1,"id":2}}`))

		if err := ReadJSON(httptest.NewRecorder(), r, &got); !errors.Is(err, ErrDuplicateJSONKey) {
			t.Fatalf("err = %v, want ErrDuplicateJSONKey", err)
		}
	})

	t.Run("same name in sibling objects is fine", func(t *testing.T) {
		var got map[string]any
		r := httptest.NewRequest("POST", "/", strings.NewReader(`{"a":{"id":1},"b":{"id":2}}`))

		if err := ReadJSON(httptest.NewRecorder(), r, &got); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("inside an array", func(t *testing.T) {
		var got map[string]any
		r := httptest.NewRequest("POST", "/", strings.NewReader(`{"items":[{"k":1,"k":2}]}`))

		if err := ReadJSON(httptest.NewRecorder(), r, &got); !errors.Is(err, ErrDuplicateJSONKey) {
			t.Fatalf("err = %v, want ErrDuplicateJSONKey", err)
		}
	})

	t.Run("values are not mistaken for keys", func(t *testing.T) {
		var got map[string]any
		r := httptest.NewRequest("POST", "/", strings.NewReader(`{"role":"role","other":"role"}`))

		if err := ReadJSON(httptest.NewRecorder(), r, &got); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("ordinary payloads still decode", func(t *testing.T) {
		var got struct {
			Name string   `json:"name"`
			Tags []string `json:"tags"`
		}
		r := httptest.NewRequest("POST", "/", strings.NewReader(`{"name":"a","tags":["x","y"]}`))

		if err := ReadJSON(httptest.NewRecorder(), r, &got); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Name != "a" || len(got.Tags) != 2 {
			t.Fatalf("decoded wrong: %+v", got)
		}
	})

	t.Run("trailing content is rejected", func(t *testing.T) {
		var got map[string]any
		r := httptest.NewRequest("POST", "/", strings.NewReader(`{"a":1}{"b":2}`))

		if err := ReadJSON(httptest.NewRecorder(), r, &got); err == nil {
			t.Fatal("expected an error for a second object")
		}
	})

	t.Run("oversized body is rejected", func(t *testing.T) {
		var got map[string]any
		huge := `{"x":"` + strings.Repeat("a", DefaultMaxBodyBytes+1) + `"}`
		r := httptest.NewRequest("POST", "/", strings.NewReader(huge))

		if err := ReadJSON(httptest.NewRecorder(), r, &got); err == nil {
			t.Fatal("expected an error for body larger than DefaultMaxBodyBytes")
		}
	})
}

func TestRouterRejectsCaseVariantDuplicateJSONKeys(t *testing.T) {
	type payload struct {
		Role string `json:"role"`
	}

	bodies := []string{
		`{"role":"user","ROLE":"admin"}`,
		"{\"status\":\"ok\",\"\u017ftatus\":\"bad\"}",
		"{\"k\":1,\"\u212a\":2}",
	}

	t.Run("api.Handle through chi router", func(t *testing.T) {
		r := chi.NewRouter()
		r.Method(http.MethodPost, "/items", Handle(validate.New(), Op{Summary: "Create"}, func(_ context.Context, in payload) (payload, error) {
			return in, nil
		}))

		for _, body := range bodies {
			req := httptest.NewRequest(http.MethodPost, "/items", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("Handle(%s) = %d %s, want 400", body, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("JSONRequest middleware through chi router", func(t *testing.T) {
		r := chi.NewRouter()
		r.Use(JSONRequest(&payload{}))
		r.Post("/items", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})

		for _, body := range bodies {
			req := httptest.NewRequest(http.MethodPost, "/items", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("JSONRequest(%s) = %d %s, want 400", body, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("ReadJSON", func(t *testing.T) {
		for _, body := range bodies {
			var got payload
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			if err := ReadJSON(httptest.NewRecorder(), req, &got); !errors.Is(err, ErrDuplicateJSONKey) {
				t.Errorf("ReadJSON(%s) = %v, want ErrDuplicateJSONKey", body, err)
			}
		}
	})
}
