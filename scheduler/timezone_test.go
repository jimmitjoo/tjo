package scheduler

import (
	"context"
	"strings"
	"testing"
)

// Schedules run in UTC, but robfig's parser takes a CRON_TZ= or TZ= prefix.
// In a zone with summer time, "CRON_TZ=Europe/Stockholm 30 2 * * *" fired at
// both 00:30Z and 01:30Z on the night the clocks went back, and OnOneInstance
// could not stop it, because the two ticks are different seconds (#362).
func TestAScheduleInAnotherZoneIsRefused(t *testing.T) {
	noop := func(context.Context) error { return nil }
	for _, expr := range []string{
		"CRON_TZ=Europe/Stockholm 30 2 * * *",
		"TZ=America/New_York 0 9 * * 1-5",
		"CRON_TZ=Europe/Stockholm @daily",
	} {
		err := New().Add("report", expr, noop)
		if err == nil {
			t.Errorf("Add(%q) was accepted; it runs twice when the clocks go back", expr)
			continue
		}
		if !strings.Contains(err.Error(), "UTC") {
			t.Errorf("Add(%q) = %v; the error should say schedules run in UTC", expr, err)
		}
	}

	// UTC is the zone a schedule runs in anyway, so naming it is harmless.
	for _, expr := range []string{"CRON_TZ=UTC 30 2 * * *", "30 2 * * *", "@daily", "@every 5m"} {
		if err := New().Add("report", expr, noop); err != nil {
			t.Errorf("Add(%q) = %v, want it accepted", expr, err)
		}
	}
}
