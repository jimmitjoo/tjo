package jobs

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"
)

// calculateBackoffDelay passed delay/10 to Int63n, which panics on anything
// <= 0: a float overflow at the 31st attempt, a RetryConfig without MaxDelay,
// BaseDelay 0, or "retry_delay": "0s". The panic came after the handler, past
// its recover, and took the process down (#350).
func TestAFailureNeverPanicsOnItsBackoff(t *testing.T) {
	for _, c := range []struct {
		name     string
		cfg      RetryConfig
		attempts int
		payload  map[string]any
	}{
		{"default config, attempt 31", DefaultRetryConfig(), 31, nil},
		{"no MaxDelay and no BaseDelay", RetryConfig{MaxAttempts: 5}, 0, nil},
		{"BaseDelay without MaxDelay", RetryConfig{BaseDelay: 2 * time.Second, MaxAttempts: 5}, 0, nil},
		{"retry_delay 0s", DefaultRetryConfig(), 0, map[string]any{"retry_delay": "0s"}},
		{"retry_delay negative", DefaultRetryConfig(), 0, map[string]any{"retry_delay": "-5s"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := NewJobProcessor(c.cfg)
			p.RegisterHandlerFunc("boom", func(context.Context, *Job) error { return errors.New("downstream 503") })
			job := NewJob("boom", "default", c.payload).WithMaxAttempts(100)
			job.Attempts = c.attempts

			var panicked any
			before := time.Now()
			func() {
				defer func() { panicked = recover() }()
				_ = p.ProcessJob(context.Background(), job)
			}()
			if panicked != nil {
				t.Fatalf("ProcessJob panicked on an ordinary handler error: %v", fmt.Sprint(panicked))
			}
			if job.ScheduledAt == nil || job.ScheduledAt.Before(before) {
				t.Fatalf("retry scheduled at %v, want no earlier than now", job.ScheduledAt)
			}
		})
	}
}

func TestBackoffDoublesAndStopsAtTheCap(t *testing.T) {
	for _, c := range []struct {
		attempt       int
		base, max     time.Duration
		least, most   time.Duration
	}{
		{1, time.Second, time.Hour, time.Second, time.Second * 11 / 10},
		{3, time.Second, time.Hour, 4 * time.Second, 4 * time.Second * 11 / 10},
		{31, 5 * time.Second, time.Hour, time.Hour, time.Hour * 11 / 10},
		{10000, 5 * time.Second, time.Hour, time.Hour, time.Hour * 11 / 10},
		// No cap configured: the default cap, not zero.
		{40, time.Second, 0, DefaultRetryConfig().MaxDelay, DefaultRetryConfig().MaxDelay * 11 / 10},
		// A cap so large that the jitter would overflow it.
		{70, time.Second, math.MaxInt64, math.MaxInt64 * 9 / 10, math.MaxInt64},
		{5, 0, time.Hour, 0, 0},
		{5, -time.Second, time.Hour, 0, 0},
	} {
		got := calculateBackoffDelay(c.attempt, c.base, c.max)
		if got < c.least || got > c.most {
			t.Errorf("attempt %d, base %v, max %v: %v, want between %v and %v", c.attempt, c.base, c.max, got, c.least, c.most)
		}
	}
}
