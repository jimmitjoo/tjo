package security

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"strconv"
	"time"
)

// Counter is an atomic counter on a backend every instance shares, such as
// cache.RedisCache or cache.SQLCache (cache.Counter). With
// ThrottleConfig.Counter set, each address's budget is counted there, so it
// holds across every instance of the application (#400).
type Counter interface {
	Incr(ctx context.Context, key string, ttl time.Duration) (int64, error)
	ResetCounter(ctx context.Context, key string) error
}

// sharedCountTimeout bounds one count on the backend.
const sharedCountTimeout = time.Second

func (t *IPThrottler) clock() time.Time {
	if t.config.Clock != nil {
		return t.config.Clock()
	}
	return time.Now()
}

// sharedWindow is the window the shared budget is counted in, and the limit
// in it: RequestsPerMinute (reduced by penalties) for each minute of
// WindowSize, at least one.
func (t *IPThrottler) sharedWindow(perMinute int) (time.Duration, int64) {
	window := t.config.WindowSize
	if window < time.Second {
		window = time.Minute
	}
	return window, max(1, int64(perMinute)*int64(window)/int64(time.Minute))
}

// allowShared counts one request for ip on the shared Counter. It is called
// with no lock held: the count goes over the network, and GetStats and the
// sweeps take t.mu and the address's lock in the meantime.
func (t *IPThrottler) allowShared(ctx context.Context, ip string, stats *ipStatistics) (bool, string, error) {
	stats.mu.Lock()
	perMinute := t.getCurrentLimit(stats)
	stats.mu.Unlock()

	window, limit := t.sharedWindow(perMinute)
	bucket := t.clock().UnixMilli() / window.Milliseconds()
	sum := sha256.Sum256([]byte(ip))
	key := "ipthrottle:" + hex.EncodeToString(sum[:16]) + ":" + strconv.FormatInt(bucket, 10)

	ctx, cancel := context.WithTimeout(ctx, sharedCountTimeout)
	defer cancel()
	n, err := t.config.Counter.Incr(ctx, key, window+time.Second)
	if err != nil {
		slog.Warn("security: the shared throttle's backend failed", "key", key, "fail_open", t.config.CounterFailOpen, "error", err)
		if t.config.CounterFailOpen {
			return true, "Rate limit backend unavailable, allowed", err
		}
		return false, "Rate limit backend unavailable", err
	}
	if n > limit {
		return false, "Rate limit exceeded", nil
	}
	stats.mu.Lock()
	stats.totalRequests++
	stats.mu.Unlock()
	return true, "Request allowed", nil
}
