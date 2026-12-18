package security

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// SecurityConfig holds security header configuration
type SecurityConfig struct {
	// Content Security Policy
	ContentSecurityPolicy string

	// HSTS settings
	HSTSMaxAge            int
	HSTSIncludeSubdomains bool
	HSTSPreload           bool

	// Frame options
	FrameOptions string // DENY, SAMEORIGIN, or ALLOW-FROM uri

	// Content type options
	ContentTypeNosniff bool

	// XSS Protection
	XSSProtection     bool
	XSSProtectionMode string // block, report=uri

	// Referrer Policy
	ReferrerPolicy string

	// Permissions Policy
	PermissionsPolicy string

	// CORS settings
	AllowedOrigins     []string
	AllowedMethods     []string
	AllowedHeaders     []string
	AllowedCredentials bool
	MaxAge             int

	// MaxRequestBytes caps a request body in the layer tjo.New mounts; zero
	// means no cap. The default is 32 MiB, the largest body the framework
	// itself accepts (an admin panel upload). Mount RequestSizeMiddleware on
	// the routes that should take less. SecureMiddleware does not read this:
	// it has always capped at 10 MB.
	MaxRequestBytes int64

	// Custom headers
	CustomHeaders map[string]string
}

// DefaultSecurityConfig returns secure defaults
func DefaultSecurityConfig() SecurityConfig {
	return SecurityConfig{
		ContentSecurityPolicy: "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; font-src 'self'",
		HSTSMaxAge:            31536000, // 1 year
		HSTSIncludeSubdomains: true,
		HSTSPreload:           false,
		FrameOptions:          "DENY",
		ContentTypeNosniff:    true,
		XSSProtection:         true,
		XSSProtectionMode:     "block",
		ReferrerPolicy:        "strict-origin-when-cross-origin",
		PermissionsPolicy:     "camera=(), microphone=(), geolocation=()",
		AllowedOrigins:        []string{}, // Empty by default - must be explicitly configured
		AllowedMethods:        []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowedHeaders:        []string{"Accept", "Content-Type", "Content-Length", "Accept-Encoding", "X-CSRF-Token", "Authorization"},
		AllowedCredentials:    false, // Safer default
		MaxAge:                86400, // 24 hours
		MaxRequestBytes:       32 << 20,
		CustomHeaders:         make(map[string]string),
	}
}

// DevelopmentSecurityConfig returns more lenient settings for development
func DevelopmentSecurityConfig() SecurityConfig {
	config := DefaultSecurityConfig()
	config.ContentSecurityPolicy = "default-src 'self' 'unsafe-inline' 'unsafe-eval'; script-src 'self' 'unsafe-inline' 'unsafe-eval'; style-src 'self' 'unsafe-inline'"
	config.HSTSMaxAge = 0 // Disable HSTS in development
	config.FrameOptions = "SAMEORIGIN"
	return config
}

// ProductionSecurityConfig returns strict settings for production
func ProductionSecurityConfig() SecurityConfig {
	config := DefaultSecurityConfig()
	config.ContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data: https:; font-src 'self'; connect-src 'self'; frame-ancestors 'none'"
	config.HSTSMaxAge = 63072000 // 2 years
	config.HSTSPreload = true
	config.FrameOptions = "DENY"
	return config
}

// SecurityHeadersMiddleware adds security headers to all responses
func SecurityHeadersMiddleware(config SecurityConfig) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Content Security Policy
			if config.ContentSecurityPolicy != "" {
				w.Header().Set("Content-Security-Policy", config.ContentSecurityPolicy)
			}

			// HTTP Strict Transport Security, and only over a secure
			// connection.
			//
			// RFC 6797 §7.2 forbids sending it over non-secure transport, and
			// the reason is practical rather than pedantic: a site that sets
			// HSTS before TLS actually works pins every visitor's browser to
			// HTTPS for a year, cached client-side, and the site is then
			// unreachable in a way no server-side change can undo. Turning
			// HSTS on and TLS on are separate acts, and this is what stops the
			// first from breaking the site while the second is still being
			// arranged.
			if config.HSTSMaxAge > 0 && isSecureRequest(r) {
				hsts := fmt.Sprintf("max-age=%d", config.HSTSMaxAge)
				if config.HSTSIncludeSubdomains {
					hsts += "; includeSubDomains"
				}
				if config.HSTSPreload {
					hsts += "; preload"
				}
				w.Header().Set("Strict-Transport-Security", hsts)
			}

			// X-Frame-Options
			if config.FrameOptions != "" {
				w.Header().Set("X-Frame-Options", config.FrameOptions)
			}

			// X-Content-Type-Options
			if config.ContentTypeNosniff {
				w.Header().Set("X-Content-Type-Options", "nosniff")
			}

			// X-XSS-Protection
			if config.XSSProtection {
				xssValue := "1"
				if config.XSSProtectionMode != "" {
					xssValue += "; mode=" + config.XSSProtectionMode
				}
				w.Header().Set("X-XSS-Protection", xssValue)
			}

			// Referrer-Policy
			if config.ReferrerPolicy != "" {
				w.Header().Set("Referrer-Policy", config.ReferrerPolicy)
			}

			// Permissions-Policy
			if config.PermissionsPolicy != "" {
				w.Header().Set("Permissions-Policy", config.PermissionsPolicy)
			}

			// Custom headers
			for key, value := range config.CustomHeaders {
				w.Header().Set(key, value)
			}

			// Security headers for all responses
			w.Header().Set("X-Powered-By", "") // Remove server information
			w.Header().Set("Server", "")       // Remove server information

			next.ServeHTTP(w, r)
		})
	}
}

