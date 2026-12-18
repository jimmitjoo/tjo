package events_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/events"
	"github.com/jimmitjoo/tjo/tjotest"
)

type OrderPaid struct {
	OrderID string `json:"order_id"`
	Amount  int    `json:"amount"`
}

type OrderShipped struct{ OrderID string }

func TestListenersOfAnEventRunInOrder(t *testing.T) {
	d := events.New(nil)
	var got []string
	events.Listen(d, func(ctx context.Context, e OrderPaid) error { got = append(got, "receipt:"+e.OrderID); return nil })
	events.Listen(d, func(ctx context.Context, e OrderPaid) error { got = append(got, "stock:"+e.OrderID); return nil })
	events.Listen(d, func(ctx context.Context, e OrderShipped) error { got = append(got, "shipped"); return nil })

	if err := events.Dispatch(context.Background(), d, OrderPaid{OrderID: "42"}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "receipt:42,stock:42" {
		t.Fatalf("ran %v", got)
	}
}

// One failing listener does not stop the others or hide their errors.
func TestEveryListenerRunsAndEveryErrorIsReturned(t *testing.T) {
	d := events.New(nil)
	errA, errB := errors.New("a failed"), errors.New("b failed")
	var ran atomic.Int32
	events.Listen(d, func(context.Context, OrderPaid) error { ran.Add(1); return errA })
	events.Listen(d, func(context.Context, OrderPaid) error { ran.Add(1); return nil })
	events.Listen(d, func(context.Context, OrderPaid) error { ran.Add(1); return errB })

	err := events.Dispatch(context.Background(), d, OrderPaid{})
	if ran.Load() != 3 || !errors.Is(err, errA) || !errors.Is(err, errB) {
		t.Fatalf("ran %d, err = %v", ran.Load(), err)
	}
}

// A panicking listener is an error for that listener, not a crash of the
// request that dispatched.
func TestAPanickingListenerIsAnError(t *testing.T) {
	d := events.New(nil)
	var after atomic.Bool
	events.Listen(d, func(context.Context, OrderPaid) error { panic("boom") })
	events.Listen(d, func(context.Context, OrderPaid) error { after.Store(true); return nil })
	if err := events.Dispatch(context.Background(), d, OrderPaid{}); err == nil || !after.Load() {
		t.Fatalf("err = %v, later listener ran = %v", err, after.Load())
	}
}

func TestQueuedListenersNeedAJobManager(t *testing.T) {
	d := events.New(nil)
	defer func() {
		if recover() == nil {
			t.Fatal("ListenQueued without a job manager did not fail at registration")
		}
	}()
	events.ListenQueued(d, "send-receipt", func(context.Context, OrderPaid) error { return nil })
}

// A queued listener dispatched inside a transaction runs after the
// transaction commits, and never when it rolls back.
func TestQueuedListenersFollowTheTransaction(t *testing.T) {
	app := tjotest.New(t)
	d := app.Events // as tjo.New wires it
	var receipts atomic.Int32
	var last atomic.Value
	events.ListenQueued(d, "send-receipt", func(ctx context.Context, e OrderPaid) error {
		receipts.Add(1)
		last.Store(e.OrderID)
		return nil
	})
	if err := app.Background.Jobs.Start(); err != nil {
		t.Fatal(err)
	}
	defer app.Background.Jobs.Shutdown(context.Background())

	db := app.Data.DB.Pool
	ctx := context.Background()

	rolledBack, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := events.DispatchTx(ctx, rolledBack, d, OrderPaid{OrderID: "rolled-back"}); err != nil {
		t.Fatal(err)
	}
	if err := rolledBack.Rollback(); err != nil {
		t.Fatal(err)
	}

	committed, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := events.DispatchTx(ctx, committed, d, OrderPaid{OrderID: "committed"}); err != nil {
		t.Fatal(err)
	}
	if receipts.Load() != 0 {
		t.Fatal("a queued listener ran before commit")
	}
	if err := committed.Commit(); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for receipts.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(1500 * time.Millisecond) // the rolled-back one would have run by now
	if receipts.Load() != 1 || last.Load() != "committed" {
		t.Fatalf("receipts = %d, last = %v", receipts.Load(), last.Load())
	}
}

// A queued listener's name is its job type. A second one under the same name
// would replace the first handler and run twice, so both mistakes, an empty
// name and a reused one, stop the application at start.
func TestQueuedListenerNamesMustBeUniqueAndSet(t *testing.T) {
	app := tjotest.New(t)
	for name, register := range map[string]func(){
		"empty": func() { events.ListenQueued(app.Events, "", func(context.Context, OrderPaid) error { return nil }) },
		"duplicate": func() {
			events.ListenQueued(app.Events, "receipt", func(context.Context, OrderPaid) error { return nil })
			events.ListenQueued(app.Events, "receipt", func(context.Context, OrderShipped) error { return nil })
		},
		"nil listener": func() { events.Listen[OrderPaid](app.Events, nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: registered without complaint", name)
				}
			}()
			register()
		}()
	}
}
