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

	"github.com/jimmitjoo/tjo/internal/reqid"
	"github.com/jimmitjoo/tjo/validate"
)

const (
	problemJSONContentType = "application/problem+json"
	problemXMLContentType  = "application/problem+xml"
	problemXMLNamespace    = "urn:ietf:rfc:7807"
	defaultProblemType     = "about:blank"
)

// Response represents a standard API success response envelope.
// Error responses use RFC 9457 ProblemDetails instead.
type Response struct {
	Success   bool        `json:"success" xml:"success"`
	Data      interface{} `json:"data,omitempty" xml:"data,omitempty"`
	Meta      *Meta       `json:"meta,omitempty" xml:"meta,omitempty"`
	Timestamp int64       `json:"timestamp" xml:"timestamp"`
}

// ProblemDetails is an RFC 9457 Problem Details object emitted by every error
// helper in package api (Content-Type: application/problem+json, or
// application/problem+xml with namespace urn:ietf:rfc:7807 when XML is
// negotiated via ErrorFor / WriteProblemFor).
type ProblemDetails struct {
	XMLName   xml.Name          `json:"-" xml:"urn:ietf:rfc:7807 problem"`
	Type      string            `json:"type" xml:"type"`
	Title     string            `json:"title" xml:"title"`
	Status    int               `json:"status" xml:"status"`
	Detail    string            `json:"detail,omitempty" xml:"detail,omitempty"`
	Instance  string            `json:"instance,omitempty" xml:"instance,omitempty"`
	Code      string            `json:"code,omitempty" xml:"code,omitempty"`
	Errors    []ValidationError `json:"errors,omitempty" xml:"errors>error,omitempty"`
	Details   map[string]any    `json:"details,omitempty" xml:"-"`
	RequestID string            `json:"request_id,omitempty" xml:"request_id,omitempty"`
}

// MarshalXML writes ProblemDetails in the RFC 9457 / RFC 7807 XML format
// (<problem xmlns="urn:ietf:rfc:7807">), serializing Details (which
// encoding/xml cannot marshal as a map) as sorted <detail name="key"> elements.
func (p ProblemDetails) MarshalXML(enc *xml.Encoder, start xml.StartElement) error {
	start.Name = xml.Name{Space: problemXMLNamespace, Local: "problem"}
	if err := enc.EncodeToken(start); err != nil {
		return err
	}
	writeElem := func(name string, val any) error {
		return enc.EncodeElement(val, xml.StartElement{Name: xml.Name{Local: name}})
	}
	if err := writeElem("type", p.Type); err != nil {
		return err
	}
	if err := writeElem("title", p.Title); err != nil {
		return err
	}
	if err := writeElem("status", p.Status); err != nil {
		return err
	}
	if p.Detail != "" {
		if err := writeElem("detail", p.Detail); err != nil {
			return err
		}
	}
	if p.Instance != "" {
		if err := writeElem("instance", p.Instance); err != nil {
			return err
		}
	}
	if p.Code != "" {
		if err := writeElem("code", p.Code); err != nil {
			return err
		}
	}
	if len(p.Errors) > 0 {
		errsStart := xml.StartElement{Name: xml.Name{Local: "errors"}}
		if err := enc.EncodeToken(errsStart); err != nil {
			return err
		}
		for _, ve := range p.Errors {
			if err := enc.EncodeElement(ve, xml.StartElement{Name: xml.Name{Local: "error"}}); err != nil {
				return err
			}
		}
		if err := enc.EncodeToken(errsStart.End()); err != nil {
			return err
		}
	}
	if len(p.Details) > 0 {
		detailsStart := xml.StartElement{Name: xml.Name{Local: "details"}}
		if err := enc.EncodeToken(detailsStart); err != nil {
			return err
		}
		keys := make([]string, 0, len(p.Details))
		for k := range p.Details {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			detail := xml.StartElement{
				Name: xml.Name{Local: "detail"},
				Attr: []xml.Attr{{Name: xml.Name{Local: "name"}, Value: k}},
			}
			if err := enc.EncodeElement(p.Details[k], detail); err != nil {
				return fmt.Errorf("api: detail %q: %w", k, err)
			}
		}
		if err := enc.EncodeToken(detailsStart.End()); err != nil {
			return err
		}
	}
	if p.RequestID != "" {
		if err := writeElem("request_id", p.RequestID); err != nil {
			return err
		}
	}
	return enc.EncodeToken(start.End())
}

// Meta contains pagination and other metadata.
type Meta struct {
	Page       int    `json:"page,omitempty" xml:"page,omitempty"`
	PerPage    int    `json:"per_page,omitempty" xml:"per_page,omitempty"`
	Total      int    `json:"total,omitempty" xml:"total,omitempty"`
	TotalPages int    `json:"total_pages,omitempty" xml:"total_pages,omitempty"`
	Version    string `json:"version,omitempty" xml:"version,omitempty"`
	RequestID  string `json:"request_id,omitempty" xml:"request_id,omitempty"`
}

