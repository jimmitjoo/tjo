package otel

//lint:file-ignore SA1019 semconv v1.24 attribute names are what dashboards match today; moving is a behavior change, #475

import (
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	semconv "go.opentelemetry.io/otel/semconv/v1.24.0"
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

	// Start with method only; rename to "<METHOD> <route>" once chi matches a
	// route so raw path segments (tokens, IDs, 404 probes) never enter span
	// names or blow up cardinality (#286).
	ctx, span := tracer.Start(ctx, r.Method,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(httpServerAttributes(r)...),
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
		span.SetName(r.Method + " " + pattern)
		span.SetAttributes(semconv.HTTPRoute(pattern))
	}

	span.SetAttributes(
		semconv.HTTPStatusCode(rw.statusCode),
		attribute.Int64("http.response.size", rw.bytesWritten),
		attribute.Float64("http.duration_ms", float64(duration.Milliseconds())),
	)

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

// httpServerAttributes returns standard HTTP server span attributes without
// exporting the raw request path or query string (#273, #286).
func httpServerAttributes(r *http.Request) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		semconv.HTTPMethod(r.Method),
		semconv.HTTPScheme(scheme(r)),
		semconv.NetHostName(r.Host),
	}

	if userAgent := r.UserAgent(); userAgent != "" {
		attrs = append(attrs, semconv.HTTPUserAgent(userAgent))
	}

	if contentLength := r.ContentLength; contentLength > 0 {
		attrs = append(attrs, semconv.HTTPRequestContentLength(int(contentLength)))
	}

	if addr := peerAddr(r); addr != "" {
		attrs = append(attrs, semconv.NetSockPeerAddr(addr))
	}

	return attrs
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
