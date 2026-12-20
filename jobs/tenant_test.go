package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/tenant"
)

func popOne(t *testing.T, q *SQLQueue) *Job {
	t.Helper()
	j, err := q.TryPop(context.Background(), "w")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Complete(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	return j
}

// A job's tenant is stored with it on every database and with every
// combination of the optional columns, and comes back with the claim (#171).
func TestJobsCarryTheirTenantThroughTheDatabase(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		long := strings.Repeat("t", tenant.MaxIDLength)
		for _, c := range []struct {
			name, tenant, unique string
		}{
			{"plain", "", ""},
			{"tenant", "org_1", ""},
			{"unique", "", "u1"},
			{"tenant and unique", "org_2", "u2"},
			{"case and accents", "Org_Café", ""},
			{"longest", long, "u3"},
		} {
			j := NewJob("t", "default", nil)
			if c.tenant != "" {
				j.WithTenant(c.tenant)
			}
			if c.unique != "" {
				j.WithUniqueKey(c.unique)
			}
			if err := q.Push(j); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			peeked, err := q.Peek()
			if err != nil {
				t.Fatal(err)
			}
			if peeked.Tenant != c.tenant {
				t.Errorf("%s: Peek tenant %q", c.name, peeked.Tenant)
			}
			if got := popOne(t, q); got.Tenant != c.tenant {
				t.Errorf("%s: claimed tenant %q", c.name, got.Tenant)
			}
		}
	})
}

// A transactional enqueue takes the context's tenant, refuses another one,
// and every push refuses an ID that is not valid.
func TestEnqueueTakesTheContextsTenant(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		org1 := tenant.With(context.Background(), "org_1")
		push := func(ctx context.Context, j *Job) error {
			tx, err := q.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := q.PushTx(ctx, tx, j); err != nil {
				return err
			}
			return tx.Commit()
		}
		j := NewJob("t", "default", nil)
		if err := push(org1, j); err != nil || j.Tenant != "org_1" {
			t.Fatalf("stamped %q, %v", j.Tenant, err)
		}
		if got := popOne(t, q); got.Tenant != "org_1" {
			t.Errorf("claimed %q", got.Tenant)
		}
		if err := push(org1, NewJob("t", "default", nil).WithTenant("org_1")); err != nil {
			t.Errorf("own tenant: %v", err)
		}
		popOne(t, q)
		if err := push(org1, NewJob("t", "default", nil).WithTenant("org_2")); !errors.Is(err, ErrTenantMismatch) {
			t.Errorf("another tenant: %v", err)
		}
		all := NewJob("t", "default", nil)
		if err := push(tenant.All(context.Background(), "report"), all); err != nil || all.Tenant != "" {
			t.Errorf("across tenants: %q, %v", all.Tenant, err)
		}
		popOne(t, q)
		for _, id := range []string{"a/b", "..", strings.Repeat("x", tenant.MaxIDLength+1), "a\nb"} {
			if err := q.Push(NewJob("t", "default", nil).WithTenant(id)); !errors.Is(err, ErrInvalidTenant) {
				t.Errorf("SQL Push %q: %v", id, err)
			}
			if err := push(context.Background(), NewJob("t", "default", nil).WithTenant(id)); !errors.Is(err, ErrInvalidTenant) {
				t.Errorf("SQL PushTx %q: %v", id, err)
			}
		}
		if n := q.Size(); n != 0 {
			t.Errorf("left %d jobs", n)
		}
	})
}

func TestMemoryQueuesRefuseAnInvalidTenant(t *testing.T) {
	for _, q := range []Queue{NewMemoryQueue("m"), NewDelayedQueue("d")} {
		if err := q.Push(NewJob("t", "default", nil).WithTenant("a/b")); !errors.Is(err, ErrInvalidTenant) {
			t.Errorf("%T: %v", q, err)
		}
		if err := q.Push(NewJob("t", "default", nil).WithTenant("org_1")); err != nil {
			t.Errorf("%T: %v", q, err)
		}
	}
}

