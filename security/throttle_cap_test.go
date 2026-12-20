package security

import (
	"fmt"
	"net/http/httptest"
	"runtime"
	"sync"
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

// Allow held an address's lock while allowSubnet took the throttler's lock
// for a new subnet. GetStats and GetTopThrottledIPs hold the throttler's lock
// while they take each address's, so the two waited on each other, and every
// request after them waited too. Nothing takes the throttler's lock while
// holding an address's now, so one order is all there is.
func TestStatsAndNewSubnetsDoNotDeadlock(t *testing.T) {
	th := NewIPThrottler(DefaultThrottleConfig())
	defer th.Stop()
	th.config.RequestsPerMinute = 1 << 20
	th.config.BurstSize = 1 << 20

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var readers sync.WaitGroup
		for g := 0; g < 4; g++ {
			readers.Add(1)
			go func() {
				defer readers.Done()
				for {
					select {
					case <-stop:
						return
					default:
						th.GetStats()
						th.GetTopThrottledIPs(5)
						// A reader that never yields keeps the throttler's
						// lock busy, and on one or two CPUs every new address
						// then waits a scheduler slice for it: slow, not
						// deadlocked, and slower than the deadline in CI.
						runtime.Gosched()
					}
				}
			}()
		}
		var writers sync.WaitGroup
		for g := 0; g < 8; g++ {
			writers.Add(1)
			go func(g int) {
				defer writers.Done()
				for i := 0; i < 100; i++ {
					// The same address twice in a row, then a new subnet:
					// the address exists, so readers can wait on its lock,
					// while its request takes the throttler's for the subnet.
					r := httptest.NewRequest("GET", "/", nil)
					r.RemoteAddr = fmt.Sprintf("10.%d.%d.1:1234", g, i)
					th.Allow(r)
					th.Allow(r)
				}
			}(g)
		}
		writers.Wait()
		close(stop)
		readers.Wait()
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Allow and GetStats are still running after 10s: deadlocked")
	}
}

// The sweep forgot an address that had been quiet for 30 minutes unless it
// was blacklisted, but a penalty lasts up to MaxPenaltyMinutes (60): an
// address penalized for an hour was allowed again after 30 quiet minutes.
func TestTheSweepKeepsAnAddressUnderPenalty(t *testing.T) {
	th := NewIPThrottler(DefaultThrottleConfig())
	defer th.Stop()
	now := time.Now()

	penalized := th.getIPStats("203.0.113.8")
	penalized.lastUpdate = now.Add(-31 * time.Minute)
	penalized.penaltyUntil = now.Add(29 * time.Minute)
	quiet := th.getIPStats("203.0.113.9")
	quiet.lastUpdate = now.Add(-31 * time.Minute)

	th.sweep(now)

	th.mu.RLock()
	_, keptPenalized := th.ipStats["203.0.113.8"]
	_, keptQuiet := th.ipStats["203.0.113.9"]
	th.mu.RUnlock()
	if !keptPenalized {
		t.Error("the sweep forgot an address with 29 minutes of penalty left")
	}
	if keptQuiet {
		t.Error("the sweep kept a quiet address under no penalty")
	}
}

// When every tracked address is blocked, new addresses share one bucket. A
// penalty on that bucket, earned by one of them, blocked all of them, so one
// failing client locked every new visitor out for half an hour. The shared
// bucket is rate limited, never penalized.
func TestOneClientsFailuresDoNotBlockTheSharedBucket(t *testing.T) {
	th := NewIPThrottler(DefaultThrottleConfig())
	defer th.Stop()
	th.maxIPs = 2
	for _, ip := range []string{"203.0.113.1", "203.0.113.2"} {
		th.getIPStats(ip).blacklistedUntil = time.Now().Add(time.Hour)
	}

	attacker := httptest.NewRequest("GET", "/", nil)
	attacker.RemoteAddr = "198.51.100.1:1234"
	for i := 0; i < 40; i++ {
		th.RecordFailure(attacker, 401)
	}

	visitor := httptest.NewRequest("GET", "/", nil)
	visitor.RemoteAddr = "198.51.100.2:1234"
	if ok, why := th.Allow(visitor); !ok {
		t.Errorf("a new visitor in the shared bucket was refused after another client's failures (%s)", why)
	}
}
