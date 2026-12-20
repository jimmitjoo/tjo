package security

import (
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jimmitjoo/tjo/internal/clientip"
)

// ThrottleConfig holds IP-based throttling configuration
type ThrottleConfig struct {
	// Basic rate limiting
	RequestsPerMinute int
	BurstSize         int
	WindowSize        time.Duration

	// Progressive penalties
	EnableProgressive bool
	MaxPenaltyMinutes int

	// Suspicious behavior detection
	EnableSuspiciousDetection bool
	SuspiciousThreshold       int // Failed requests in window
	SuspiciousPenaltyMinutes  int

	// Subnet-based limiting
	EnableSubnetLimiting    bool
	SubnetRequestsPerMinute int
	SubnetMask              int // /24, /16, etc.

	// Whitelist/Blacklist
	WhitelistedIPs []string
	BlacklistedIPs []string

	// Custom headers to check for real IP
	TrustedProxyHeaders []string
	TrustedProxies      []string

	// Counter, when set, counts each address's requests on a backend every
	// instance shares (cache.RedisCache or cache.SQLCache), so the budget
	// holds behind a load balancer (#400). The budget is RequestsPerMinute
	// in each minute of WindowSize, in windows aligned to the clock, and
	// BurstSize is not used. Penalties, suspicious-behaviour detection,
	// subnet limits and the lists stay in each instance.
	Counter Counter
	// CounterFailOpen lets requests through when Counter fails. The default
	// refuses them with 503.
	CounterFailOpen bool
	// Clock replaces time.Now for the shared windows, as the application's
	// Clock does.
	Clock func() time.Time
}

// DefaultThrottleConfig returns sensible defaults
func DefaultThrottleConfig() ThrottleConfig {
	return ThrottleConfig{
		RequestsPerMinute:         100,
		BurstSize:                 20,
		WindowSize:                time.Minute,
		EnableProgressive:         true,
		MaxPenaltyMinutes:         60,
		EnableSuspiciousDetection: true,
		SuspiciousThreshold:       10,
		SuspiciousPenaltyMinutes:  15,
		EnableSubnetLimiting:      true,
		SubnetRequestsPerMinute:   500,
		SubnetMask:                24,
		TrustedProxyHeaders:       []string{"X-Forwarded-For", "X-Real-IP", "CF-Connecting-IP"},
		TrustedProxies:            []string{"127.0.0.1", "::1"},
	}
}

// IPThrottler manages IP-based request throttling
type IPThrottler struct {
	config      ThrottleConfig
	ipStats     map[string]*ipStatistics
	subnetStats map[string]*subnetStatistics
	mu          sync.RWMutex
	maxIPs      int           // maxTrackedIPs, smaller in tests
	overflow    *ipStatistics // shared by new addresses when no entry can go

	// stop ends the cleanup goroutine. Without it every throttler leaked a
	// goroutine and a ticker for the lifetime of the process.
	stop     chan struct{}
	stopOnce sync.Once
}

// maxTrackedIPs caps ipStats. Entries are created per unique client address,
// so without a ceiling a botnet grows the map until the process runs out of
// memory. The cleanup sweep is periodic and cannot bound size on its own.
// getIPStats keeps the map at this size; see there for what it lets go.
const maxTrackedIPs = 100000

// evictTries bounds the search for an entry to let go when ipStats is full.
const evictTries = 64

// ipStatistics tracks statistics for individual IP addresses
type ipStatistics struct {
	tokens         float64
	lastUpdate     time.Time
	totalRequests  int64
	failedRequests int64
	lastFailure    time.Time
	penaltyUntil   time.Time
	// blacklistedUntil replaces a bool plus a goroutine that slept for the
	// penalty and flipped it back. That spawned one uncancellable goroutine
	// per blacklisting -- at a rate the attacker controls, parked for up to
	// two hours each.
	blacklistedUntil time.Time
	mu               sync.Mutex
}

// isBlacklistedNow reports whether the penalty is still in force. Caller must
// hold stats.mu.
func (s *ipStatistics) isBlacklistedNow(now time.Time) bool {
	return now.Before(s.blacklistedUntil)
}

// isBlocked reports whether a penalty or a blacklisting is in force: such an
// address is never forgotten, by eviction or by the sweep, or forgetting it
// would lift it. Caller must hold stats.mu.
func (s *ipStatistics) isBlocked(now time.Time) bool {
	return now.Before(s.penaltyUntil) || s.isBlacklistedNow(now)
}

