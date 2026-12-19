package tjo

import (
	"errors"
	"github.com/jimmitjoo/tjo/clock"
	"net/http"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jimmitjoo/tjo/logging"
	"github.com/jimmitjoo/tjo/security"
)

// routes builds the application router.
//
// It returns an error rather than quietly producing a router without the
// session and CSRF middleware. That silent path is what GHSA-9m5v-pvgv-cv8j
// was: New() called this before assigning g.HTTP.Session, the guard below
// evaluated false, and every application served every request unprotected
// with nothing failing and nothing logged.
//
// "Misconfigured" and "unprotected" are not the same outcome, and a security
// control that removes itself when a dependency is missing has chosen the
// wrong one.
func (g *Tjo) routes() (*chi.Mux, error) {
	if g.HTTP == nil {
		return nil, errors.New("routes: HTTP service is not initialised")
	}
	if g.HTTP.Session == nil {
		return nil, errors.New("routes: session manager is not initialised, so SessionLoad and CSRF cannot be installed")
	}

	mux := chi.NewRouter()
	mux.Use(middleware.RequestID)

	// chi's middleware.RealIP is deliberately NOT installed.
	//
	// It overwrites r.RemoteAddr from X-Forwarded-For or X-Real-IP without
	// establishing that the peer is a proxy entitled to set them. Every
	// downstream consumer of RemoteAddr then reads an attacker-chosen value.
	//
	// That defeats the fix published as GHSA-hm83-wmj9-52fm. IPThrottler.getRealIP
	// consults proxy headers only when the peer is a configured trusted proxy --
	// but with RealIP mounted, the "peer" it inspects is already the forged
	// header, so it returns it unchallenged. The same applies to
	// IPBlacklistMiddleware and to anything a user writes against RemoteAddr.
	//
	// The framework has its own trusted-proxy-aware resolution. A second,
	// naive implementation mounted above it does not add a fallback; it removes
	// the guarantee.

	// Tracing, when a module provides it. Modules initialise after the router
	// is built, so the tracer is looked up at the first request.
	mux.Use(g.tracingMiddleware)

	// Add structured logging middleware if available
	var logger *logging.Logger
	if g.Logging != nil && g.Logging.Logger != nil {
		logger = g.Logging.Logger
		mux.Use(logging.StructuredLoggingMiddleware(logger))
	}

	// The one recoverer. chi's middleware.Recoverer used to sit inside it
	// and answered every panic, a late one too, with a 500 and a clean end:
	// a download or a stream cut short reached the client as complete.
	// RecoveryMiddleware breaks those off instead, and logs the stack chi's
	// printed. With no logger it logs to the default one.
	mux.Use(logging.RecoveryMiddleware(logger))

	// Add metrics middleware if metrics are available
	if g.Logging != nil && g.Logging.Logger != nil && g.Logging.App != nil {
		mux.Use(logging.MetricsMiddleware(g.Logging.App, g.Logging.Logger))
	}

	// Outside session and CSRF, so a rejected request carries the headers
	// too.
	// The application's clock on every request context, so expiry checks
	// (reset tokens and the like) ask the request what time it is.
	if g.Clock != nil {
		mux.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(clock.With(r.Context(), g.Clock)))
			})
		})
	}

	mux.Use(g.securityMiddleware)

	mux.Use(g.SessionLoad)
	mux.Use(g.CrossOriginProtection)
	mux.Use(g.CSRF)

	return mux, nil
}

// AddMonitoringRoutes adds health and metrics endpoints.
// Call this in your routes() function AFTER adding your middleware.
func (g *Tjo) AddMonitoringRoutes(mux *chi.Mux) {
	if g.Logging == nil || g.Logging.Metrics == nil || g.Logging.Health == nil {
		return
	}

	// Health endpoints
	mux.Get("/health", logging.HealthHandler(g.Logging.Health))
	mux.Get("/health/ready", logging.ReadinessHandler())
	mux.Get("/health/live", logging.LivenessHandler())

	// Metrics endpoint
	mux.Get("/metrics", logging.MetricsHandler(g.Logging.Metrics))
}

// securityMiddleware applies g.HTTP.Security, as it stands at the first
// request. Resolving it then rather than when routes() runs lets an
// application adjust the policy after New, where it has its configuration,
// without a second mechanism for passing it in.
func (g *Tjo) securityMiddleware(next http.Handler) http.Handler {
	var (
		once    sync.Once
		handler http.Handler
	)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() {
			handler = next
			if !g.HTTP.securityDisabled {
				handler = security.HeadersAndCORS(g.HTTP.Security)(next)
			}
		})
		handler.ServeHTTP(w, r)
	})
}

// defaultSecurityConfig is the policy New starts from: strict in production,
// relaxed CSP and no HSTS in debug, and the trusted origins from
// CORS_ALLOWED_ORIGINS. CrossOriginProtection trusts the same list. An empty
// list blocks every cross-origin request, which is the intended default.
func defaultSecurityConfig(debug bool, allowedOrigins string) security.SecurityConfig {
	config := security.ProductionSecurityConfig()
	if debug {
		config = security.DevelopmentSecurityConfig()
	}

	for _, origin := range strings.Split(allowedOrigins, ",") {
		if origin = strings.TrimSpace(origin); origin != "" {
			config.AllowedOrigins = append(config.AllowedOrigins, origin)
		}
	}

	return config
}

// tracingMiddleware wraps requests in g.Logging.Tracer's middleware, as it
// stands at the first request, or passes them through when there is none.
func (g *Tjo) tracingMiddleware(next http.Handler) http.Handler {
	var (
		once    sync.Once
		handler http.Handler
	)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() {
			handler = next
			if g.Logging != nil && g.Logging.Tracer != nil {
				handler = g.Logging.Tracer.Middleware()(next)
			}
		})
		handler.ServeHTTP(w, r)
	})
}