// ValidationError represents a field validation error.
type ValidationError struct {
	Field   string `json:"field" xml:"field"`
	Message string `json:"message" xml:"message"`
	Value   string `json:"value,omitempty" xml:"value,omitempty"`
}

// ResponseOption customizes responses. On success helpers (JSON, XML, Created),
// all options populate Response.Meta. On RFC 9457 error helpers (Error,
// ErrorFor, ValidationErrors, Invalid, NotFound, Unauthorized, Forbidden,
// InternalServerError), WithRequestID (or WithMeta carrying RequestID) is
// copied onto ProblemDetails.RequestID; pagination and version options apply
// only to success envelopes.
type ResponseOption func(*Response)

// WithMeta adds metadata to the response.
func WithMeta(meta *Meta) ResponseOption {
	return func(r *Response) {
		r.Meta = meta
	}
}

// WithPagination adds pagination metadata to success responses.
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

// WithRequestID adds request ID metadata (Meta.RequestID on success responses,
// ProblemDetails.RequestID on error responses).
func WithRequestID(requestID string) ResponseOption {
	return func(r *Response) {
		if r.Meta == nil {
			r.Meta = &Meta{}
		}
		r.Meta.RequestID = requestID
	}
}

// WithVersion adds API version metadata to success responses.
func WithVersion(version string) ResponseOption {
	return func(r *Response) {
		if r.Meta == nil {
			r.Meta = &Meta{}
		}
		r.Meta.Version = version
	}
}

// JSON sends a JSON response in the standard success envelope.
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

// XML sends an XML response in the standard success envelope.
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

// WriteProblem writes p as an RFC 9457 JSON response
// (Content-Type: application/problem+json). Status must be in 400..599;
// WriteProblem returns an error without writing a header otherwise.
// Empty Type defaults to "about:blank" and empty Title defaults to
// http.StatusText(p.Status). The payload is encoded before any header is
// written so a marshaling error leaves the response untouched.
func WriteProblem(w http.ResponseWriter, p ProblemDetails) error {
	p, err := normalizeProblem(p)
	if err != nil {
		return err
	}
	body, err := json.Marshal(p)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", problemJSONContentType)
	w.WriteHeader(p.Status)
	_, err = w.Write(append(body, '\n'))
	return err
}

// WriteProblemFor writes p as an RFC 9457 response negotiated from r's Accept
// header (application/problem+xml when XML is preferred over JSON, otherwise
// application/problem+json) and sets Vary: Accept. Status must be in 400..599.
// When p.RequestID is empty and r carries a request ID (via tjo's router or
// api.New), RequestID is populated automatically. The payload is encoded
// before any header is written so a marshaling error leaves the response
// untouched.
func WriteProblemFor(w http.ResponseWriter, r *http.Request, p ProblemDetails) error {
	p, err := normalizeProblem(p)
	if err != nil {
		return err
	}
	if p.RequestID == "" && r != nil {
		p.RequestID = reqid.From(r.Context())
	}
	if wantsXML(r) {
		body, err := xml.Marshal(p)
		if err != nil {
			return err
		}
		addVaryAccept(w.Header())
		w.Header().Set("Content-Type", problemXMLContentType)
		w.WriteHeader(p.Status)
		_, err = w.Write(body)
		return err
	}
	body, err := json.Marshal(p)
	if err != nil {
		return err
	}
	addVaryAccept(w.Header())
	w.Header().Set("Content-Type", problemJSONContentType)
	w.WriteHeader(p.Status)
	_, err = w.Write(append(body, '\n'))
	return err
}

func normalizeProblem(p ProblemDetails) (ProblemDetails, error) {
	if p.Status < 400 || p.Status > 599 {
		return ProblemDetails{}, fmt.Errorf("api: problem status %d must be between 400 and 599", p.Status)
	}
	if p.Type == "" {
		p.Type = defaultProblemType
	}
	if p.Title == "" {
		p.Title = http.StatusText(p.Status)
	}
	return p, nil
}

// Error sends an RFC 9457 JSON error response (application/problem+json).
// Use ErrorFor to negotiate application/problem+json or
// application/problem+xml from the request's Accept header.
// Among ResponseOptions, WithRequestID (or WithMeta with RequestID) populates
// ProblemDetails.RequestID.
func Error(w http.ResponseWriter, status int, code, message string, details map[string]interface{}, opts ...ResponseOption) error {
	return WriteProblem(w, newProblemDetails(status, code, message, nil, details, opts...))
}

// ErrorFor sends an RFC 9457 error response negotiated from r's Accept header
// (application/problem+xml when XML is preferred, otherwise
// application/problem+json), automatically filling RequestID from r's context
// when not supplied via WithRequestID.
func ErrorFor(w http.ResponseWriter, r *http.Request, status int, code, message string, details map[string]interface{}, opts ...ResponseOption) error {
	return WriteProblemFor(w, r, newProblemDetails(status, code, message, nil, details, opts...))
}

