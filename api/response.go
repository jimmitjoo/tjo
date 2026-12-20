package api

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"math"
	"mime"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/validate"
)

// Response represents a standard API response
type Response struct {
	Success   bool        `json:"success" xml:"success"`
	Data      interface{} `json:"data,omitempty" xml:"data,omitempty"`
	Error     *ErrorInfo  `json:"error,omitempty" xml:"error,omitempty"`
	Meta      *Meta       `json:"meta,omitempty" xml:"meta,omitempty"`
	Timestamp int64       `json:"timestamp" xml:"timestamp"`
}

// ErrorInfo contains error details
type ErrorInfo struct {
	Code    string                 `json:"code" xml:"code"`
	Message string                 `json:"message" xml:"message"`
	Details map[string]interface{} `json:"details,omitempty" xml:"details,omitempty"`
}

// MarshalXML writes the details, which encoding/xml cannot marshal as a map,
// as one <detail name="key"> element per key, in key order. A slice value
// gives one element per item.
func (e ErrorInfo) MarshalXML(enc *xml.Encoder, start xml.StartElement) error {
	if err := enc.EncodeToken(start); err != nil {
		return err
	}
	if err := enc.EncodeElement(e.Code, xml.StartElement{Name: xml.Name{Local: "code"}}); err != nil {
		return err
	}
	if err := enc.EncodeElement(e.Message, xml.StartElement{Name: xml.Name{Local: "message"}}); err != nil {
		return err
	}
	if len(e.Details) > 0 {
		details := xml.StartElement{Name: xml.Name{Local: "details"}}
		if err := enc.EncodeToken(details); err != nil {
			return err
		}
		keys := make([]string, 0, len(e.Details))
		for k := range e.Details {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			detail := xml.StartElement{
				Name: xml.Name{Local: "detail"},
				Attr: []xml.Attr{{Name: xml.Name{Local: "name"}, Value: k}},
			}
			if err := enc.EncodeElement(e.Details[k], detail); err != nil {
				return fmt.Errorf("api: detail %q: %w", k, err)
			}
		}
		if err := enc.EncodeToken(details.End()); err != nil {
			return err
		}
	}
	return enc.EncodeToken(start.End())
}

// Meta contains pagination and other metadata
type Meta struct {
	Page       int    `json:"page,omitempty" xml:"page,omitempty"`
	PerPage    int    `json:"per_page,omitempty" xml:"per_page,omitempty"`
	Total      int    `json:"total,omitempty" xml:"total,omitempty"`
	TotalPages int    `json:"total_pages,omitempty" xml:"total_pages,omitempty"`
	Version    string `json:"version,omitempty" xml:"version,omitempty"`
	RequestID  string `json:"request_id,omitempty" xml:"request_id,omitempty"`
}

// ValidationError represents field validation errors
type ValidationError struct {
	Field   string `json:"field" xml:"field"`
	Message string `json:"message" xml:"message"`
	Value   string `json:"value,omitempty" xml:"value,omitempty"`
}

// ResponseOption allows customizing responses
type ResponseOption func(*Response)

// WithMeta adds metadata to the response
func WithMeta(meta *Meta) ResponseOption {
	return func(r *Response) {
		r.Meta = meta
	}
}

// WithPagination adds pagination metadata
func WithPagination(page, perPage, total int) ResponseOption {
	return func(r *Response) {
		if r.Meta == nil {
			r.Meta = &Meta{}
		}
		r.Meta.Page = page
		r.Meta.PerPage = perPage
		r.Meta.Total = total
		if perPage > 0 {
			r.Meta.TotalPages = (total + perPage - 1) / perPage
		}
	}
}

// WithRequestID adds request ID to metadata
func WithRequestID(requestID string) ResponseOption {
	return func(r *Response) {
		if r.Meta == nil {
			r.Meta = &Meta{}
		}
		r.Meta.RequestID = requestID
	}
}

// WithVersion adds API version to metadata
func WithVersion(version string) ResponseOption {
	return func(r *Response) {
		if r.Meta == nil {
			r.Meta = &Meta{}
		}
		r.Meta.Version = version
	}
}