// subnetStatistics tracks statistics for IP subnets
type subnetStatistics struct {
	tokens     float64
	lastUpdate time.Time
	mu         sync.Mutex
}

// NewIPThrottler creates a new IP throttler
func NewIPThrottler(config ThrottleConfig) *IPThrottler {
	throttler := &IPThrottler{
		config:      config,
		ipStats:     make(map[string]*ipStatistics),
		subnetStats: make(map[string]*subnetStatistics),
		maxIPs:      maxTrackedIPs,
		overflow:    &ipStatistics{tokens: float64(config.BurstSize), lastUpdate: time.Now()},
		stop:        make(chan struct{}),
	}

	// Start cleanup goroutine
	go throttler.cleanup()

	return throttler
}

// Allow checks if a request from an IP should be allowed
func (t *IPThrottler) Allow(r *http.Request) (bool, string) {
	ok, why, _ := t.allow(r)
	return ok, why
}

// allow is Allow, with the error of a shared Counter that failed.
func (t *IPThrottler) allow(r *http.Request) (bool, string, error) {
	clientIP := t.getRealIP(r)

	// Check blacklist first
	if t.isBlacklisted(clientIP) {
		return false, "IP blacklisted", nil
	}

	// Check whitelist
	if t.isWhitelisted(clientIP) {
		return true, "IP whitelisted", nil
	}

	stats := t.getIPStats(clientIP)
	if ok, why := t.refill(stats, time.Now()); !ok {
		return false, why, nil
	}

	// Asked without the address's lock: a new subnet takes t.mu, and the one
	// order is t.mu before an address's lock, as GetStats and the sweeps take
	// them. Holding the address's lock here deadlocked against those (#333).
	if t.config.EnableSubnetLimiting && !t.allowSubnet(clientIP) {
		return false, "Subnet rate limit exceeded", nil
	}

	if t.config.Counter != nil {
		return t.allowShared(r.Context(), clientIP, stats)
	}

	stats.mu.Lock()
	defer stats.mu.Unlock()
	if stats.tokens >= 1.0 {
		stats.tokens -= 1.0
		stats.totalRequests++
		return true, "Request allowed", nil
	}
	return false, "Rate limit exceeded", nil
}

// refill refuses an address that is blocked, and otherwise adds the tokens it
// has earned since its last request.
func (t *IPThrottler) refill(stats *ipStatistics, now time.Time) (bool, string) {
	stats.mu.Lock()
	defer stats.mu.Unlock()

	if now.Before(stats.penaltyUntil) {
		return false, "IP under penalty"
	}
	if stats.isBlacklistedNow(now) {
		return false, "IP temporarily blacklisted"
	}

	timePassed := now.Sub(stats.lastUpdate)
	stats.lastUpdate = now

	// The rate may be reduced by penalties.
	currentLimit := t.getCurrentLimit(stats)
	stats.tokens += timePassed.Seconds() * (float64(currentLimit) / 60.0)
	if burst := float64(t.config.BurstSize); stats.tokens > burst {
		stats.tokens = burst
	}
	return true, ""
}

// RecordFailure records a failed request for an IP
func (t *IPThrottler) RecordFailure(r *http.Request, statusCode int) {
	if statusCode < 400 {
		return // Not a failure
	}

	clientIP := t.getRealIP(r)
	stats := t.getIPStats(clientIP)
	if stats == t.overflow {
		// Shared by every address the map had no room for: a failure counted
		// here, or a penalty earned here, would hold all of them to one
		// client's record.
		return
	}

	stats.mu.Lock()
	defer stats.mu.Unlock()

	stats.failedRequests++
	stats.lastFailure = time.Now()

	// Apply progressive penalties if enabled
	if t.config.EnableProgressive {
		t.applyProgressivePenalty(stats)
	}

	// Check for suspicious behavior
	if t.config.EnableSuspiciousDetection {
		t.checkSuspiciousBehavior(stats)
	}
}