func newProblemDetails(status int, code, message string, errs []ValidationError, details map[string]any, opts ...ResponseOption) ProblemDetails {
	var scratch Response
	for _, opt := range opts {
		if opt != nil {
			opt(&scratch)
		}
	}
	var reqID string
	if scratch.Meta != nil {
		reqID = scratch.Meta.RequestID
	}
	return ProblemDetails{
		Type:      defaultProblemType,
		Title:     http.StatusText(status),
		Status:    status,
		Detail:    message,
		Code:      code,
		Errors:    errs,
		Details:   details,
		RequestID: reqID,
	}
}

type acceptRange struct {
	mediaType string
	q         float64
}

// wantsXML reports whether r's Accept header prefers XML
// (application/problem+xml, application/xml, or text/xml) over JSON
// (application/problem+json or application/json) under RFC 9110 quality and
// specificity rules. Missing, wildcard, tied, or browser HTML-first Accept
// headers default to JSON.
func wantsXML(r *http.Request) bool {
	if r == nil {
		return false
	}
	ranges := parseAcceptRanges(r.Header.Values("Accept"))
	if len(ranges) == 0 {
		return false
	}
	jsonQ := max(
		bestAcceptQuality(ranges, problemJSONContentType),
		bestAcceptQuality(ranges, "application/json"),
	)
	xmlQ := max(
		bestAcceptQuality(ranges, problemXMLContentType),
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
	var kept []string
	for _, line := range h.Values("Vary") {
		for _, tok := range strings.Split(line, ",") {
			trimmed := strings.TrimSpace(tok)
			if trimmed == "" {
				continue
			}
			if strings.EqualFold(trimmed, "Accept") {
				return
			}
			kept = append(kept, trimmed)
		}
	}
	kept = append(kept, "Accept")
	h.Set("Vary", strings.Join(kept, ", "))
}

// ValidationErrors sends an RFC 9457 400 validation error response
// (application/problem+json) with field errors in ProblemDetails.Errors.
func ValidationErrors(w http.ResponseWriter, errors []ValidationError, opts ...ResponseOption) error {
	return WriteProblem(w, newProblemDetails(http.StatusBadRequest, "VALIDATION_ERROR", "Validation failed", errors, nil, opts...))
}

// ValidationErrorsFor sends an RFC 9457 400 validation error response
// negotiated from r's Accept header (application/problem+json or
// application/problem+xml) with field errors in ProblemDetails.Errors.
func ValidationErrorsFor(w http.ResponseWriter, r *http.Request, errors []ValidationError, opts ...ResponseOption) error {
	return WriteProblemFor(w, r, newProblemDetails(http.StatusBadRequest, "VALIDATION_ERROR", "Validation failed", errors, nil, opts...))
}

// NotFound sends an RFC 9457 404 response.
func NotFound(w http.ResponseWriter, message string, opts ...ResponseOption) error {
	if message == "" {
		message = "Resource not found"
	}
	return Error(w, http.StatusNotFound, "NOT_FOUND", message, nil, opts...)
}

// Unauthorized sends an RFC 9457 401 response.
func Unauthorized(w http.ResponseWriter, message string, opts ...ResponseOption) error {
	if message == "" {
		message = "Unauthorized"
	}
	return Error(w, http.StatusUnauthorized, "UNAUTHORIZED", message, nil, opts...)
}

// Forbidden sends an RFC 9457 403 response.
func Forbidden(w http.ResponseWriter, message string, opts ...ResponseOption) error {
	if message == "" {
		message = "Forbidden"
	}
	return Error(w, http.StatusForbidden, "FORBIDDEN", message, nil, opts...)
}

// InternalServerError sends an RFC 9457 500 response.
func InternalServerError(w http.ResponseWriter, message string, opts ...ResponseOption) error {
	if message == "" {
		message = "Internal server error"
	}
	return Error(w, http.StatusInternalServerError, "INTERNAL_ERROR", message, nil, opts...)
}

// Created sends a 201 response in the standard success envelope.
func Created(w http.ResponseWriter, data interface{}, opts ...ResponseOption) error {
	return JSON(w, http.StatusCreated, data, opts...)
}

// NoContent sends a 204 response.
func NoContent(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNoContent)
}

// RawJSON sends raw JSON without wrapper.
func RawJSON(w http.ResponseWriter, status int, data interface{}) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(data)
}

// Invalid answers 422 with an RFC 9457 ProblemDetails object carrying each
// field's message in ProblemDetails.Errors.
func Invalid(w http.ResponseWriter, errs validate.Errors, opts ...ResponseOption) error {
	return WriteProblem(w, invalidProblem(errs, opts...))
}

func invalidProblem(errs validate.Errors, opts ...ResponseOption) ProblemDetails {
	fields := make([]string, 0, len(errs))
	for f := range errs {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	list := make([]ValidationError, len(fields))
	for i, f := range fields {
		list[i] = ValidationError{Field: f, Message: errs[f]}
	}
	return newProblemDetails(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Validation failed", list, nil, opts...)
}
