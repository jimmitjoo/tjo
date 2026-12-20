package api

import (
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestJSON(t *testing.T) {
	tests := []struct {
		name   string
		status int
		data   interface{}
		opts   []ResponseOption
		want   Response
	}{
		{
			name:   "success response",
			status: http.StatusOK,
			data:   map[string]string{"message": "success"},
			want: Response{
				Success: true,
				Data:    map[string]string{"message": "success"},
			},
		},
		{
			name:   "error response",
			status: http.StatusBadRequest,
			data:   nil,
			want: Response{
				Success: false,
				Data:    nil,
			},
		},
		{
			name:   "with pagination",
			status: http.StatusOK,
			data:   []string{"item1", "item2"},
			opts:   []ResponseOption{WithPagination(1, 10, 100)},
			want: Response{
				Success: true,
				Data:    []string{"item1", "item2"},
				Meta: &Meta{
					Page:       1,
					PerPage:    10,
					Total:      100,
					TotalPages: 10,
				},
			},
		},
		{
			name:   "with request ID",
			status: http.StatusOK,
			data:   "test",
			opts:   []ResponseOption{WithRequestID("req-123")},
			want: Response{
				Success: true,
				Data:    "test",
				Meta:    &Meta{RequestID: "req-123"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			err := JSON(w, tt.status, tt.data, tt.opts...)
			if err != nil {
				t.Fatalf("JSON() error = %v", err)
			}

			if w.Code != tt.status {
				t.Errorf("JSON() status = %v, want %v", w.Code, tt.status)
			}

			var got Response
			if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
				t.Fatalf("Failed to decode response: %v", err)
			}

			if got.Success != tt.want.Success {
				t.Errorf("JSON() Success = %v, want %v", got.Success, tt.want.Success)
			}

			if tt.want.Meta != nil {
				if got.Meta == nil {
					t.Errorf("JSON() Meta = nil, want %v", tt.want.Meta)
				} else {
					if got.Meta.Page != tt.want.Meta.Page {
						t.Errorf("JSON() Meta.Page = %v, want %v", got.Meta.Page, tt.want.Meta.Page)
					}
					if got.Meta.RequestID != tt.want.Meta.RequestID {
						t.Errorf("JSON() Meta.RequestID = %v, want %v", got.Meta.RequestID, tt.want.Meta.RequestID)
					}
				}
			}
		})
	}
}

func TestXML(t *testing.T) {
	w := httptest.NewRecorder()
	// Use a struct for XML serialization
	type TestData struct {
		Message string `xml:"message"`
	}
	data := TestData{Message: "test"}

	err := XML(w, http.StatusOK, data, WithVersion("v1"))
	if err != nil {
		t.Fatalf("XML() error = %v", err)
	}

	if w.Header().Get("Content-Type") != "application/xml" {
		t.Errorf("XML() Content-Type = %v, want application/xml", w.Header().Get("Content-Type"))
	}

	var got Response
	if err := xml.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("Failed to decode XML response: %v", err)
	}

	if !got.Success {
		t.Errorf("XML() Success = false, want true")
	}

	if got.Meta == nil || got.Meta.Version != "v1" {
		t.Errorf("XML() Meta.Version = %v, want v1", got.Meta.Version)
	}
}