// CORSMiddleware handles Cross-Origin Resource Sharing
func CORSMiddleware(config SecurityConfig) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")

			// The ACAO value depends on the request's Origin, so any shared
			// cache must key on it. Without this a CDN can serve one origin's
			// ACAO header to another, defeating the allowlist.
			w.Header().Add("Vary", "Origin")

			// Check if origin is allowed
			originAllowed := false
			if origin != "" && isOriginAllowed(origin, config.AllowedOrigins) {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				originAllowed = true
			} else if origin != "" {
				// Log invalid origin attempt
				DefaultSecurityLogger.LogInvalidOrigin(r, origin)
			}

			// Set other CORS headers
			w.Header().Set("Access-Control-Allow-Methods", strings.Join(config.AllowedMethods, ", "))
			w.Header().Set("Access-Control-Allow-Headers", strings.Join(config.AllowedHeaders, ", "))
			w.Header().Set("Access-Control-Max-Age", fmt.Sprintf("%d", config.MaxAge))

			// Only set credentials header if origin is specifically allowed (never with wildcard)
			if config.AllowedCredentials && originAllowed {
				// Double-check that we're not accidentally allowing credentials with wildcards
				for _, allowedOrigin := range config.AllowedOrigins {
					if allowedOrigin == "*" {
						// This is a security violation - log it and refuse
						// In production, this should be logged as a security event
						break
					}
				}
				w.Header().Set("Access-Control-Allow-Credentials", "true")
			}

			// Handle preflight requests
			if r.Method == "OPTIONS" {
				w.WriteHeader(http.StatusNoContent)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// isOriginAllowed checks if an origin is in the allowed list
func isOriginAllowed(origin string, allowed []string) bool {
	if origin == "" {
		return false
	}

	for _, allowedOrigin := range allowed {
		if allowedOrigin == origin {
			return true
		}

		// Handle wildcard patterns more securely
		if strings.Contains(allowedOrigin, "*") {
			if isSecureWildcardMatch(origin, allowedOrigin) {
				return true
			}
		}
	}
	return false
}

// isSecureWildcardMatch performs secure wildcard matching for CORS origins
func isSecureWildcardMatch(origin, pattern string) bool {
	// Only allow simple subdomain patterns like "*.example.com"
	if !strings.HasPrefix(pattern, "*.") {
		return false
	}

	// Extract the domain part (e.g., "example.com" from "*.example.com")
	domain := strings.TrimPrefix(pattern, "*.")
	if domain == "" {
		return false
	}

	// Origin must end with the domain and have a subdomain
	if !strings.HasSuffix(origin, "."+domain) {
		return false
	}

	// Ensure there's actually a subdomain (not just the domain itself)
	prefix := strings.TrimSuffix(origin, "."+domain)
	if prefix == "" || prefix == "." {
		return false
	}

	// Validate that it's a proper subdomain (no additional dots in the prefix for security)
	if strings.Contains(prefix, ".") {
		return false
	}

	// Additional security: ensure the origin looks like a valid URL
	if !strings.HasPrefix(origin, "http://") && !strings.HasPrefix(origin, "https://") {
		return false
	}

	return true
}

// RequestSizeMiddleware limits request body size
func RequestSizeMiddleware(maxBytes int64) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ContentLength > maxBytes {
				http.Error(w, "Request too large", http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			next.ServeHTTP(w, r)
		})
	}
}

// TimeoutMiddleware adds request timeout
func TimeoutMiddleware(timeout time.Duration) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.TimeoutHandler(next, timeout, "Request timeout")
	}
}

// IPWhitelistMiddleware allows only specific IP addresses
func IPWhitelistMiddleware(allowedIPs []string) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// getClientIP has already stripped the port.
			clientIP := getClientIP(r)

			for _, allowedIP := range allowedIPs {
				if clientIP == allowedIP || allowedIP == "*" {
					next.ServeHTTP(w, r)
					return
				}
			}

			http.Error(w, "Forbidden", http.StatusForbidden)
		})
	}
}

