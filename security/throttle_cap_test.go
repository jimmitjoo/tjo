package security

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

// maxTrackedIPs was declared, with a comment saying it caps ipStats, and
// nothing read it: one entry per client address, kept for 30 minutes, so a
// flood from many addresses grew the map until the process ran out of memory
// (#333, staticcheck U1000).
func TestTheThrottlerTracksAtMostItsCap(t *testing.T) {
	th := NewIPThrottler(DefaultThrottleConfig())
	defer th.Stop()
	th.maxIPs = 10

	blocked := "203.0.113.7"
	th.getIPStats(blocked).blacklistedUntil = time.Now().Add(time.Hour)

	for i := 0; i < 1000; i++ {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = fmt.Sprintf("198.51.%d.%d:1234", i/250, i%250)
		th.Allow(r)
	}

	th.mu.RLock()
	n := len(th.ipStats)
	th.mu.RUnlock()
	if n > 10 {
		t.Errorf("ipStats holds %d addresses, want at most 10", n)
	}

	// An address under a penalty is never the one let go, or a flood of new
	// addresses would lift it.
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = blocked + ":1234"
	if ok, why := th.Allow(r); ok {
		t.Errorf("the blacklisted address was allowed after the flood (%s)", why)
	}
}

// When every tracked address is under a penalty, a new address shares one
// bucket rather than growing the map or going untracked.
func TestNewAddressesShareABucketWhenEveryTrackedOneIsBlocked(t *testing.T) {
	cfg := DefaultThrottleConfig()
	th := NewIPThrottler(cfg)
	defer th.Stop()
	th.maxIPs = 4
	for i := 0; i < 4; i++ {
		th.getIPStats(fmt.Sprintf("203.0.113.%d", i)).blacklistedUntil = time.Now().Add(time.Hour)
	}

	allowed := 0
	for i := 0; i < 10*cfg.BurstSize; i++ {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = fmt.Sprintf("198.51.100.%d:1234", i%250)
		if ok, _ := th.Allow(r); ok {
			allowed++
		}
	}
	th.mu.RLock()
	n := len(th.ipStats)
	th.mu.RUnlock()
	if n > 4 {
		t.Errorf("ipStats holds %d addresses, want at most 4", n)
	}
	if allowed > cfg.BurstSize+1 {
		t.Errorf("%d requests from untracked addresses were allowed, want at most one burst (%d)", allowed, cfg.BurstSize)
	}
}

// Allow holds an address's lock while allowSubnet takes the throttler's, and
// a sweep that takes them the other way round, holding the throttler's and
// waiting for an address's, deadlocked both. A sweep now passes over an
// address that is in use.
func TestEvictingDoesNotWaitForAnAddressInUse(t *testing.T) {
	th := NewIPThrottler(DefaultThrottleConfig())
	defer th.Stop()
	th.maxIPs = 1
	busy := th.getIPStats("203.0.113.1")
	busy.mu.Lock() // as Allow holds it
	defer busy.mu.Unlock()

	done := make(chan *ipStatistics, 1)
	go func() { done <- th.getIPStats("198.51.100.1") }()
	select {
	case got := <-done:
		if got != th.overflow {
			t.Errorf("the address in use was let go")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("getIPStats waited for an address that Allow holds: with subnet limiting this is a deadlock")
	}
}