func TestError(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		code    string
		message string
		details map[string]interface{}
	}{
		{
			name:    "basic error",
			status:  http.StatusBadRequest,
			code:    "BAD_REQUEST",
			message: "Invalid request",
			details: nil,
		},
		{
			name:    "error with details",
			status:  http.StatusUnprocessableEntity,
			code:    "VALIDATION_ERROR",
			message: "Validation failed",
			details: map[string]interface{}{
				"field": "email",
				"error": "invalid format",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			err := Error(w, tt.status, tt.code, tt.message, tt.details)
			if err != nil {
				t.Fatalf("Error() error = %v", err)
			}

			if w.Code != tt.status {
				t.Errorf("Error() status = %v, want %v", w.Code, tt.status)
			}

			if ct := w.Header().Get("Content-Type"); ct != problemJSONContentType {
				t.Errorf("Error() Content-Type = %q, want %q", ct, problemJSONContentType)
			}

			var got ProblemDetails
			if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
				t.Fatalf("Failed to decode response: %v", err)
			}

			if got.Type != defaultProblemType || got.Title != http.StatusText(tt.status) || got.Status != tt.status {
				t.Errorf("Error() RFC 9457 fields = %+v, want type=%q title=%q status=%d", got, defaultProblemType, http.StatusText(tt.status), tt.status)
			}

			if got.Code != tt.code {
				t.Errorf("Error() Code = %v, want %v", got.Code, tt.code)
			}

			if got.Detail != tt.message {
				t.Errorf("Error() Detail = %v, want %v", got.Detail, tt.message)
			}
		})
	}
}

func TestValidationErrors(t *testing.T) {
	w := httptest.NewRecorder()
	errors := []ValidationError{
		{Field: "email", Message: "invalid format", Value: "notanemail"},
		{Field: "age", Message: "must be positive", Value: "-5"},
	}

	err := ValidationErrors(w, errors)
	if err != nil {
		t.Fatalf("ValidationErrors() error = %v", err)
	}

	if w.Code != http.StatusBadRequest {
		t.Errorf("ValidationErrors() status = %v, want %v", w.Code, http.StatusBadRequest)
	}

	if ct := w.Header().Get("Content-Type"); ct != problemJSONContentType {
		t.Errorf("ValidationErrors() Content-Type = %q, want %q", ct, problemJSONContentType)
	}

	var got ProblemDetails
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if got.Code != "VALIDATION_ERROR" {
		t.Errorf("ValidationErrors() Code = %v, want VALIDATION_ERROR", got.Code)
	}

	if len(got.Errors) != 2 {
		t.Fatalf("ValidationErrors() Errors count = %v, want 2", len(got.Errors))
	}
	if got.Errors[0].Field != "email" || got.Errors[1].Field != "age" {
		t.Errorf("ValidationErrors() Errors = %+v", got.Errors)
	}
}

func TestHelperFunctions(t *testing.T) {
	t.Run("NotFound", func(t *testing.T) {
		w := httptest.NewRecorder()
		NotFound(w, "Resource not found")

		if w.Code != http.StatusNotFound {
			t.Errorf("NotFound() status = %v, want %v", w.Code, http.StatusNotFound)
		}

		var got ProblemDetails
		json.NewDecoder(w.Body).Decode(&got)
		if got.Code != "NOT_FOUND" || got.Status != http.StatusNotFound {
			t.Errorf("NotFound() problem = %+v, want NOT_FOUND", got)
		}
	})

	t.Run("Unauthorized", func(t *testing.T) {
		w := httptest.NewRecorder()
		Unauthorized(w, "")

		if w.Code != http.StatusUnauthorized {
			t.Errorf("Unauthorized() status = %v, want %v", w.Code, http.StatusUnauthorized)
		}

		var got ProblemDetails
		json.NewDecoder(w.Body).Decode(&got)
		if got.Detail != "Unauthorized" {
			t.Errorf("Unauthorized() default detail = %v, want Unauthorized", got.Detail)
		}
	})

	t.Run("Forbidden", func(t *testing.T) {
		w := httptest.NewRecorder()
		Forbidden(w, "Access denied")

		if w.Code != http.StatusForbidden {
			t.Errorf("Forbidden() status = %v, want %v", w.Code, http.StatusForbidden)
		}
	})

	t.Run("InternalServerError", func(t *testing.T) {
		w := httptest.NewRecorder()
		InternalServerError(w, "")

		if w.Code != http.StatusInternalServerError {
			t.Errorf("InternalServerError() status = %v, want %v", w.Code, http.StatusInternalServerError)
		}

		var got ProblemDetails
		json.NewDecoder(w.Body).Decode(&got)
		if got.Detail != "Internal server error" {
			t.Errorf("InternalServerError() default detail = %v, want Internal server error", got.Detail)
		}
	})

	t.Run("Created", func(t *testing.T) {
		w := httptest.NewRecorder()
		Created(w, map[string]int{"id": 123})

		if w.Code != http.StatusCreated {
			t.Errorf("Created() status = %v, want %v", w.Code, http.StatusCreated)
		}
	})

	t.Run("NoContent", func(t *testing.T) {
		w := httptest.NewRecorder()
		NoContent(w)

		if w.Code != http.StatusNoContent {
			t.Errorf("NoContent() status = %v, want %v", w.Code, http.StatusNoContent)
		}

		if w.Body.Len() != 0 {
			t.Errorf("NoContent() body length = %v, want 0", w.Body.Len())
		}
	})

	t.Run("RawJSON", func(t *testing.T) {
		w := httptest.NewRecorder()
		data := map[string]string{"raw": "data"}
		RawJSON(w, http.StatusOK, data)

		if w.Header().Get("Content-Type") != "application/json" {
			t.Errorf("RawJSON() Content-Type = %v, want application/json", w.Header().Get("Content-Type"))
		}

		var got map[string]string
		json.NewDecoder(w.Body).Decode(&got)
		if got["raw"] != "data" {
			t.Errorf("RawJSON() data = %v, want raw:data", got)
		}
	})
}

