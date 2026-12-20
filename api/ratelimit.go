package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/jimmitjoo/tjo/internal/clientip"
)

// RateLimiter interface for different rate limiting strategies
type RateLimiter interface {
	Allow(key string) (bool, *RateLimitInfo)
	Reset(key string)
}

// RateLimitInfo contains rate limit information
type RateLimitInfo struct {
	Limit      int
	Remaining  int
	Reset      time.Time
	RetryAfter int // seconds
}

// TokenBucket implements token bucket rate limiting
type TokenBucket struct {
	mu       sync.RWMutex
	buckets  map[string]*bucket
	rate     int           // tokens per interval
	capacity int           // max tokens
	interval time.Duration // refill interval
	cleanup  time.Duration // cleanup interval for old buckets
	stop     chan struct{} // channel to stop cleanup routine
	stopped  bool          // flag to track if stopped
}

type bucket struct {
	tokens     int
	lastRefill time.Time
}

// NewTokenBucket creates a new token bucket rate limiter
func NewTokenBucket(rate, capacity int, interval time.Duration) *TokenBucket {
	tb := &TokenBucket{
		buckets:  make(map[string]*bucket),
		rate:     rate,
		capacity: capacity,
		interval: interval,
		cleanup:  interval * 10, // cleanup buckets older than 10 intervals
		stop:     make(chan struct{}),
		stopped:  false,
	}

	// Start cleanup goroutine
	go tb.cleanupRoutine()

	return tb
}

// Allow checks if request is allowed
func (tb *TokenBucket) Allow(key string) (bool, *RateLimitInfo) {
	tb.mu.Lock()
	defer tb.mu.Unlock()

	now := time.Now()
	b, exists := tb.buckets[key]

	if !exists {
		// Create new bucket
		b = &bucket{
			tokens:     tb.capacity,
			lastRefill: now,
		}
		tb.buckets[key] = b
	}

	// Refill tokens
	elapsed := now.Sub(b.lastRefill)
	tokensToAdd := int(elapsed/tb.interval) * tb.rate
	if tokensToAdd > 0 {
		b.tokens = min(b.tokens+tokensToAdd, tb.capacity)
		b.lastRefill = now
	}

	// Check if request is allowed
	allowed := b.tokens > 0
	if allowed {
		b.tokens--
	}

	// Calculate reset time
	resetTime := b.lastRefill.Add(tb.interval)
	retryAfter := 0
	if !allowed {
		retryAfter = int(resetTime.Sub(now).Seconds())
		if retryAfter < 1 {
			retryAfter = 1
		}
	}

	info := &RateLimitInfo{
		Limit:      tb.capacity,
		Remaining:  b.tokens,
		Reset:      resetTime,
		RetryAfter: retryAfter,
	}

	return allowed, info
}

// Reset resets the bucket for a key
func (tb *TokenBucket) Reset(key string) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	delete(tb.buckets, key)
}

// cleanupRoutine removes old buckets
func (tb *TokenBucket) cleanupRoutine() {
	ticker := time.NewTicker(tb.cleanup)
	defer ticker.Stop()

	for {
		select {
		case <-tb.stop:
			return
		case <-ticker.C:
			tb.mu.Lock()
			if tb.stopped {
				tb.mu.Unlock()
				return
			}
			now := time.Now()
			for key, b := range tb.buckets {
				if now.Sub(b.lastRefill) > tb.cleanup {
					delete(tb.buckets, key)
				}
			}
			tb.mu.Unlock()
		}
	}
}

// Stop gracefully stops the token bucket and cleans up resources
func (tb *TokenBucket) Stop() {
	tb.mu.Lock()
	if !tb.stopped {
		tb.stopped = true
		close(tb.stop)
	}
	tb.mu.Unlock()
}

// SlidingWindow implements sliding window rate limiting
type SlidingWindow struct {
	mu       sync.RWMutex
	windows  map[string]*window
	limit    int
	duration time.Duration
	cleanup  time.Duration
	stop     chan struct{} // channel to stop cleanup routine
	stopped  bool          // flag to track if stopped
}

