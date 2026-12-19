package security

import (
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// SecurityEventType represents different types of security events
type SecurityEventType string

const (
	EventRateLimitExceeded   SecurityEventType = "rate_limit_exceeded"
	EventCSRFFailure         SecurityEventType = "csrf_failure"
	EventSuspiciousRequest   SecurityEventType = "suspicious_request"
	EventInvalidOrigin       SecurityEventType = "invalid_origin"
	EventIPBlocked           SecurityEventType = "ip_blocked"
	EventAuthFailure         SecurityEventType = "auth_failure"
	EventSQLInjectionAttempt SecurityEventType = "sql_injection_attempt"
	EventXSSAttempt          SecurityEventType = "xss_attempt"
	EventPathTraversal       SecurityEventType = "path_traversal_attempt"
)

// SecurityEvent represents a security-related event
type SecurityEvent struct {
	Timestamp  time.Time              `json:"timestamp"`
	EventType  SecurityEventType      `json:"event_type"`
	Severity   string                 `json:"severity"` // low, medium, high, critical
	ClientIP   string                 `json:"client_ip"`
	UserAgent  string                 `json:"user_agent"`
	RequestURI string                 `json:"request_uri"`
	QueryKeys  []string               `json:"query_keys,omitempty"`
	Method     string                 `json:"method"`
	Headers    map[string]string      `json:"headers,omitempty"`
	UserID     string                 `json:"user_id,omitempty"`
	Message    string                 `json:"message"`
	Details    map[string]interface{} `json:"details,omitempty"`
	Action     string                 `json:"action"` // blocked, allowed, monitored
}

// SecurityLogger handles structured logging of security events
type SecurityLogger struct {
	logger       *log.Logger
	logQueryKeys atomic.Bool
}

// NewSecurityLogger creates a new security logger
func NewSecurityLogger(logger *log.Logger) *SecurityLogger {
	if logger == nil {
		logger = log.Default()
	}
	return &SecurityLogger{logger: logger}
}

// SetLogQueryKeys enables or disables logging sorted query parameter names
// (never values) on security events for this SecurityLogger instance. Off by
// default. Built-in middleware (CORSMiddleware, DoubleSubmitCSRFMiddleware,
// IPBlacklistMiddleware, InputValidationMiddleware, and DefaultSecurityMonitor)
// logs through DefaultSecurityLogger, so call
// security.DefaultSecurityLogger.SetLogQueryKeys(true) to enable it for them.
func (sl *SecurityLogger) SetLogQueryKeys(enabled bool) {
	sl.logQueryKeys.Store(enabled)
}

// newEvent builds a SecurityEvent for r using only the request path (never the
// query string, so tokens, OAuth codes, and signed download signatures in URLs
// never reach logs). When opt-in query key logging is enabled, only sorted
// parameter names are recorded.
func (sl *SecurityLogger) newEvent(r *http.Request, eventType SecurityEventType, severity, message, action string) SecurityEvent {
	ev := SecurityEvent{
		EventType:  eventType,
		Severity:   severity,
		RequestURI: requestPath(r),
		Message:    message,
		Action:     action,
	}
	if r != nil {
		ev.ClientIP = getClientIPForLogging(r)
		ev.UserAgent = r.UserAgent()
		ev.Method = r.Method
		if sl.logQueryKeys.Load() {
			ev.QueryKeys = queryKeys(r)
		}
	}
	return ev
}

// requestPath returns the escaped request path without query string, fragment,
// or userinfo. Using EscapedPath preserves percent-encoded '?' characters
// inside path segments (such as /files/a%3Fb) when LogEvent runs stripQuery.
func requestPath(r *http.Request) string {
	if r == nil {
		return ""
	}
	if r.URL != nil {
		return r.URL.EscapedPath()
	}
	return stripQuery(r.RequestURI)
}

// stripQuery removes any query string, fragment, and userinfo from raw so URLs
// recorded in logs (such as RequestURI or Referer) never carry secret query
// parameters.
func stripQuery(raw string) string {
	if raw == "" {
		return ""
	}
	if u, err := url.Parse(raw); err == nil && (u.Scheme != "" || u.Host != "") {
		u.User = nil
		u.RawQuery = ""
		u.ForceQuery = false
		u.Fragment = ""
		u.RawFragment = ""
		return u.String()
	}
	s, _, _ := strings.Cut(raw, "?")
	s, _, _ = strings.Cut(s, "#")
	return s
}

// queryKeys returns the sorted, deduplicated query parameter names of r, never
// their values.
func queryKeys(r *http.Request) []string {
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return nil
	}
	// ParseQuery returns any valid parameters even if one key/value has bad
	// percent-encoding; we only keep keys and never log values.
	vals, _ := url.ParseQuery(r.URL.RawQuery)
	if len(vals) == 0 {
		return nil
	}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// LogEvent logs a security event in structured format
func (sl *SecurityLogger) LogEvent(event SecurityEvent) {
	// Ensure timestamp is set
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now()
	}
	// Defense in depth: strip query strings even if a caller populated
	// RequestURI directly instead of going through the helper methods.
	event.RequestURI = stripQuery(event.RequestURI)

	// Convert to JSON for structured logging
	if jsonData, err := json.Marshal(event); err == nil {
		sl.logger.Printf("[SECURITY] %s", string(jsonData))
	} else {
		// Fallback to simple logging if JSON marshaling fails
		sl.logger.Printf("[SECURITY] %s - %s - %s - %s",
			event.EventType, event.Severity, event.ClientIP, event.Message)
	}
}