func TestWithPagination(t *testing.T) {
	resp := &Response{}
	opt := WithPagination(2, 25, 150)
	opt(resp)

	if resp.Meta == nil {
		t.Fatal("WithPagination() Meta = nil")
	}

	if resp.Meta.Page != 2 {
		t.Errorf("WithPagination() Page = %v, want 2", resp.Meta.Page)
	}

	if resp.Meta.PerPage != 25 {
		t.Errorf("WithPagination() PerPage = %v, want 25", resp.Meta.PerPage)
	}

	if resp.Meta.Total != 150 {
		t.Errorf("WithPagination() Total = %v, want 150", resp.Meta.Total)
	}

	if resp.Meta.TotalPages != 6 {
		t.Errorf("WithPagination() TotalPages = %v, want 6", resp.Meta.TotalPages)
	}
}

// An error with details could not be written as XML: encoding/xml cannot
// marshal the map in ProblemDetails.Details, so XML returned an error and the
// client got a status line and a cut-off body (staticcheck SA1026, #333).
func TestXMLErrorWithDetails(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept", "application/problem+xml")
	w := httptest.NewRecorder()
	err := WriteProblemFor(w, req, ProblemDetails{
		Status: http.StatusBadRequest,
		Code:   "VALIDATION_ERROR",
		Detail: "Validation failed",
		Errors: []ValidationError{{Field: "email", Message: "is required"}},
		Details: map[string]any{
			"zebra":   "last",
			"attempt": 2,
		},
	})
	if err != nil {
		t.Fatalf("WriteProblemFor() error = %v", err)
	}
	if ct := w.Header().Get("Content-Type"); ct != problemXMLContentType {
		t.Fatalf("Content-Type = %q, want %q", ct, problemXMLContentType)
	}
	body := w.Body.String()
	for _, want := range []string{
		`xmlns="urn:ietf:rfc:7807"`,
		"<code>VALIDATION_ERROR</code>",
		`<detail name="attempt">2</detail>`,
		`<detail name="zebra">last</detail>`,
		"<field>email</field>",
		"<message>is required</message>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("XML body lacks %q:\n%s", want, body)
		}
	}
	if strings.Index(body, `name="attempt"`) > strings.Index(body, `name="zebra"`) {
		t.Errorf("details are not in key order:\n%s", body)
	}
}

