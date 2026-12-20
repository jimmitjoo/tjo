package api_test

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/api"
	"github.com/jimmitjoo/tjo/validate"
)

// Fail-first regression (#178 Decision A): every error helper in package api
// must emit RFC 9457 Problem Details (application/problem+json, or
// application/problem+xml with urn:ietf:rfc:7807 namespace when XML is
// negotiated), with auto-populated request_id on ErrorFor/Handle and generic
// 500 detail that never leaks internal errors.
func TestRFC9457ProblemDetailsWireFormat(t *testing.T) {
	t.Run("Error emits application/problem+json with RFC 9457 fields", func(t *testing.T) {
		rec := httptest.NewRecorder()
		if err := api.Error(rec, http.StatusConflict, "OUT_OF_STOCK", "That item is sold out", map[string]any{"sku": "A1"}); err != nil {
			t.Fatalf("Error: %v", err)
		}
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
			t.Fatalf("Content-Type = %q, want application/problem+json", ct)
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if body["type"] != "about:blank" || body["title"] != "Conflict" || body["status"] != float64(409) ||
			body["detail"] != "That item is sold out" || body["code"] != "OUT_OF_STOCK" {
			t.Fatalf("body = %#v, want RFC 9457 ProblemDetails", body)
		}
		if _, legacy := body["success"]; legacy {
			t.Errorf("legacy success field must not appear in RFC 9457 problem body: %#v", body)
		}
	})

	t.Run("ErrorFor negotiates application/problem+xml with urn:ietf:rfc:7807 and fills request_id", func(t *testing.T) {
		a := api.New(nil)
		a.Router.Get("/fail", func(w http.ResponseWriter, r *http.Request) {
			_ = api.ErrorFor(w, r, http.StatusBadRequest, "INVALID_ID", "The id must be a number.", map[string]any{"field": "id"})
		})

		// JSON request gets application/problem+json and request_id from reqid.
		reqJSON := httptest.NewRequest(http.MethodGet, "/fail", nil)
		reqJSON.Header.Set("Accept", "application/problem+json")
		recJSON := httptest.NewRecorder()
		a.Router.ServeHTTP(recJSON, reqJSON)
		if ct := recJSON.Header().Get("Content-Type"); ct != "application/problem+json" {
			t.Fatalf("JSON Content-Type = %q, want application/problem+json", ct)
		}
		var got map[string]any
		if err := json.Unmarshal(recJSON.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got["request_id"] == nil || got["request_id"] == "" {
			t.Errorf("ErrorFor did not populate request_id from router: %#v", got)
		}
		if _, hasInstance := got["instance"]; hasInstance {
			t.Errorf("Instance should remain empty by default: %#v", got)
		}

		// XML request gets application/problem+xml with urn:ietf:rfc:7807.
		reqXML := httptest.NewRequest(http.MethodGet, "/fail", nil)
		reqXML.Header.Set("Accept", "application/problem+xml")
		recXML := httptest.NewRecorder()
		a.Router.ServeHTTP(recXML, reqXML)
		if ct := recXML.Header().Get("Content-Type"); ct != "application/problem+xml" {
			t.Fatalf("XML Content-Type = %q, want application/problem+xml", ct)
		}
		var parsed struct {
			XMLName xml.Name `xml:"urn:ietf:rfc:7807 problem"`
			Type    string   `xml:"type"`
			Title   string   `xml:"title"`
			Status  int      `xml:"status"`
			Detail  string   `xml:"detail"`
			Code    string   `xml:"code"`
		}
		if err := xml.Unmarshal(recXML.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("unmarshal problem+xml: %v\nbody: %s", err, recXML.Body.String())
		}
		if parsed.Type != "about:blank" || parsed.Title != "Bad Request" || parsed.Status != 400 ||
			parsed.Detail != "The id must be a number." || parsed.Code != "INVALID_ID" {
			t.Errorf("parsed XML = %+v", parsed)
		}
	})

	t.Run("Handle 500 detail stays generic and never leaks internal error text", func(t *testing.T) {
		type in struct{}
		type out struct{}
		a := api.New(nil)
		a.Router.Method(http.MethodPost, "/boom", api.Handle(validate.New(), api.Op{Summary: "Boom"}, func(context.Context, in) (out, error) {
			return out{}, errors.New("pq: password authentication failed for user secret_db_role")
		}))

		req := httptest.NewRequest(http.MethodPost, "/boom", nil)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		a.Router.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
			t.Fatalf("Content-Type = %q, want application/problem+json", ct)
		}
		raw := rec.Body.String()
		if strings.Contains(raw, "secret_db_role") || strings.Contains(raw, "password") {
			t.Fatalf("500 response leaked internal error: %s", raw)
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["status"] != float64(500) || body["detail"] != "Internal server error" || body["request_id"] == "" {
			t.Errorf("500 body = %#v, want generic detail and non-empty request_id", body)
		}
	})

	t.Run("Invalid puts field errors in top-level errors array", func(t *testing.T) {
		rec := httptest.NewRecorder()
		if err := api.Invalid(rec, validate.Errors{"email": "must be a valid email"}); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
			t.Fatalf("Content-Type = %q, want application/problem+json", ct)
		}
		var body struct {
			Type   string                `json:"type"`
			Title  string                `json:"title"`
			Status int                   `json:"status"`
			Code   string                `json:"code"`
			Errors []api.ValidationError `json:"errors"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Status != 422 || body.Code != "VALIDATION_ERROR" || len(body.Errors) != 1 || body.Errors[0].Field != "email" {
			t.Errorf("Invalid body = %+v", body)
		}
	})

	t.Run("OpenAPI emits application/problem+json and ProblemDetails schema", func(t *testing.T) {
		a := api.New(nil)
		op := api.Op{Summary: "Get", Response: api.Envelope[string]{}, Errors: []int{http.StatusNotFound}}
		a.Router.Method(http.MethodGet, "/x", api.Describe(op, func(w http.ResponseWriter, r *http.Request) {
			_ = api.NotFound(w, "missing")
		}))
		doc, err := api.OpenAPI(a.Router, api.Info{Title: "Test", Version: "1.0.0"})
		if err != nil {
			t.Fatal(err)
		}
		resp404 := doc.Paths["/x"]["get"].Responses["404"]
		if resp404 == nil || resp404.Content["application/problem+json"].Schema == nil {
			t.Fatalf("404 response missing application/problem+json content: %+v", resp404)
		}
		if _, ok := doc.Components.Schemas["ProblemDetails"]; !ok {
			t.Fatalf("Components.Schemas missing ProblemDetails: %+v", doc.Components.Schemas)
		}
		// CheckResponse must accept RFC 9457 and reject the old envelope.
		rec := httptest.NewRecorder()
		a.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
		if err := api.CheckResponse(op, rec.Code, rec.Body.Bytes()); err != nil {
			t.Errorf("CheckResponse rejected RFC 9457 body: %v", err)
		}
		legacy := []byte(`{"success":false,"error":{"code":"NOT_FOUND","message":"missing"},"timestamp":1}`)
		if err := api.CheckResponse(op, http.StatusNotFound, legacy); err == nil {
			t.Error("CheckResponse accepted legacy error envelope, want error")
		}
	})

	t.Run("WriteProblem and WriteProblemFor reject statuses outside 400..599", func(t *testing.T) {
		for _, bad := range []int{0, 200, 204, 399, 600, -1} {
			rec := httptest.NewRecorder()
			if err := api.WriteProblem(rec, api.ProblemDetails{Status: bad, Detail: "nope"}); err == nil {
				t.Errorf("WriteProblem(status=%d) = nil, want error", bad)
			}
			if rec.Body.Len() != 0 || rec.Header().Get("Content-Type") != "" {
				t.Errorf("WriteProblem(status=%d) wrote response on error: ct=%q body=%q", bad, rec.Header().Get("Content-Type"), rec.Body.String())
			}

			recFor := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/x", nil)
			if err := api.WriteProblemFor(recFor, req, api.ProblemDetails{Status: bad, Detail: "nope"}); err == nil {
				t.Errorf("WriteProblemFor(status=%d) = nil, want error", bad)
			}
			if recFor.Body.Len() != 0 || recFor.Header().Get("Content-Type") != "" {
				t.Errorf("WriteProblemFor(status=%d) wrote response on error: ct=%q body=%q", bad, recFor.Header().Get("Content-Type"), recFor.Body.String())
			}
		}
	})

	t.Run("WriteProblem preserves custom Type, Title, Instance, and Details", func(t *testing.T) {
		rec := httptest.NewRecorder()
		err := api.WriteProblem(rec, api.ProblemDetails{
			Type:     "https://example.com/probs/out-of-stock",
			Title:    "Item out of stock",
			Status:   http.StatusConflict,
			Detail:   "SKU A1 has 0 units available",
			Instance: "/orders/99",
			Code:     "OUT_OF_STOCK",
			Details:  map[string]any{"sku": "A1"},
		})
		if err != nil {
			t.Fatalf("WriteProblem: %v", err)
		}
		var got api.ProblemDetails
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Type != "https://example.com/probs/out-of-stock" || got.Title != "Item out of stock" ||
			got.Instance != "/orders/99" || got.Code != "OUT_OF_STOCK" || got.Details["sku"] != "A1" {
			t.Errorf("custom ProblemDetails = %+v", got)
		}
	})

	t.Run("WriteProblemFor preserves multiple existing Vary header values", func(t *testing.T) {
		rec := httptest.NewRecorder()
		rec.Header().Add("Vary", "Cookie")
		rec.Header().Add("Vary", "Origin")
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		if err := api.WriteProblemFor(rec, req, api.ProblemDetails{Status: http.StatusUnauthorized, Detail: "nope"}); err != nil {
			t.Fatalf("WriteProblemFor: %v", err)
		}
		joined := strings.Join(rec.Header().Values("Vary"), ", ")
		for _, want := range []string{"Cookie", "Origin", "Accept"} {
			if !strings.Contains(joined, want) {
				t.Errorf("Vary = %q, missing %q", joined, want)
			}
		}
	})

	t.Run("Idempotency errors negotiate Accept and include request_id", func(t *testing.T) {
		a := api.New(nil)
		a.Router.With(api.Idempotency(nil)).Post("/charges", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodPost, "/charges", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/xml")
		rec := httptest.NewRecorder()
		a.Router.ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503; body: %s", rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/problem+xml" {
			t.Fatalf("Content-Type = %q, want application/problem+xml; body: %s", ct, rec.Body.String())
		}
		var parsed struct {
			XMLName   xml.Name `xml:"urn:ietf:rfc:7807 problem"`
			Status    int      `xml:"status"`
			Code      string   `xml:"code"`
			RequestID string   `xml:"request_id"`
		}
		if err := xml.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("unmarshal problem+xml: %v\nbody: %s", err, rec.Body.String())
		}
		if parsed.Status != http.StatusServiceUnavailable || parsed.Code != "IDEMPOTENCY_UNAVAILABLE" {
			t.Errorf("parsed XML = %+v", parsed)
		}
		if parsed.RequestID == "" {
			t.Errorf("Idempotency error XML missing request_id: %s", rec.Body.String())
		}
	})

	t.Run("Unencodable ProblemError does not send partial status before 500 fallback", func(t *testing.T) {
		// Direct WriteProblem / WriteProblemFor must not write headers on marshal failure.
		unencodable := api.ProblemDetails{
			Status:  http.StatusConflict,
			Detail:  "bad details",
			Code:    "CONFLICT",
			Details: map[string]any{"ch": make(chan int)},
		}
		recDirect := httptest.NewRecorder()
		if err := api.WriteProblem(recDirect, unencodable); err == nil {
			t.Fatal("WriteProblem(chan) = nil, want error")
		}
		if recDirect.Header().Get("Content-Type") != "" || recDirect.Body.Len() != 0 {
			t.Errorf("WriteProblem wrote headers/body on error: ct=%q body=%q", recDirect.Header().Get("Content-Type"), recDirect.Body.String())
		}

		for _, accept := range []string{"application/problem+json", "application/problem+xml"} {
			recFor := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/x", nil)
			req.Header.Set("Accept", accept)
			if err := api.WriteProblemFor(recFor, req, unencodable); err == nil {
				t.Fatalf("WriteProblemFor(%s, chan) = nil, want error", accept)
			}
			if recFor.Header().Get("Content-Type") != "" || recFor.Body.Len() != 0 {
				t.Errorf("WriteProblemFor(%s) wrote headers/body on error: ct=%q body=%q", accept, recFor.Header().Get("Content-Type"), recFor.Body.String())
			}
		}

		// Through api.Handle: status line and body status must both be 500.
		type in struct{}
		type out struct{}
		a := api.New(nil)
		a.Router.Method(http.MethodPost, "/bad-details", api.Handle(validate.New(), api.Op{Summary: "Bad details"}, func(context.Context, in) (out, error) {
			return out{}, &api.ProblemError{
				Status:  http.StatusConflict,
				Code:    "CONFLICT",
				Message: "broken details",
				Details: map[string]any{"ch": make(chan int)},
			}
		}))
		req := httptest.NewRequest(http.MethodPost, "/bad-details", nil)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		a.Router.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body: %s", rec.Code, rec.Body.String())
		}
		var body api.ProblemDetails
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Status != http.StatusInternalServerError || body.Detail != "Internal server error" {
			t.Errorf("fallback body = %+v, want status 500 generic detail", body)
		}
	})

	t.Run("Handle preserves ProblemError Type, Title, Instance, and Details", func(t *testing.T) {
		type in struct{}
		type out struct{}
		a := api.New(nil)
		a.Router.Method(http.MethodPost, "/custom-problem", api.Handle(validate.New(), api.Op{Summary: "Custom"}, func(context.Context, in) (out, error) {
			return out{}, &api.ProblemError{
				Type:     "https://example.com/probs/quota",
				Title:    "Quota exceeded",
				Status:   http.StatusTooManyRequests,
				Code:     "QUOTA_EXCEEDED",
				Message:  "Monthly quota reached",
				Instance: "/accounts/7/quota",
				Details:  map[string]any{"limit": float64(100)},
			}
		}))
		req := httptest.NewRequest(http.MethodPost, "/custom-problem", nil)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		a.Router.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429; body: %s", rec.Code, rec.Body.String())
		}
		var got api.ProblemDetails
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Type != "https://example.com/probs/quota" || got.Title != "Quota exceeded" ||
			got.Instance != "/accounts/7/quota" || got.Code != "QUOTA_EXCEEDED" ||
			got.Detail != "Monthly quota reached" || got.Details["limit"] != float64(100) {
			t.Errorf("got = %+v", got)
		}
	})

	t.Run("WithRequestID populates request_id and caller RequestID wins over context reqid", func(t *testing.T) {
		// Error with WithRequestID populates RequestID.
		rec := httptest.NewRecorder()
		if err := api.Error(rec, http.StatusBadRequest, "BAD", "bad", nil, api.WithRequestID("req-from-opt")); err != nil {
			t.Fatal(err)
		}
		var got api.ProblemDetails
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.RequestID != "req-from-opt" {
			t.Errorf("Error WithRequestID: request_id = %q, want req-from-opt", got.RequestID)
		}

		// Caller's explicit RequestID on WriteProblemFor / ErrorFor is not overwritten by router reqid.
		a := api.New(nil)
		a.Router.Get("/explicit-rid", func(w http.ResponseWriter, r *http.Request) {
			_ = api.ErrorFor(w, r, http.StatusBadRequest, "BAD", "bad", nil, api.WithRequestID("caller-rid"))
		})
		recFor := httptest.NewRecorder()
		a.Router.ServeHTTP(recFor, httptest.NewRequest(http.MethodGet, "/explicit-rid", nil))
		var gotFor api.ProblemDetails
		if err := json.Unmarshal(recFor.Body.Bytes(), &gotFor); err != nil {
			t.Fatal(err)
		}
		if gotFor.RequestID != "caller-rid" {
			t.Errorf("ErrorFor explicit RequestID = %q, want caller-rid", gotFor.RequestID)
		}
	})

	t.Run("WriteProblem defaults Type and Title when omitted", func(t *testing.T) {
		rec := httptest.NewRecorder()
		if err := api.WriteProblem(rec, api.ProblemDetails{Status: http.StatusTeapot}); err != nil {
			t.Fatal(err)
		}
		var got api.ProblemDetails
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Type != "about:blank" || got.Title != http.StatusText(http.StatusTeapot) || got.Status != http.StatusTeapot {
			t.Errorf("defaulted ProblemDetails = %+v", got)
		}
	})

	t.Run("Accept application/problem+json wins over lower-q XML", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.Header.Set("Accept", "application/problem+json, application/xml;q=0.9")
		if err := api.WriteProblemFor(rec, req, api.ProblemDetails{Status: http.StatusBadRequest, Detail: "bad"}); err != nil {
			t.Fatal(err)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
			t.Errorf("Content-Type = %q, want application/problem+json", ct)
		}
	})
}
