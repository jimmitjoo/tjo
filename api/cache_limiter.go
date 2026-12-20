package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"strconv"
	"time"
)

// Counter is an atomic counter on a backend every instance shares. The
// cache package's RedisCache and SQLCache are Counters (cache.Counter).
type Counter interface {
	Incr(ctx context.Context, key string, ttl time.Duration) (int64, error)
	ResetCounter(ctx context.Context, key string) error
}

// ContextRateLimiter is a RateLimiter that can carry the request's context
// and say that it failed. RateLimitMiddleware prefers it.
type ContextRateLimiter interface {
	// AllowContext reports whether key may make a request. With a non-nil
	// error, the decision is the limiter's failure mode, and info is not a
	// count.
	AllowContext(ctx context.Context, key string) (allowed bool, info *RateLimitInfo, err error)
}

// FailMode is what a limiter does when its backend fails.
type FailMode int

const (
	// FailClosed refuses the request: the default, and the one for login,
	// password reset and anything else a limit protects.
	FailClosed FailMode = iota
	// FailOpen lets the request through without a limit.
	FailOpen
)

// CacheLimiterConfig configures NewCacheLimiter.
type CacheLimiterConfig struct {
	Limit  int           // requests per window
	Window time.Duration // at least a millisecond
	// Prefix starts every counter key; default "ratelimit:".
	Prefix string
	// OnError is what a backend failure does; the zero value is FailClosed.
	OnError FailMode
	// Timeout bounds Allow, which has no context; default one second.
	// AllowContext uses the request's context instead.
	Timeout time.Duration
	// Clock replaces time.Now, as the application's Clock does.
	Clock func() time.Time
	// Log hears every backend failure; default slog.Warn. The key is the
	// hashed one, never the client's.
	Log func(key string, err error)
}

// CacheLimiter is a fixed-window rate limit counted on a shared backend, so
// it holds across every instance of the application (#400). The window is
// aligned to the clock: a limit of 100 a minute is 100 from :00 to :59. Up to
// twice the limit can get through around the boundary of two windows.
//
// It is a RateLimiter and a ContextRateLimiter, so it can be assigned to
// api.APIConfig.RateLimiter or passed to RateLimitMiddleware as it is.
type CacheLimiter struct {
	counter Counter
	cfg     CacheLimiterConfig
	window  int64 // ms
}

var (
	_ RateLimiter        = (*CacheLimiter)(nil)
	_ ContextRateLimiter = (*CacheLimiter)(nil)
)

// NewCacheLimiter returns a limiter counting on c.
func NewCacheLimiter(c Counter, cfg CacheLimiterConfig) (*CacheLimiter, error) {
	switch {
	case c == nil:
		return nil, errors.New("api: NewCacheLimiter needs a Counter, such as a cache.RedisCache or cache.SQLCache")
	case cfg.Limit <= 0:
		return nil, errors.New("api: CacheLimiterConfig.Limit must be positive")
	case cfg.Window < time.Millisecond:
		return nil, errors.New("api: CacheLimiterConfig.Window must be at least a millisecond")
	case cfg.OnError != FailClosed && cfg.OnError != FailOpen:
		return nil, errors.New("api: CacheLimiterConfig.OnError must be FailClosed or FailOpen")
	}
	if cfg.Prefix == "" {
		cfg.Prefix = "ratelimit:"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = time.Second
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = func(key string, err error) {
			slog.Warn("api: rate limit backend failed", "key", key, "error", err)
		}
	}
	return &CacheLimiter{counter: c, cfg: cfg, window: cfg.Window.Milliseconds()}, nil
}

// counterKey is key's counter in the window now is in, and the window's end.
// The window is keyed by its index, so windows under a second are apart.
func (l *CacheLimiter) counterKey(key string, now time.Time) (string, time.Time) {
	sum := sha256.Sum256([]byte(key))
	bucket := now.UnixMilli() / l.window
	return l.cfg.Prefix + hex.EncodeToString(sum[:16]) + ":" + strconv.FormatInt(bucket, 10),
		time.UnixMilli((bucket + 1) * l.window)
}

// AllowContext counts one request for key.
func (l *CacheLimiter) AllowContext(ctx context.Context, key string) (bool, *RateLimitInfo, error) {
	now := l.cfg.Clock()
	ck, reset := l.counterKey(key, now)
	info := &RateLimitInfo{Limit: l.cfg.Limit, Reset: reset}
	// The counter lives a second past its window, so clocks a little apart
	// between instances still count into the same one.
	n, err := l.counter.Incr(ctx, ck, l.cfg.Window+time.Second)
	if err != nil {
		l.cfg.Log(ck, err)
		info.RetryAfter = 1
		return l.cfg.OnError == FailOpen, info, err
	}
	if n <= int64(l.cfg.Limit) {
		info.Remaining = l.cfg.Limit - int(n)
		return true, info, nil
	}
	info.RetryAfter = max(1, int((reset.Sub(now)+time.Second-1)/time.Second))
	return false, info, nil
}

// Allow is AllowContext bounded by Timeout. Its info is never nil.
func (l *CacheLimiter) Allow(key string) (bool, *RateLimitInfo) {
	ctx, cancel := context.WithTimeout(context.Background(), l.cfg.Timeout)
	defer cancel()
	ok, info, _ := l.AllowContext(ctx, key)
	return ok, info
}

// Reset clears key's count in the current window.
func (l *CacheLimiter) Reset(key string) {
	ctx, cancel := context.WithTimeout(context.Background(), l.cfg.Timeout)
	defer cancel()
	ck, _ := l.counterKey(key, l.cfg.Clock())
	if err := l.counter.ResetCounter(ctx, ck); err != nil {
		l.cfg.Log(ck, err)
	}
}