// getCurrentLimit calculates current rate limit with penalties
func (t *IPThrottler) getCurrentLimit(stats *ipStatistics) int {
	baseLimit := t.config.RequestsPerMinute

	if !t.config.EnableProgressive {
		return baseLimit
	}

	// Reduce limit based on failure rate
	if stats.totalRequests > 0 {
		failureRate := float64(stats.failedRequests) / float64(stats.totalRequests)
		if failureRate > 0.5 {
			return baseLimit / 4 // Severely limit problematic IPs
		} else if failureRate > 0.2 {
			return baseLimit / 2 // Moderately limit
		}
	}

	return baseLimit
}

// applyProgressivePenalty applies increasing penalties for repeated failures
func (t *IPThrottler) applyProgressivePenalty(stats *ipStatistics) {
	// Calculate penalty duration based on failure count
	penaltyMinutes := int(stats.failedRequests / 10) // 1 minute per 10 failures
	if penaltyMinutes > t.config.MaxPenaltyMinutes {
		penaltyMinutes = t.config.MaxPenaltyMinutes
	}

	if penaltyMinutes > 0 {
		stats.penaltyUntil = time.Now().Add(time.Duration(penaltyMinutes) * time.Minute)
	}
}

// checkSuspiciousBehavior detects and penalizes suspicious behavior patterns
func (t *IPThrottler) checkSuspiciousBehavior(stats *ipStatistics) {
	// Check if recent failures exceed threshold
	recentWindow := 5 * time.Minute
	if time.Since(stats.lastFailure) < recentWindow &&
		stats.failedRequests >= int64(t.config.SuspiciousThreshold) {

		// Apply suspicious behavior penalty
		penaltyDuration := time.Duration(t.config.SuspiciousPenaltyMinutes) * time.Minute
		stats.penaltyUntil = time.Now().Add(penaltyDuration)

		// Temporarily blacklist if very suspicious
		if stats.failedRequests >= int64(t.config.SuspiciousThreshold*2) {
			stats.blacklistedUntil = time.Now().Add(penaltyDuration * 2)
			// Auto-unblacklist after penalty period
		}
	}
}

// allowSubnet checks subnet-based rate limiting
func (t *IPThrottler) allowSubnet(clientIP string) bool {
	subnet := t.getSubnet(clientIP, t.config.SubnetMask)
	if subnet == "" {
		return true // Allow if we can't determine subnet
	}

	t.mu.RLock()
	subnetStats, exists := t.subnetStats[subnet]
	t.mu.RUnlock()

	if !exists {
		t.mu.Lock()
		if subnetStats, exists = t.subnetStats[subnet]; !exists {
			subnetStats = &subnetStatistics{
				tokens:     float64(t.config.SubnetRequestsPerMinute),
				lastUpdate: time.Now(),
			}
			t.subnetStats[subnet] = subnetStats
		}
		t.mu.Unlock()
	}

	subnetStats.mu.Lock()
	defer subnetStats.mu.Unlock()

	// Update subnet tokens
	now := time.Now()
	timePassed := now.Sub(subnetStats.lastUpdate)
	subnetStats.lastUpdate = now

	tokensToAdd := timePassed.Seconds() * (float64(t.config.SubnetRequestsPerMinute) / 60.0)
	subnetStats.tokens += tokensToAdd

	// Cap at configured limit
	if subnetStats.tokens > float64(t.config.SubnetRequestsPerMinute) {
		subnetStats.tokens = float64(t.config.SubnetRequestsPerMinute)
	}

	// Check if subnet request can be allowed
	if subnetStats.tokens >= 1.0 {
		subnetStats.tokens -= 1.0
		return true
	}

	return false
}

// getRealIP extracts the real client IP considering proxies.
//
// Proxy headers are consulted only when the peer is itself a trusted proxy.
// RemoteAddr is the one value a client cannot forge, so it decides whether
// the headers are worth anything at all.
func (t *IPThrottler) getRealIP(r *http.Request) string {
	// Headers from an untrusted peer are attacker-controlled; Resolve
	// ignores them then, which keeps the throttle, the penalties and the
	// blacklist meaningful.
	// From the right, past the trusted proxies: the leftmost entries of
	// X-Forwarded-For are what the client wrote, and taking them let one
	// client get a fresh bucket per request, or penalise someone else's
	// address (#345).
	return clientip.Resolve(r, t.isTrustedProxy, t.config.TrustedProxyHeaders...)
}