type window struct {
	requests []time.Time
}

// NewSlidingWindow creates a new sliding window rate limiter
func NewSlidingWindow(limit int, duration time.Duration) *SlidingWindow {
	sw := &SlidingWindow{
		windows:  make(map[string]*window),
		limit:    limit,
		duration: duration,
		cleanup:  duration * 2,
		stop:     make(chan struct{}),
		stopped:  false,
	}

	// Start cleanup goroutine
	go sw.cleanupRoutine()

	return sw
}

// Allow checks if request is allowed
func (sw *SlidingWindow) Allow(key string) (bool, *RateLimitInfo) {
	sw.mu.Lock()
	defer sw.mu.Unlock()

	now := time.Now()
	w, exists := sw.windows[key]

	if !exists {
		w = &window{
			requests: make([]time.Time, 0, sw.limit),
		}
		sw.windows[key] = w
	}

	// Remove old requests outside the window
	cutoff := now.Add(-sw.duration)
	validRequests := make([]time.Time, 0, len(w.requests))
	for _, t := range w.requests {
		if t.After(cutoff) {
			validRequests = append(validRequests, t)
		}
	}
	w.requests = validRequests

	// Check if request is allowed
	allowed := len(w.requests) < sw.limit
	if allowed {
		w.requests = append(w.requests, now)
	}

	// Calculate reset time and retry after
	resetTime := now.Add(sw.duration)
	retryAfter := 0
	if !allowed && len(w.requests) > 0 {
		oldestRequest := w.requests[0]
		retryAfter = int(oldestRequest.Add(sw.duration).Sub(now).Seconds())
		if retryAfter < 1 {
			retryAfter = 1
		}
		resetTime = oldestRequest.Add(sw.duration)
	}

	info := &RateLimitInfo{
		Limit:      sw.limit,
		Remaining:  sw.limit - len(w.requests),
		Reset:      resetTime,
		RetryAfter: retryAfter,
	}

	return allowed, info
}

// Reset resets the window for a key
func (sw *SlidingWindow) Reset(key string) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	delete(sw.windows, key)
}

// cleanupRoutine removes old windows
func (sw *SlidingWindow) cleanupRoutine() {
	ticker := time.NewTicker(sw.cleanup)
	defer ticker.Stop()

	for {
		select {
		case <-sw.stop:
			return
		case <-ticker.C:
			sw.mu.Lock()
			if sw.stopped {
				sw.mu.Unlock()
				return
			}
			now := time.Now()
			cutoff := now.Add(-sw.cleanup)
			for key, w := range sw.windows {
				if len(w.requests) == 0 || w.requests[len(w.requests)-1].Before(cutoff) {
					delete(sw.windows, key)
				}
			}
			sw.mu.Unlock()
		}
	}
}

// Stop gracefully stops the sliding window and cleans up resources
func (sw *SlidingWindow) Stop() {
	sw.mu.Lock()
	if !sw.stopped {
		sw.stopped = true
		close(sw.stop)
	}
	sw.mu.Unlock()
}

