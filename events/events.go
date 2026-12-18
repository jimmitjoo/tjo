// Package events lets one part of an application say that something happened
// and others react, without the first calling each of them:
//
//	d := events.New(app.Background.Jobs)
//
//	events.Listen(d, func(ctx context.Context, e OrderPaid) error {
//	    return stock.Reserve(ctx, e.OrderID)          // now, in the request
//	})
//	events.ListenQueued(d, "send-receipt", func(ctx context.Context, e OrderPaid) error {
//	    return mailer.Receipt(ctx, e.OrderID)         // later, as a job
//	})
//
//	events.Dispatch(ctx, d, OrderPaid{OrderID: id})
//	events.DispatchTx(ctx, tx, d, OrderPaid{OrderID: id}) // queued ones only if tx commits
//
// An event is any Go type; listeners are matched by it. The dispatcher is an
// explicit value the application creates, not a global.
package events

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"

	"github.com/jimmitjoo/tjo/jobs"
)

// Dispatcher holds the listeners of each event type.
type Dispatcher struct {
	jobs *jobs.JobManager

	mu      sync.RWMutex
	sync    map[reflect.Type][]func(context.Context, any) error
	queued  map[reflect.Type][]string // job types
	names   map[string]bool           // queued listener names taken
	observe []func(e any)
}

// Observe calls fn with every event dispatched, before its listeners. It is
// how tjotest records what was dispatched.
func (d *Dispatcher) Observe(fn func(e any)) {
	d.mu.Lock()
	d.observe = append(d.observe, fn)
	d.mu.Unlock()
}

// New returns a Dispatcher. jm runs queued listeners; it may be nil when there
// are none.
func New(jm *jobs.JobManager) *Dispatcher {
	return &Dispatcher{
		jobs:   jm,
		sync:   map[reflect.Type][]func(context.Context, any) error{},
		queued: map[reflect.Type][]string{},
		names:  map[string]bool{},
	}
}

// Listen runs fn, in the dispatching goroutine, for every E dispatched.
func Listen[E any](d *Dispatcher, fn func(ctx context.Context, e E) error) {
	if fn == nil {
		panic("events: Listen with a nil listener")
	}
	t := reflect.TypeFor[E]()
	d.mu.Lock()
	d.sync[t] = append(d.sync[t], func(ctx context.Context, e any) error { return fn(ctx, e.(E)) })
	d.mu.Unlock()
}

// ListenQueued runs fn as a job for every E dispatched, retried by the job
// queue when it fails. E is JSON-encoded into the job, so its fields must be
// exported. name identifies the listener across deploys: change it and jobs
// already queued under the old name have no handler.
func ListenQueued[E any](d *Dispatcher, name string, fn func(ctx context.Context, e E) error) {
	if d.jobs == nil {
		panic("events: ListenQueued needs a dispatcher made with a job manager")
	}
	if fn == nil {
		panic("events: ListenQueued with a nil listener")
	}
	// The name is the job type: a second listener under it would replace the
	// first one's handler and be enqueued twice.
	d.mu.Lock()
	taken := name == "" || d.names[name]
	if !taken {
		d.names[name] = true
	}
	d.mu.Unlock()
	if taken {
		panic(fmt.Sprintf("events: ListenQueued needs a unique, non-empty name, got %q", name))
	}
	jobType := "events." + name
	d.jobs.RegisterHandlerFunc(jobType, func(ctx context.Context, job *jobs.Job) error {
		raw, _ := job.Payload["event"].(string)
		var e E
		if err := json.Unmarshal([]byte(raw), &e); err != nil {
			return fmt.Errorf("events: %s: decoding %T: %w", name, e, err)
		}
		return fn(ctx, e)
	})
	t := reflect.TypeFor[E]()
	d.mu.Lock()
	d.queued[t] = append(d.queued[t], jobType)
	d.mu.Unlock()
}

// Dispatch runs the synchronous listeners of e in the order they were added,
// then enqueues its queued listeners. Every listener runs even when an
// earlier one fails, and all errors are returned joined; a panic in a
// listener is returned as its error.
func Dispatch[E any](ctx context.Context, d *Dispatcher, e E) error {
	return dispatch(ctx, d, e, reflect.TypeFor[E](), func(job *jobs.Job) error { return d.jobs.Enqueue(job) })
}

// DispatchTx is Dispatch inside the caller's transaction: queued listeners
// are enqueued in tx, so they run after it commits and never if it rolls
// back. Synchronous listeners run now; one that must not act on uncommitted
// data should be queued.
func DispatchTx[E any](ctx context.Context, tx *sql.Tx, d *Dispatcher, e E) error {
	return dispatch(ctx, d, e, reflect.TypeFor[E](), func(job *jobs.Job) error { return d.jobs.EnqueueTx(ctx, tx, job) })
}

func dispatch(ctx context.Context, d *Dispatcher, e any, t reflect.Type, enqueue func(*jobs.Job) error) error {
	d.mu.RLock()
	listeners := append([]func(context.Context, any) error(nil), d.sync[t]...)
	queued := append([]string(nil), d.queued[t]...)
	observers := slices.Clone(d.observe)
	d.mu.RUnlock()

	for _, o := range observers {
		o(e)
	}

	var errs []error
	for _, l := range listeners {
		if err := runListener(ctx, l, e); err != nil {
			errs = append(errs, err)
		}
	}
	if len(queued) > 0 {
		raw, err := json.Marshal(e)
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("events: encoding %s: %w", t, err))...)
		}
		for _, jobType := range queued {
			if err := enqueue(jobs.NewJob(jobType, "default", map[string]interface{}{"event": string(raw)})); err != nil {
				errs = append(errs, fmt.Errorf("events: enqueue %s: %w", jobType, err))
			}
		}
	}
	return errors.Join(errs...)
}

func runListener(ctx context.Context, l func(context.Context, any) error, e any) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("events: listener for %T panicked: %v", e, r)
		}
	}()
	return l(ctx, e)
}