// Regression (#476): Error used to read Accept from w.Header() instead of
// r.Header, so XML responses were unreachable on real HTTP requests. ErrorFor
// and ValidationErrorsFor negotiate JSON vs XML from the request's Accept
// header through the router.
func TestErrorForAcceptNegotiationThroughRouter(t *testing.T) {
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Vary", "Origin")
			next.ServeHTTP(w, req)
		})
	})
	r.Get("/fail", func(w http.ResponseWriter, req *http.Request) {
		_ = ErrorFor(w, req, http.StatusBadRequest, "INVALID_ID", "The id must be a number.",
			map[string]interface{}{"field": "id"})
	})
	r.Post("/validate", func(w http.ResponseWriter, req *http.Request) {
		_ = ValidationErrorsFor(w, req, []ValidationError{
			{Field: "name", Message: "A name is required."},
		})
	})

	cases := []struct {
		name    string
		accept  []string
		wantXML bool
	}{
		{name: "no accept header defaults to JSON", accept: nil, wantXML: false},
		{name: "wildcard defaults to JSON", accept: []string{"*/*"}, wantXML: false},
		{name: "application/json", accept: []string{"application/json"}, wantXML: false},
		{name: "application/problem+json", accept: []string{"application/problem+json"}, wantXML: false},
		{name: "application/xml", accept: []string{"application/xml"}, wantXML: true},
		{name: "application/problem+xml", accept: []string{"application/problem+xml"}, wantXML: true},
		{name: "application/xml with charset param", accept: []string{"application/xml; charset=utf-8"}, wantXML: true},
		{name: "text/xml and application/xml", accept: []string{"text/xml, application/xml"}, wantXML: true},
		{name: "text/xml only", accept: []string{"text/xml"}, wantXML: true},
		{name: "uppercase APPLICATION/XML", accept: []string{"APPLICATION/XML"}, wantXML: true},
		{name: "xml higher q than json", accept: []string{"application/json;q=0.5, application/xml;q=0.9"}, wantXML: true},
		{name: "json higher q than xml", accept: []string{"application/json;q=0.9, application/xml;q=0.5"}, wantXML: false},
		{name: "equal q ties to JSON", accept: []string{"application/json, application/xml"}, wantXML: false},
		{name: "xml explicitly rejected with q=0", accept: []string{"application/xml;q=0"}, wantXML: false},
		{name: "browser accept header prefers JSON over xml fallback", accept: []string{"text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"}, wantXML: false},
		{name: "xml preferred over lower-q text/html", accept: []string{"application/xml, text/html;q=0.5"}, wantXML: true},
		{name: "multiple Accept headers with xml", accept: []string{"text/plain", "application/xml"}, wantXML: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/fail", nil)
			for _, v := range tc.accept {
				req.Header.Add("Accept", v)
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			vary := rec.Header().Get("Vary")
			if !strings.Contains(vary, "Origin") || !strings.Contains(vary, "Accept") {
				t.Errorf("Vary = %q, want both Origin and Accept", vary)
			}

			if tc.wantXML {
				if ct := rec.Header().Get("Content-Type"); ct != problemXMLContentType {
					t.Fatalf("Content-Type = %q, want %q", ct, problemXMLContentType)
				}
				body := rec.Body.String()
				for _, want := range []string{`xmlns="urn:ietf:rfc:7807"`, "<code>INVALID_ID</code>", "<detail>The id must be a number.</detail>", `<detail name="field">id</detail>`} {
					if !strings.Contains(body, want) {
						t.Errorf("XML body missing %q:\n%s", want, body)
					}
				}
				var decoded struct {
					XMLName xml.Name `xml:"urn:ietf:rfc:7807 problem"`
					Status  int      `xml:"status"`
				}
				if err := xml.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
					t.Fatalf("XML response did not parse: %v\n%s", err, body)
				}
				if decoded.Status != http.StatusBadRequest {
					t.Errorf("XML status = %d, want 400", decoded.Status)
				}
			} else {
				if ct := rec.Header().Get("Content-Type"); ct != problemJSONContentType {
					t.Fatalf("Content-Type = %q, want %q", ct, problemJSONContentType)
				}
				var got ProblemDetails
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
					t.Fatalf("JSON response did not parse: %v\n%s", err, rec.Body.String())
				}
				if got.Code != "INVALID_ID" || got.Status != http.StatusBadRequest {
					t.Fatalf("JSON problem = %+v, want INVALID_ID", got)
				}
			}
		})
	}

	t.Run("ValidationErrorsFor answers XML when requested", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/validate", nil)
		req.Header.Set("Accept", "application/xml; charset=utf-8")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != problemXMLContentType {
			t.Fatalf("Content-Type = %q, want %q", ct, problemXMLContentType)
		}
		body := rec.Body.String()
		for _, want := range []string{`xmlns="urn:ietf:rfc:7807"`, "<code>VALIDATION_ERROR</code>", "<errors>", "<field>name</field>"} {
			if !strings.Contains(body, want) {
				t.Errorf("ValidationErrorsFor XML body missing %q:\n%s", want, body)
			}
		}
	})
}

