package tjotest

import (
	"sync"
	"time"
)

// fakeClock is the application's Clock in a test: the real time plus an
// offset, or a frozen instant.
type fakeClock struct {
	mu     sync.Mutex
	offset time.Duration
	frozen *time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.frozen != nil {
		return *c.frozen
	}
	return time.Now().Add(c.offset)
}

// Now is the application's time.
func (a *App) Now() time.Time { return a.clock.now() }

// Travel moves the application's time forward by d (backward for a negative
// d): what the router, the SQL cache and the job queue see, not the machine.
// A reset token valid for an hour is expired after Travel(2 * time.Hour).
func (a *App) Travel(d time.Duration) {
	a.clock.mu.Lock()
	defer a.clock.mu.Unlock()
	if a.clock.frozen != nil {
		t := a.clock.frozen.Add(d)
		a.clock.frozen = &t
		return
	}
	a.clock.offset += d
}

// Freeze stops the application's time at t until the next Freeze or Travel.
func (a *App) Freeze(t time.Time) {
	a.clock.mu.Lock()
	defer a.clock.mu.Unlock()
	a.clock.frozen = &t
}