// The handler runs under the job's tenant, and only it: whatever the
// worker's own context says, a job without one runs with none.
func TestTheHandlerRunsUnderTheJobsTenant(t *testing.T) {
	proc := NewJobProcessor(DefaultRetryConfig())
	type seen struct {
		id  string
		all bool
	}
	var got []seen
	proc.RegisterHandlerFunc("t", func(ctx context.Context, _ *Job) error {
		id, all, _ := tenant.Scope(ctx)
		got = append(got, seen{id, all})
		return nil
	})
	upstream := tenant.All(context.Background(), "worker")
	for _, j := range []*Job{NewJob("t", "default", nil).WithTenant("org_1"), NewJob("t", "default", nil)} {
		if err := proc.ProcessJob(upstream, j); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 2 || got[0] != (seen{"org_1", false}) || got[1] != (seen{}) {
		t.Errorf("handlers saw %+v", got)
	}
}

// A batch takes its tenant from Dispatch's and DispatchTx's context: its
// jobs, its durable callback jobs, and the context of its in-process
// callbacks.
func TestABatchKeepsItsTenant(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		bg := context.Background()
		batches := NewBatches(q.db, q.dialect, q)
		if err := batches.Migrate(bg); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = q.db.Exec("DELETE FROM tjo_job_batches") })

		var mu sync.Mutex
		seen := map[string]string{}
		note := func(what string, ctx context.Context) {
			id, _ := tenant.From(ctx)
			mu.Lock()
			seen[what] = id
			mu.Unlock()
		}
		proc := NewJobProcessor(DefaultRetryConfig())
		for _, typ := range []string{"work", "then.job", "finally.job", "tx.work", "tx.then.job"} {
			proc.RegisterHandlerFunc(typ, func(ctx context.Context, j *Job) error {
				note(j.Type, ctx)
				return nil
			})
		}
		w := NewWorker("tenant-batch", q, proc)
		w.Start()
		defer func() {
			w.Stop()
			stop, cancel := context.WithTimeout(bg, 5*time.Second)
			defer cancel()
			_ = w.Wait(stop)
		}()

		org1 := tenant.With(bg, "org_1")
		if _, err := batches.New("b").
			Add(NewJob("work", "default", nil)).
			Then(func(ctx context.Context, _ *Batch) error { note("then", ctx); return nil }).
			Finally(func(ctx context.Context, _ *Batch) error { note("finally", ctx); return nil }).
			ThenJob(NewJob("then.job", "default", nil)).
			FinallyJob(NewJob("finally.job", "default", nil)).
			Dispatch(org1); err != nil {
			t.Fatal(err)
		}
		org2 := tenant.With(bg, "org_2")
		tx, err := q.db.BeginTx(bg, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := batches.New("tx").Add(NewJob("tx.work", "default", nil)).ThenJob(NewJob("tx.then.job", "default", nil)).DispatchTx(org2, tx); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if _, err := batches.New("x").Add(NewJob("work", "default", nil).WithTenant("org_2")).Dispatch(org1); !errors.Is(err, ErrTenantMismatch) {
			t.Errorf("a job of another tenant: %v", err)
		}
		if _, err := batches.New("x").Add(NewJob("work", "default", nil)).ThenJob(NewJob("then.job", "default", nil).WithTenant("org_2")).Dispatch(org1); !errors.Is(err, ErrTenantMismatch) {
			t.Errorf("a callback job of another tenant: %v", err)
		}

		want := map[string]string{"work": "org_1", "then": "org_1", "finally": "org_1", "then.job": "org_1", "finally.job": "org_1", "tx.work": "org_2", "tx.then.job": "org_2"}
		waitFor(t, "every job and callback", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(seen) == len(want)
		})
		mu.Lock()
		defer mu.Unlock()
		if fmt.Sprint(seen) != fmt.Sprint(want) {
			t.Errorf("saw %v, want %v", seen, want)
		}
	})
}