// Regression (#476): Error is JSON-only and must not inspect w.Header().Get("Accept").
func TestErrorIgnoresResponseAcceptHeader(t *testing.T) {
	w := httptest.NewRecorder()
	w.Header().Set("Accept", "application/xml")
	if err := Error(w, http.StatusBadRequest, "BAD", "bad", nil); err != nil {
		t.Fatalf("Error: %v", err)
	}
	if ct := w.Header().Get("Content-Type"); ct != problemJSONContentType {
		t.Fatalf("Content-Type = %q, want %q", ct, problemJSONContentType)
	}
}

// Regression (#476): API middleware and NotFound/MethodNotAllowed handlers
// negotiate XML errors when the client sends Accept: application/xml.
func TestAPIMiddlewareNegotiatesXMLErrors(t *testing.T) {
	a := New(nil)
	a.Router.Use(ErrorHandler(false))
	a.Router.Use(ContentTypeJSON)
	a.SetupRoutes()
	a.Router.Post("/panic", func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	})

	t.Run("404 negotiates XML", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/missing", nil)
		req.Header.Set("Accept", "application/xml")
		rec := httptest.NewRecorder()
		a.Router.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound || rec.Header().Get("Content-Type") != problemXMLContentType {
			t.Fatalf("got (%d, %q), want (404, %s)", rec.Code, rec.Header().Get("Content-Type"), problemXMLContentType)
		}
	})

	t.Run("405 negotiates XML", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/health", nil)
		req.Header.Set("Accept", "application/xml")
		rec := httptest.NewRecorder()
		a.Router.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Content-Type") != problemXMLContentType {
			t.Fatalf("got (%d, %q), want (405, %s)", rec.Code, rec.Header().Get("Content-Type"), problemXMLContentType)
		}
	})

	t.Run("415 negotiates XML", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/panic", strings.NewReader("plain"))
		req.Header.Set("Content-Type", "text/plain")
		req.Header.Set("Accept", "text/xml, application/xml")
		rec := httptest.NewRecorder()
		a.Router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnsupportedMediaType || rec.Header().Get("Content-Type") != problemXMLContentType {
			t.Fatalf("got (%d, %q), want (415, %s)", rec.Code, rec.Header().Get("Content-Type"), problemXMLContentType)
		}
	})

	t.Run("500 panic recovery negotiates XML", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/panic", strings.NewReader(`<ok/>`))
		req.Header.Set("Content-Type", "application/xml")
		req.Header.Set("Accept", "application/xml")
		rec := httptest.NewRecorder()
		a.Router.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError || rec.Header().Get("Content-Type") != problemXMLContentType {
			t.Fatalf("got (%d, %q), want (500, %s)", rec.Code, rec.Header().Get("Content-Type"), problemXMLContentType)
		}
	})
}
