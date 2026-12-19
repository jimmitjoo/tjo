package jobs

import (
	"context"
	"testing"
	"time"
)

// A webhook that arrives while the workflow is still running, after
// WaitForEvent has looked and before the worker parks, used to be lost:
// Notify's wake matched no row (it was 'running'), and Park then scheduled
// the job WaitPoll (24 h by default) away with the event already stored
// (#349).
func TestANotifyBetweenTheCheckAndTheParkWakesTheWorkflow(t *testing.T) {
	eachQueue(t, func(t *testing.T, q *SQLQueue, ws *Workflows) {
		ctx := context.Background()
		if err := q.Push(NewJob("wf", "default", nil)); err != nil {
			t.Fatal(err)
		}
		job, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}

		_, werr := WaitForEvent[string](ctx, ws.For(job), "paid")
		parked, ok := IsParked(werr)
		if !ok {
			t.Fatalf("WaitForEvent = %v, want Parked", werr)
		}
		if err := ws.Notify(ctx, job.ID, "paid", "yes"); err != nil {
			t.Fatal(err)
		}
		if err := q.Park(ctx, job, parked.Until); err != nil {
			t.Fatal(err)
		}

		again, err := q.TryPop(ctx, "w2")
		if err != nil {
			_, _, at := jobRow(t, q, job.ID)
			t.Fatalf("the event is stored but the workflow is not runnable: %v; scheduled %s from now",
				err, time.Until(at.Time).Round(time.Minute))
		}
		got, err := WaitForEvent[string](ctx, ws.For(again), "paid")
		if err != nil || got != "yes" {
			t.Fatalf("the woken run read %q, %v", got, err)
		}
	})
}

// The wake belongs to the run it arrived in. A later wait in the same
// workflow, for an event that has not come, still parks for WaitPoll.
func TestAnEarlierWakeDoesNotCutALaterWaitShort(t *testing.T) {
	eachQueue(t, func(t *testing.T, q *SQLQueue, ws *Workflows) {
		ctx := context.Background()
		if err := q.Push(NewJob("wf", "default", nil)); err != nil {
			t.Fatal(err)
		}
		job, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}
		_, werr := WaitForEvent[string](ctx, ws.For(job), "paid")
		parked, _ := IsParked(werr)
		if err := ws.Notify(ctx, job.ID, "paid", "yes"); err != nil {
			t.Fatal(err)
		}
		if err := q.Park(ctx, job, parked.Until); err != nil {
			t.Fatal(err)
		}

		// The woken run reads "paid" and goes on to wait for "shipped".
		again, err := q.TryPop(ctx, "w2")
		if err != nil {
			t.Fatal(err)
		}
		_, werr = WaitForEvent[string](ctx, ws.For(again), "shipped")
		parked, ok := IsParked(werr)
		if !ok {
			t.Fatalf("WaitForEvent(shipped) = %v, want Parked", werr)
		}
		if err := q.Park(ctx, again, parked.Until); err != nil {
			t.Fatal(err)
		}
		if _, err := q.TryPop(ctx, "w3"); err == nil {
			t.Fatal("the second wait was woken by the first event's wake")
		}
	})
}
