package main

import (
	"testing"
	"time"
)

// goTestTimeout is the -timeout flag for a go test that this test runs: what
// is left of its own deadline, less a margin, so the outer -timeout is the
// one limit and the inner run fails first, with its own stack dump, while
// the outer test can still report it (#609). Without it the inner run had
// go test's default of 10 minutes, whatever the outer limit was.
func goTestTimeout(t *testing.T) string {
	deadline, ok := t.Deadline()
	return innerTimeout(deadline, ok, time.Now())
}

// innerTimeout is goTestTimeout's flag at now. The margin is a tenth of what
// is left, at most 30 seconds, and the flag at least a second. Without a
// deadline (-timeout 0) the inner run has none either.
func innerTimeout(deadline time.Time, ok bool, now time.Time) string {
	if !ok {
		return "-timeout=0s"
	}
	left := deadline.Sub(now)
	left -= min(left/10, 30*time.Second)
	return "-timeout=" + max(left.Truncate(time.Second), time.Second).String()
}

func TestTheInnerGoTestStopsBeforeTheOuterOne(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		left     time.Duration
		deadline bool
		want     string
	}{
		{"no outer deadline", 0, false, "-timeout=0s"},
		{"twenty minutes left", 20 * time.Minute, true, "-timeout=19m30s"},
		{"ten minutes left", 10 * time.Minute, true, "-timeout=9m30s"},
		{"a minute left", time.Minute, true, "-timeout=54s"},
		{"almost nothing left", 100 * time.Millisecond, true, "-timeout=1s"},
		{"past the deadline", -time.Second, true, "-timeout=1s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := innerTimeout(now.Add(tc.left), tc.deadline, now); got != tc.want {
				t.Errorf("innerTimeout = %s, want %s", got, tc.want)
			}
		})
	}
}