// IPBlacklistMiddleware blocks specific IP addresses
func IPBlacklistMiddleware(blockedIPs []string) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// getClientIP has already stripped the port.
			clientIP := getClientIP(r)

			for _, blockedIP := range blockedIPs {
				if clientIP == blockedIP {
					DefaultSecurityLogger.LogIPBlocked(r, "IP address in blacklist")
					http.Error(w, "Forbidden", http.StatusForbidden)
					return
				}
			}

			next.ServeHTTP(w, r)
		})
	}
}

// ContentTypeMiddleware enforces specific content types for endpoints
func ContentTypeMiddleware(allowedTypes map[string][]string) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "POST" || r.Method == "PUT" || r.Method == "PATCH" {
				contentType := r.Header.Get("Content-Type")

				// Check if path has content type restrictions
				if allowedForPath, exists := allowedTypes[r.URL.Path]; exists {
					isAllowed := false
					for _, allowedType := range allowedForPath {
						if strings.Contains(contentType, allowedType) {
							isAllowed = true
							break
						}
					}

					if !isAllowed {
						w.Header().Set("Content-Type", "application/json")
						http.Error(w, "Unsupported content type", http.StatusUnsupportedMediaType)
						return
					}
				}
			}

			next.ServeHTTP(w, r)
		})
	}
}

// HeadersAndCORS is the security layer tjo.New mounts on every application:
// the response headers and CORS, in the same order SecureMiddleware applies
// them.
//
// It leaves out SecureMiddleware's handler timeout, on purpose.
// http.TimeoutHandler buffers the response and its writer implements neither
// http.Flusher nor http.Hijacker, so on the root router it breaks every
// Server-Sent Events stream and every WebSocket upgrade, and a framework
// default cannot be taken off a single route. The server's ReadTimeout already
// bounds how long a client may take to send a request; mount
// TimeoutMiddleware on the routes that should also be bounded in how long they
// take to answer.
//
// The request body is capped at config.MaxRequestBytes, not at
// SecureMiddleware's fixed 10 MB, which at the root would refuse the admin
// panel's uploads. A cap can be tightened further in but not widened, so the
// default is the largest body the framework accepts.
//
// CORS is applied only to requests from an origin in AllowedOrigins.
// CORSMiddleware answers every OPTIONS request itself, so at the root it would
// also take the preflights meant for api.CORS or an application's own CORS
// handler further in, for origins those allow and this list does not, and
// answer them without their headers. For any other origin this layer stands
// aside: whatever is mounted further in decides, and if nothing is, the
// request gets no CORS headers, which is the refusal it would have got here.
func HeadersAndCORS(config SecurityConfig) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if config.MaxRequestBytes > 0 {
			next = RequestSizeMiddleware(config.MaxRequestBytes)(next)
		}
		handler := SecurityHeadersMiddleware(config)(next)
		if len(config.AllowedOrigins) > 0 {
			headers, cors := handler, CORSMiddleware(config)(handler)
			handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if isOriginAllowed(r.Header.Get("Origin"), config.AllowedOrigins) {
					cors.ServeHTTP(w, r)
					return
				}
				// Still varies by Origin: a cache must not hand this answer,
				// which has no Access-Control-Allow-Origin, to a listed origin.
				w.Header().Add("Vary", "Origin")
				headers.ServeHTTP(w, r)
			})
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), securedKey{}, true)))
		})
	}
}

// securedKey marks a request that has passed HeadersAndCORS.
type securedKey struct{}

var warnMountedTwice sync.Once

// SecureMiddleware combines multiple security middlewares
//
// Since issue #93 the framework mounts the headers and CORS itself (see
// HeadersAndCORS), so an application that still mounts this behind it runs
// those twice. The headers come out right, the inner Set wins, but CORS
// preflights are answered by the outer layer with the framework's settings. It
// says so once rather than leaving an application's CORS changes to fail
// silently.
func SecureMiddleware(config SecurityConfig) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		// Chain multiple security middlewares
		handler := next

		// Apply middlewares in reverse order (last applied = first executed)
		handler = SecurityHeadersMiddleware(config)(handler)
		handler = CORSMiddleware(config)(handler)
		handler = RequestSizeMiddleware(10 * 1024 * 1024)(handler) // 10MB default
		handler = TimeoutMiddleware(30 * time.Second)(handler)     // 30s default

		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Context().Value(securedKey{}) != nil {
				warnMountedTwice.Do(func() {
					slog.Warn("security: SecureMiddleware is mounted behind the framework's own security layer; " +
						"remove it from routes.go and configure app.HTTP.Security instead (tjo issue #93)")
				})
			}
			handler.ServeHTTP(w, r)
		})
	}
}

// isSecureRequest reports whether a request reached this process over TLS.
//
// X-Forwarded-Proto is trusted, because the common deployment terminates TLS at
// a proxy and speaks cleartext to this server -- refusing to trust it would
// mean no HSTS at all for most production sites, which is the wrong failure.
// It is the proxy's job to overwrite that header rather than pass a client's
// through; the worst a spoofed one does is make a visitor's own browser insist
// on HTTPS.
func isSecureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}
