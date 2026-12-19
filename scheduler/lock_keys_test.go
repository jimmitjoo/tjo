package scheduler

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/cache"
)

// Two tasks are two tasks when their names differ only in case. With an
// SQLCache on MySQL or MariaDB they shared one slot lock, whose key column
// ignored case, and only the first one ran each tick (#354).
func TestOnOneInstanceTaskNamesDifferingInCaseEachRun(t *testing.T) {
	eachSharedCache(t, func(t *testing.T, shared cache.Cache) {
		s := New(WithCache(shared))
		var upper, lower atomic.Int32
		if err := s.Add("Report", "@every 1m", func(context.Context) error { upper.Add(1); return nil }, OnOneInstance()); err != nil {
			t.Fatal(err)
		}
		if err := s.Add("report", "@every 1m", func(context.Context) error { lower.Add(1); return nil }, OnOneInstance()); err != nil {
			t.Fatal(err)
		}
		slot := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)
		s.execute(context.Background(), s.entries["Report"], slot)
		s.execute(context.Background(), s.entries["report"], slot)
		if upper.Load() != 1 || lower.Load() != 1 {
			t.Fatalf("runs for one tick: Report=%d report=%d, want 1 and 1", upper.Load(), lower.Load())
		}
	})
}

// A long task name makes the slot key longer than MySQL's key column, the
// tick's Unix second last. Truncated, every tick was one lock row and the
// tick after a run was skipped for the slot TTL; refused, no tick ran (#354).
func TestOnOneInstanceLongTaskNameRunsEveryTick(t *testing.T) {
	eachSharedCache(t, func(t *testing.T, shared cache.Cache) {
		s := New(WithCache(shared))
		var runs atomic.Int32
		name := "nightly-export-" + strings.Repeat("x", 170)
		if err := s.Add(name, "@every 1m", func(context.Context) error { runs.Add(1); return nil }, OnOneInstance()); err != nil {
			t.Fatal(err)
		}
		tick := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)
		s.execute(context.Background(), s.entries[name], tick)
		s.execute(context.Background(), s.entries[name], tick.Add(time.Minute))
		if runs.Load() != 2 {
			t.Fatalf("two consecutive ticks ran the task %d time(s), want 2", runs.Load())
		}
	})
}