// getIPStats gets or creates IP statistics.
//
// ipStats holds at most maxIPs addresses. A new address when it is full
// takes the place of a random one that is under no penalty: that address
// starts over with a full bucket, which an attacker gets anyway by switching
// to a new address. One under a penalty or blacklisted is never let go, or a
// flood of new addresses would lift it. When evictTries entries are all
// under one, the new address shares a single bucket with every other such
// address, so together they get one address's rate.
func (t *IPThrottler) getIPStats(ip string) *ipStatistics {
	t.mu.RLock()
	stats, exists := t.ipStats[ip]
	t.mu.RUnlock()
	if exists {
		return stats
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if stats, exists = t.ipStats[ip]; exists {
		return stats
	}
	if len(t.ipStats) >= t.maxIPs && !t.evictOne() {
		return t.overflow
	}
	stats = &ipStatistics{
		tokens:     float64(t.config.BurstSize),
		lastUpdate: time.Now(),
	}
	t.ipStats[ip] = stats
	return stats
}

// evictOne removes a random entry that is under no penalty, and reports
// whether it found one. Caller must hold t.mu for writing.
//
// It passes over an entry whose lock is held rather than wait for it with
// t.mu held for writing, which would stall every request: an entry in use is
// not the one to let go anyway.
func (t *IPThrottler) evictOne() bool {
	now := time.Now()
	tries := 0
	for ip, stats := range t.ipStats { // range starts at a random entry
		if !stats.mu.TryLock() {
			if tries++; tries >= evictTries {
				break
			}
			continue
		}
		blocked := stats.isBlocked(now)
		stats.mu.Unlock()
		if !blocked {
			delete(t.ipStats, ip)
			return true
		}
		if tries++; tries >= evictTries {
			break
		}
	}
	return false
}

// getSubnet calculates subnet for an IP address
func (t *IPThrottler) getSubnet(ip string, mask int) string {
	parsedIP := net.ParseIP(ip)
	if parsedIP == nil {
		return ""
	}

	// Create subnet mask
	var ipNet *net.IPNet
	if parsedIP.To4() != nil {
		// IPv4
		_, ipNet, _ = net.ParseCIDR(fmt.Sprintf("%s/%d", ip, mask))
	} else {
		// IPv6 - use /64 by default
		_, ipNet, _ = net.ParseCIDR(fmt.Sprintf("%s/64", ip))
	}

	if ipNet != nil {
		return ipNet.String()
	}

	return ""
}

// isWhitelisted checks if IP is whitelisted
func (t *IPThrottler) isWhitelisted(ip string) bool {
	for _, whiteIP := range t.config.WhitelistedIPs {
		if ip == whiteIP || t.isInCIDR(ip, whiteIP) {
			return true
		}
	}
	return false
}

// isBlacklisted checks if IP is blacklisted
func (t *IPThrottler) isBlacklisted(ip string) bool {
	for _, blackIP := range t.config.BlacklistedIPs {
		if ip == blackIP || t.isInCIDR(ip, blackIP) {
			return true
		}
	}
	return false
}

// isTrustedProxy checks if IP is a trusted proxy
func (t *IPThrottler) isTrustedProxy(ip string) bool {
	for _, proxyIP := range t.config.TrustedProxies {
		if ip == proxyIP || t.isInCIDR(ip, proxyIP) {
			return true
		}
	}
	return false
}

// isInCIDR checks if IP is in CIDR range
func (t *IPThrottler) isInCIDR(ip, cidr string) bool {
	if !strings.Contains(cidr, "/") {
		return false
	}

	_, network, err := net.ParseCIDR(cidr)
	if err != nil {
		return false
	}

	parsedIP := net.ParseIP(ip)
	return parsedIP != nil && network.Contains(parsedIP)
}

// cleanup removes old statistics entries
// Stop ends the cleanup goroutine. Safe to call more than once.
func (t *IPThrottler) Stop() {
	t.stopOnce.Do(func() {
		close(t.stop)
	})
}

func (t *IPThrottler) cleanup() {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-t.stop:
			return
		case <-ticker.C:
		}

		t.sweep(time.Now())
	}
}