// LogRateLimitExceeded logs rate limit violations
func (sl *SecurityLogger) LogRateLimitExceeded(r *http.Request, limit int, duration time.Duration) {
	event := sl.newEvent(r, EventRateLimitExceeded, "medium", "Rate limit exceeded", "blocked")
	event.Details = map[string]interface{}{
		"limit":    limit,
		"duration": duration.String(),
	}
	sl.LogEvent(event)
}

// LogCSRFFailure logs CSRF token validation failures
func (sl *SecurityLogger) LogCSRFFailure(r *http.Request, reason string) {
	event := sl.newEvent(r, EventCSRFFailure, "high", "CSRF validation failed", "blocked")
	var referer, origin string
	if r != nil {
		referer = stripQuery(r.Header.Get("Referer"))
		origin = r.Header.Get("Origin")
	}
	event.Details = map[string]interface{}{
		"reason":  reason,
		"referer": referer,
		"origin":  origin,
	}
	sl.LogEvent(event)
}

// LogSuspiciousRequest logs requests that match suspicious patterns
func (sl *SecurityLogger) LogSuspiciousRequest(r *http.Request, reason string, severity string) {
	event := sl.newEvent(r, EventSuspiciousRequest, severity, "Suspicious request detected", "monitored")
	event.Details = map[string]interface{}{
		"reason": reason,
	}
	sl.LogEvent(event)
}

// LogInvalidOrigin logs invalid CORS origins
func (sl *SecurityLogger) LogInvalidOrigin(r *http.Request, origin string) {
	event := sl.newEvent(r, EventInvalidOrigin, "medium", "Invalid origin in CORS request", "blocked")
	event.Details = map[string]interface{}{
		"origin":          origin,
		"allowed_origins": "check_configuration",
	}
	sl.LogEvent(event)
}

// LogIPBlocked logs blocked IP addresses
func (sl *SecurityLogger) LogIPBlocked(r *http.Request, reason string) {
	event := sl.newEvent(r, EventIPBlocked, "high", "IP address blocked", "blocked")
	event.Details = map[string]interface{}{
		"reason": reason,
	}
	sl.LogEvent(event)
}

// LogAuthFailure logs authentication failures
func (sl *SecurityLogger) LogAuthFailure(r *http.Request, userID string, reason string) {
	event := sl.newEvent(r, EventAuthFailure, "medium", "Authentication failed", "blocked")
	event.UserID = userID
	event.Details = map[string]interface{}{
		"reason": reason,
	}
	sl.LogEvent(event)
}

// LogSQLInjectionAttempt logs potential SQL injection attempts
func (sl *SecurityLogger) LogSQLInjectionAttempt(r *http.Request, payload string) {
	event := sl.newEvent(r, EventSQLInjectionAttempt, "critical", "Potential SQL injection attempt detected", "blocked")
	event.Details = map[string]interface{}{
		"payload": payload,
	}
	sl.LogEvent(event)
}

// LogXSSAttempt logs potential XSS attempts
func (sl *SecurityLogger) LogXSSAttempt(r *http.Request, payload string) {
	event := sl.newEvent(r, EventXSSAttempt, "high", "Potential XSS attempt detected", "blocked")
	event.Details = map[string]interface{}{
		"payload": payload,
	}
	sl.LogEvent(event)
}

// LogPathTraversal logs potential path traversal attempts
func (sl *SecurityLogger) LogPathTraversal(r *http.Request, path string) {
	event := sl.newEvent(r, EventPathTraversal, "high", "Potential path traversal attempt detected", "blocked")
	event.Details = map[string]interface{}{
		"attempted_path": path,
	}
	sl.LogEvent(event)
}

// getClientIPForLogging safely extracts client IP for logging purposes
func getClientIPForLogging(r *http.Request) string {
	// Use the secure getClientIP function but fallback to headers for logging visibility
	ip := getClientIP(r)

	// Also include forwarded headers in a safe way for analysis
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		return ip + " (XFF: " + xff + ")"
	}
	if xri := r.Header.Get("X-Real-IP"); xri != "" {
		return ip + " (XRI: " + xri + ")"
	}

	return ip
}

// SecurityLoggerMiddleware creates middleware that logs security events
func SecurityLoggerMiddleware(logger *SecurityLogger) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Add logger to request context for use by other middleware
			// (This would require context modifications not shown here)

			next.ServeHTTP(w, r)
		})
	}
}

// Global security logger instance (can be configured per application)
var DefaultSecurityLogger = NewSecurityLogger(nil)
