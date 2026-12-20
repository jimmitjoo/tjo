package otel

import (
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

// responseWriter wraps http.ResponseWriter to capture status code.
type responseWriter struct {
	http.ResponseWriter
	statusCode    int
	bytesWritten  int64
	headerWritten bool
}

func newResponseWriter(w http.ResponseWriter) *responseWriter {
	return &responseWriter{
		ResponseWriter: w,
		statusCode:     http.StatusOK, // Default to 200
	}
}

func (rw *responseWriter) WriteHeader(code int) {
	if !rw.headerWritten {
		rw.statusCode = code
		rw.headerWritten = true
		rw.ResponseWriter.WriteHeader(code)
	}
}

func (rw *responseWriter) Write(b []byte) (int, error) {
	if !rw.headerWritten {
		rw.WriteHeader(http.StatusOK)
	}
	n, err := rw.ResponseWriter.Write(b)
	rw.bytesWritten += int64(n)
	return n, err
}

// Unwrap returns the underlying ResponseWriter for compatibility with
// http.ResponseController and other wrappers.
func (rw *responseWriter) Unwrap() http.ResponseWriter {
	return rw.ResponseWriter
}

// Middleware returns an HTTP middleware that traces requests.
// It extracts trace context from incoming requests, creates server spans named
// by the matched chi route pattern (falling back to the HTTP method alone),
// and keeps raw URL paths and query strings off the span (#273, #286).
func (p *Provider) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !p.IsEnabled() {
				next.ServeHTTP(w, r)
				return
			}
			traceRequest(p.tracer, next, w, r)
		})
	}
}

// Middleware returns an HTTP middleware using the global tracer for serviceName.
func Middleware(serviceName string) func(http.Handler) http.Handler {
	tracer := otel.Tracer(serviceName)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			traceRequest(tracer, next, w, r)
		})
	}
}

func traceRequest(tracer trace.Tracer, next http.Handler, w http.ResponseWriter, r *http.Request) {
	// Extract trace context from incoming request
	ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))

	emitLegacy := semconvHTTPDupEnabled()
	method, spanPrefix, origMethod := normalizeHTTPMethod(r.Method)

	// Start with normalized method only; rename to "<METHOD> <route>" once chi
	// matches a route so raw path segments and arbitrary client methods never
	// enter span names or blow up cardinality (#286, #475).
	ctx, span := tracer.Start(ctx, spanPrefix,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(httpServerAttributes(r, method, origMethod, emitLegacy)...),
	)
	defer span.End()

	rw := newResponseWriter(w)

	if span.SpanContext().HasTraceID() {
		rw.Header().Set("X-Trace-ID", span.SpanContext().TraceID().String())
	}

	start := time.Now()
	next.ServeHTTP(rw, r.WithContext(ctx))
	duration := time.Since(start)

	if pattern := routePattern(r); pattern != "" {
		span.SetName(spanPrefix + " " + pattern)
		span.SetAttributes(semconv.HTTPRoute(pattern))
	}

	respAttrs := []attribute.KeyValue{
		semconv.HTTPResponseStatusCode(rw.statusCode),
		attribute.Int64("http.response.size", rw.bytesWritten),
		attribute.Float64("http.duration_ms", float64(duration.Milliseconds())),
	}
	if emitLegacy {
		respAttrs = append(respAttrs, attribute.Int("http.status_code", rw.statusCode))
	}
	span.SetAttributes(respAttrs...)

	if rw.statusCode >= 500 {
		span.SetStatus(codes.Error, http.StatusText(rw.statusCode))
	} else if rw.statusCode >= 400 {
		// Client errors are not span errors, but we note them
		span.SetStatus(codes.Unset, "")
	} else {
		span.SetStatus(codes.Ok, "")
	}
}

// routePattern returns chi's matched route pattern (for example
// "/posts/{id}"), or "" when no route matched or chi is not in use.
func routePattern(r *http.Request) string {
	rctx := chi.RouteContext(r.Context())
	if rctx == nil {
		return ""
	}
	return rctx.RoutePattern()
}

