package logging

import (
	"fmt"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/jimmitjoo/tjo/internal/httpwrap"
	"github.com/jimmitjoo/tjo/internal/reqid"
)

// MetricsMiddleware creates middleware that automatically tracks HTTP metrics
func MetricsMiddleware(metrics *ApplicationMetrics, logger *Logger) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()

			// Track active connections
			metrics.ActiveConnections.Inc()
			defer metrics.ActiveConnections.Dec()

			// Create response writer wrapper to capture status code
			ww := httpwrap.Wrap(w)

			// Process request
			next.ServeHTTP(ww, r)

			// Calculate metrics
			duration := time.Since(start)
			statusCode := ww.Status()

			// Update metrics
			metrics.RequestsTotal.Inc()
			metrics.RequestDuration.Observe(duration.Seconds())

			// Track status codes - update the existing counter
			if statusCode == 200 {
				metrics.ResponseStatusCodes.Add(1)
			}

			// Track errors (4xx and 5xx status codes)
			if statusCode >= 400 {
				metrics.ErrorsTotal.Inc()
			}

			// Log request with structured data
			requestFields := map[string]interface{}{
				"method":     r.Method,
				"path":       r.URL.Path,
				"status":     statusCode,
				"duration":   duration.Milliseconds(),
				"user_agent": r.UserAgent(),
				"remote_ip":  r.RemoteAddr,
			}

			// Add request ID if available
			if reqID := reqid.From(r.Context()); reqID != "" {
				requestFields["request_id"] = reqID
			}

			// Log based on status code
			if statusCode >= 500 {
				logger.Error("HTTP request completed with server error", requestFields)
			} else if statusCode >= 400 {
				logger.Warn("HTTP request completed with client error", requestFields)
			} else {
				logger.Info("HTTP request completed", requestFields)
			}
		})
	}
}

// StructuredLoggingMiddleware creates middleware that adds structured logger to request context
func StructuredLoggingMiddleware(logger *Logger) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// The request ID the router's reqid.Middleware gave the request.
			requestID := reqid.From(r.Context())

			// Create logger with request context
			contextLogger := logger.WithRequestID(requestID)

			// Add logger to request context
			ctx := ToContext(r.Context(), contextLogger)

			// Continue with updated context
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// RecoveryMiddleware recovers a handler's panic, logs it with its stack
// and answers 500. It is the only recoverer g.routes() installs.
//
// Two panics are not answered with a 500. http.ErrAbortHandler is a
// handler asking the server to break the connection off (an export the
// database failed in the middle of, say): it is passed on, as chi's
// Recoverer does, and not logged as a panic. And a panic after the handler
// has begun its response (a status, a byte, a flush or a hijack) is logged,
// then the connection is broken off the same way: a 500 written into a
// body that has begun would end it cleanly, and the client would keep half
// a file, or a stream, as if it were whole.
func RecoveryMiddleware(logger *Logger) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sw := &startedWriter{ResponseWriter: w}
			defer func() {
				rvr := recover()
				if rvr == nil {
					return
				}
				if rvr == http.ErrAbortHandler {
					panic(rvr)
				}

				// Log panic with request context, fallback to provided logger if context doesn't have one
				contextLogger := FromContext(r.Context())
				if contextLogger == GetDefaultLogger() && logger != nil {
					contextLogger = logger
				}

				contextLogger.Error("Panic recovered", map[string]interface{}{
					"panic":      fmt.Sprintf("%v", rvr),
					"stack":      string(debug.Stack()),
					"method":     r.Method,
					"path":       r.URL.Path,
					"user_agent": r.UserAgent(),
					"remote_ip":  r.RemoteAddr,
				})

				if sw.started {
					panic(http.ErrAbortHandler)
				}
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			}()

			next.ServeHTTP(sw, r)
		})
	}
}