// sweep forgets addresses and subnets that have been quiet for 30 minutes.
func (t *IPThrottler) sweep(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()

	// An entry whose lock is held is in use, so not stale; see evictOne.
	for ip, stats := range t.ipStats {
		if !stats.mu.TryLock() {
			continue
		}
		if now.Sub(stats.lastUpdate) > 30*time.Minute && !stats.isBlocked(now) {
			delete(t.ipStats, ip)
		}
		stats.mu.Unlock()
	}

	// Clean up subnet stats
	for subnet, stats := range t.subnetStats {
		if !stats.mu.TryLock() {
			continue
		}
		if now.Sub(stats.lastUpdate) > 30*time.Minute {
			delete(t.subnetStats, subnet)
		}
		stats.mu.Unlock()
	}
}

// GetStats returns current throttling statistics
func (t *IPThrottler) GetStats() map[string]interface{} {
	t.mu.RLock()
	defer t.mu.RUnlock()

	stats := map[string]interface{}{
		"total_ips":     len(t.ipStats),
		"total_subnets": len(t.subnetStats),
	}

	// Count penalized IPs
	penalizedIPs := 0
	blacklistedIPs := 0

	for _, ipStat := range t.ipStats {
		ipStat.mu.Lock()
		if time.Now().Before(ipStat.penaltyUntil) {
			penalizedIPs++
		}
		if ipStat.isBlacklistedNow(time.Now()) {
			blacklistedIPs++
		}
		ipStat.mu.Unlock()
	}

	stats["penalized_ips"] = penalizedIPs
	stats["blacklisted_ips"] = blacklistedIPs

	return stats
}

// IPThrottleMiddleware creates IP-based throttling middleware
func IPThrottleMiddleware(config ThrottleConfig) func(next http.Handler) http.Handler {
	throttler := NewIPThrottler(config)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			allowed, reason, err := throttler.allow(r)

			// The shared backend failed: refusing is not the client's
			// fault, so it is not a 429 (#400).
			if err != nil && !allowed {
				w.Header().Set("Retry-After", "1")
				http.Error(w, "Request throttled: "+reason, http.StatusServiceUnavailable)
				return
			}
			if !allowed {
				// Set rate limit headers
				w.Header().Set("X-RateLimit-Limit", fmt.Sprintf("%d", config.RequestsPerMinute))
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", time.Now().Add(time.Minute).Unix()))
				w.Header().Set("Retry-After", "60")

				http.Error(w, fmt.Sprintf("Request throttled: %s", reason), http.StatusTooManyRequests)
				return
			}

			// Wrap response writer to capture status code for failure recording
			ww := &responseWriter{ResponseWriter: w, status: 200}
			next.ServeHTTP(ww, r)

			// Record failures for learning
			throttler.RecordFailure(r, ww.status)
		})
	}
}

// responseWriter wraps http.ResponseWriter to capture status code
type responseWriter struct {
	http.ResponseWriter
	status int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.status = code
	rw.ResponseWriter.WriteHeader(code)
}

// GetTopThrottledIPs returns most throttled IPs for monitoring
func (t *IPThrottler) GetTopThrottledIPs(limit int) []map[string]interface{} {
	t.mu.RLock()
	defer t.mu.RUnlock()

	type ipInfo struct {
		IP             string
		TotalRequests  int64
		FailedRequests int64
		FailureRate    float64
		Blacklisted    bool
	}

	var ips []ipInfo

	for ip, stats := range t.ipStats {
		stats.mu.Lock()
		failureRate := float64(0)
		if stats.totalRequests > 0 {
			failureRate = float64(stats.failedRequests) / float64(stats.totalRequests)
		}

		ips = append(ips, ipInfo{
			IP:             ip,
			TotalRequests:  stats.totalRequests,
			FailedRequests: stats.failedRequests,
			FailureRate:    failureRate,
			Blacklisted:    stats.isBlacklistedNow(time.Now()),
		})
		stats.mu.Unlock()
	}

	// Sort by failure rate descending
	sort.Slice(ips, func(i, j int) bool {
		return ips[i].FailureRate > ips[j].FailureRate
	})

	// Convert to map slice and limit results
	result := make([]map[string]interface{}, 0, limit)
	for i, ip := range ips {
		if i >= limit {
			break
		}
		result = append(result, map[string]interface{}{
			"ip":              ip.IP,
			"total_requests":  ip.TotalRequests,
			"failed_requests": ip.FailedRequests,
			"failure_rate":    ip.FailureRate,
			"blacklisted":     ip.Blacklisted,
		})
	}

	return result
}