// semconvHTTPDupEnabled reports whether OTEL_SEMCONV_STABILITY_OPT_IN requests
// emitting legacy v1.24 HTTP attributes alongside the stable semconv names so
// existing dashboards and alerts can migrate without a flag day (#475).
func semconvHTTPDupEnabled() bool {
	return semconvOptInEnabled("http/dup")
}

// semconvDatabaseDupEnabled reports whether OTEL_SEMCONV_STABILITY_OPT_IN
// requests emitting legacy v1.24 database attributes alongside the stable
// v1.43 names during migration (#597).
func semconvDatabaseDupEnabled() bool {
	return semconvOptInEnabled("database/dup")
}

func semconvOptInEnabled(target string) bool {
	raw := os.Getenv("OTEL_SEMCONV_STABILITY_OPT_IN")
	for _, token := range strings.Split(raw, ",") {
		if strings.TrimSpace(token) == target {
			return true
		}
	}
	return false
}

// normalizeHTTPMethod maps raw to one of the nine standard RFC 9110 methods
// or "_OTHER" per OpenTelemetry HTTP semantic conventions, bounding span-name
// and attribute cardinality against arbitrary client methods.
func normalizeHTTPMethod(raw string) (method, spanPrefix, original string) {
	switch raw {
	case http.MethodGet, http.MethodHead, http.MethodPost,
		http.MethodPut, http.MethodDelete, http.MethodConnect,
		http.MethodOptions, http.MethodTrace, http.MethodPatch:
		return raw, raw, ""
	default:
		return "_OTHER", "HTTP", raw
	}
}

// httpServerAttributes returns standard HTTP server span attributes without
// exporting the raw request path or query string (#273, #286, #475).
func httpServerAttributes(r *http.Request, method, origMethod string, emitLegacy bool) []attribute.KeyValue {
	reqScheme := scheme(r)
	host, port := splitServerHostPort(r.Host)

	attrs := []attribute.KeyValue{
		semconv.HTTPRequestMethodKey.String(method),
		semconv.URLScheme(reqScheme),
		semconv.ServerAddress(host),
	}
	if origMethod != "" {
		attrs = append(attrs, semconv.HTTPRequestMethodOriginal(origMethod))
	}
	if port > 0 {
		attrs = append(attrs, semconv.ServerPort(port))
	}
	if emitLegacy {
		attrs = append(attrs,
			attribute.String("http.method", method),
			attribute.String("http.scheme", reqScheme),
			attribute.String("net.host.name", r.Host),
		)
	}

	if userAgent := r.UserAgent(); userAgent != "" {
		attrs = append(attrs, semconv.UserAgentOriginal(userAgent))
		if emitLegacy {
			attrs = append(attrs, attribute.String("http.user_agent", userAgent))
		}
	}

	if contentLength := r.ContentLength; contentLength > 0 {
		attrs = append(attrs, semconv.HTTPRequestHeader("content-length", strconv.FormatInt(contentLength, 10)))
		if emitLegacy {
			attrs = append(attrs, attribute.Int("http.request_content_length", int(contentLength)))
		}
	}

	if addr := peerAddr(r); addr != "" {
		attrs = append(attrs, semconv.NetworkPeerAddress(addr))
		if emitLegacy {
			attrs = append(attrs, attribute.String("net.sock.peer.addr", addr))
		}
	}

	return attrs
}

func splitServerHostPort(hostport string) (string, int) {
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			return h, n
		}
		return h, 0
	}
	return hostport, 0
}

// scheme returns the request scheme.
func scheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		return proto
	}
	return "http"
}

// peerAddr extracts the socket peer IP from r.RemoteAddr without trusting
// spoofable forwarding headers such as X-Forwarded-For or X-Real-IP (#286).
func peerAddr(r *http.Request) string {
	addr := strings.TrimSpace(r.RemoteAddr)
	if addr == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}