// RateLimitMiddleware creates rate limiting middleware
func RateLimitMiddleware(limiter RateLimiter, keyFunc func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := keyFunc(r)
			var (
				allowed bool
				info    *RateLimitInfo
				err     error
			)
			if cl, ok := limiter.(ContextRateLimiter); ok {
				allowed, info, err = cl.AllowContext(r.Context(), key)
			} else {
				allowed, info = limiter.Allow(key)
			}

			// The backend failed: there is no count to report, and refusing
			// is not the client's fault, so it is not a 429 (#400).
			if err != nil {
				if !allowed {
					w.Header().Set("Retry-After", "1")
					ErrorFor(w, r, http.StatusServiceUnavailable, "RATE_LIMIT_UNAVAILABLE",
						"Rate limiting is unavailable. Please try again shortly.", nil)
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			if info == nil {
				info = &RateLimitInfo{}
			} else {
				w.Header().Set("X-RateLimit-Limit", strconv.Itoa(info.Limit))
				w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(info.Remaining))
				w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(info.Reset.Unix(), 10))
			}

			if !allowed {
				w.Header().Set("Retry-After", strconv.Itoa(info.RetryAfter))

				// Log the rate limit violation
				if info.RetryAfter > 0 {
					// This would require importing the security package
					// For now, we'll add a comment indicating where security logging should go
					// security.DefaultSecurityLogger.LogRateLimitExceeded(r, info.Limit, time.Duration(info.RetryAfter) * time.Second)
				}

				ErrorFor(w, r, http.StatusTooManyRequests, "RATE_LIMIT_EXCEEDED",
					"Rate limit exceeded. Please try again later.",
					map[string]interface{}{
						"limit":       info.Limit,
						"retry_after": info.RetryAfter,
						"reset":       info.Reset.Unix(),
					})
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// IPKeyFunc returns client IP as rate limit key
func IPKeyFunc(r *http.Request) string {
	return GetClientIP(r, nil)
}

// GetClientIP returns the client's address for a rate limit key.
//
// Without trusted proxies it is the connection's own address: headers are
// never read. With them, and only when the connection comes from one,
// X-Forwarded-For is walked from the right past the trusted proxies and the
// first other address is the client; X-Real-IP is read after it, the same
// way. The entries a client writes itself (the leftmost) are never used, and
// a value that is not an IP is never a key (#345).
func GetClientIP(r *http.Request, trustedProxies []string) string {
	if len(trustedProxies) == 0 {
		return clientip.Peer(r)
	}
	return clientip.Resolve(r, func(ip string) bool { return isIPTrusted(ip, trustedProxies) },
		"X-Forwarded-For", "X-Real-IP")
}

// isIPTrusted checks if an IP is in the trusted proxy list
func isIPTrusted(ip string, trustedProxies []string) bool {
	for _, trusted := range trustedProxies {
		if ip == trusted {
			return true
		}
	}
	return false
}

// TrustedProxyIPKeyFunc returns a key function that validates proxy headers
func TrustedProxyIPKeyFunc(trustedProxies []string) func(*http.Request) string {
	return func(r *http.Request) string {
		return GetClientIP(r, trustedProxies)
	}
}

// UserKeyFunc returns user ID as rate limit key (requires authentication)
func UserKeyFunc(userIDFunc func(*http.Request) string) func(*http.Request) string {
	return func(r *http.Request) string {
		if userID := userIDFunc(r); userID != "" {
			return fmt.Sprintf("user:%s", userID)
		}
		// Fall back to IP if no user ID
		return IPKeyFunc(r)
	}
}

// verifiedAPIKey is the context key WithVerifiedAPIKey stores under.
type verifiedAPIKey struct{}

// WithVerifiedAPIKey records which API key the request was authenticated
// with, for APIKeyFunc. Call it in the middleware that has checked the key,
// with a stable id for it (the key's id, or the key itself), and mount the
// APIKeyFunc limiter after that middleware.
func WithVerifiedAPIKey(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, verifiedAPIKey{}, id)
}

// APIKeyFunc is a rate limit key per verified API key, and per client
// address for every other request.
//
// It reads only what WithVerifiedAPIKey recorded, never the X-API-Key
// header: an unchecked header let one client send a new invented key per
// request and get a new bucket each time (#347). The id is hashed, so the
// limiter keeps a fixed-length key and never the credential itself.
func APIKeyFunc(r *http.Request) string {
	if id, ok := r.Context().Value(verifiedAPIKey{}).(string); ok && id != "" {
		sum := sha256.Sum256([]byte(id))
		return "api:" + hex.EncodeToString(sum[:16])
	}
	return IPKeyFunc(r)
}

// min returns the minimum of two integers
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