// JSON sends a JSON response
func JSON(w http.ResponseWriter, status int, data interface{}, opts ...ResponseOption) error {
	response := &Response{
		Success:   status < 400,
		Data:      data,
		Timestamp: time.Now().Unix(),
	}

	for _, opt := range opts {
		opt(response)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(response)
}

// XML sends an XML response
func XML(w http.ResponseWriter, status int, data interface{}, opts ...ResponseOption) error {
	response := &Response{
		Success:   status < 400,
		Data:      data,
		Timestamp: time.Now().Unix(),
	}

	for _, opt := range opts {
		opt(response)
	}

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	return xml.NewEncoder(w).Encode(response)
}

// Error sends a JSON error response. Use ErrorFor to negotiate JSON or XML
// from the request's Accept header.
func Error(w http.ResponseWriter, status int, code, message string, details map[string]interface{}, opts ...ResponseOption) error {
	response := newErrorResponse(code, message, details, opts...)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(response)
}

// ErrorFor sends an error response negotiated from r's Accept header.
// Requests that prefer application/xml or text/xml over application/json
// receive Content-Type: application/xml; all other requests receive JSON.
func ErrorFor(w http.ResponseWriter, r *http.Request, status int, code, message string, details map[string]interface{}, opts ...ResponseOption) error {
	response := newErrorResponse(code, message, details, opts...)
	addVaryAccept(w.Header())
	if wantsXML(r) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		return xml.NewEncoder(w).Encode(response)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(response)
}

func newErrorResponse(code, message string, details map[string]interface{}, opts ...ResponseOption) *Response {
	response := &Response{
		Success: false,
		Error: &ErrorInfo{
			Code:    code,
			Message: message,
			Details: details,
		},
		Timestamp: time.Now().Unix(),
	}
	for _, opt := range opts {
		opt(response)
	}
	return response
}

type acceptRange struct {
	mediaType string
	q         float64
}

// wantsXML reports whether r's Accept header prefers XML (application/xml or
// text/xml) over application/json under RFC 9110 quality and specificity rules.
// Missing, wildcard, tied, or browser HTML-first Accept headers (where
// text/html is accepted at least as highly as XML, such as a browser's
// "text/html,...,application/xml;q=0.9,*/*;q=0.8") default to JSON.
func wantsXML(r *http.Request) bool {
	if r == nil {
		return false
	}
	ranges := parseAcceptRanges(r.Header.Values("Accept"))
	if len(ranges) == 0 {
		return false
	}
	jsonQ := bestAcceptQuality(ranges, "application/json")
	xmlQ := max(
		bestAcceptQuality(ranges, "application/xml"),
		bestAcceptQuality(ranges, "text/xml"),
	)
	htmlQ := bestAcceptQuality(ranges, "text/html")
	return xmlQ > 0 && xmlQ > jsonQ && xmlQ > htmlQ
}

func parseAcceptRanges(headers []string) []acceptRange {
	var out []acceptRange
	for _, hdr := range headers {
		for _, part := range strings.Split(hdr, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			mt, params, err := mime.ParseMediaType(part)
			if err != nil {
				continue
			}
			q := 1.0
			if rawQ, ok := params["q"]; ok {
				parsed, err := strconv.ParseFloat(rawQ, 64)
				if err != nil || math.IsNaN(parsed) || parsed < 0 || parsed > 1 {
					continue
				}
				q = parsed
			}
			out = append(out, acceptRange{mediaType: mt, q: q})
		}
	}
	return out
}

func bestAcceptQuality(ranges []acceptRange, target string) float64 {
	targetType, _, _ := strings.Cut(target, "/")
	bestSpec := 0
	bestQ := 0.0
	for _, rg := range ranges {
		var spec int
		switch {
		case rg.mediaType == target:
			spec = 3
		case rg.mediaType == targetType+"/*":
			spec = 2
		case rg.mediaType == "*/*":
			spec = 1
		default:
			continue
		}
		if spec > bestSpec || (spec == bestSpec && rg.q > bestQ) {
			bestSpec = spec
			bestQ = rg.q
		}
	}
	return bestQ
}

func addVaryAccept(h http.Header) {
	for _, line := range h.Values("Vary") {
		for _, tok := range strings.Split(line, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "Accept") {
				return
			}
		}
	}
	if cur := h.Get("Vary"); cur != "" {
		h.Set("Vary", cur+", Accept")
		return
	}
	h.Set("Vary", "Accept")
}

// ValidationErrors sends a JSON validation error response. Use
// ValidationErrorsFor to negotiate JSON or XML from the request's Accept header.
func ValidationErrors(w http.ResponseWriter, errors []ValidationError, opts ...ResponseOption) error {
	details := map[string]interface{}{"validation_errors": errors}
	return Error(w, http.StatusBadRequest, "VALIDATION_ERROR", "Validation failed", details, opts...)
}

// ValidationErrorsFor sends a validation error response negotiated from r's
// Accept header (JSON or XML).
func ValidationErrorsFor(w http.ResponseWriter, r *http.Request, errors []ValidationError, opts ...ResponseOption) error {
	details := map[string]interface{}{"validation_errors": errors}
	return ErrorFor(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Validation failed", details, opts...)
}

// NotFound sends a 404 response
func NotFound(w http.ResponseWriter, message string, opts ...ResponseOption) error {
	if message == "" {
		message = "Resource not found"
	}
	return Error(w, http.StatusNotFound, "NOT_FOUND", message, nil, opts...)
}

// Unauthorized sends a 401 response
func Unauthorized(w http.ResponseWriter, message string, opts ...ResponseOption) error {
	if message == "" {
		message = "Unauthorized"
	}
	return Error(w, http.StatusUnauthorized, "UNAUTHORIZED", message, nil, opts...)
}

// Forbidden sends a 403 response
func Forbidden(w http.ResponseWriter, message string, opts ...ResponseOption) error {
	if message == "" {
		message = "Forbidden"
	}
	return Error(w, http.StatusForbidden, "FORBIDDEN", message, nil, opts...)
}

// InternalServerError sends a 500 response
func InternalServerError(w http.ResponseWriter, message string, opts ...ResponseOption) error {
	if message == "" {
		message = "Internal server error"
	}
	return Error(w, http.StatusInternalServerError, "INTERNAL_ERROR", message, nil, opts...)
}

// Created sends a 201 response
func Created(w http.ResponseWriter, data interface{}, opts ...ResponseOption) error {
	return JSON(w, http.StatusCreated, data, opts...)
}

// NoContent sends a 204 response
func NoContent(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNoContent)
}

// RawJSON sends raw JSON without wrapper
func RawJSON(w http.ResponseWriter, status int, data interface{}) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(data)
}

// Invalid answers 422 with each field's message, for input that was readable
// but broke validation rules. It uses the same envelope as ValidationErrors,
// which answers 400 for applications written before 422 was used.
func Invalid(w http.ResponseWriter, errs validate.Errors, opts ...ResponseOption) error {
	fields := make([]string, 0, len(errs))
	for f := range errs {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	list := make([]ValidationError, len(fields))
	for i, f := range fields {
		list[i] = ValidationError{Field: f, Message: errs[f]}
	}
	return Error(w, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Validation failed",
		map[string]interface{}{"validation_errors": list}, opts...)
}
