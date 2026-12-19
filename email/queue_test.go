package email

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var queuedMsg = Message{To: "customer@example.com", Subject: "Kvitto", HTML: "<p>Tack</p>"}

// queueModule is a Module as Initialize leaves it: a Mail sending to s, with
// Initialize's queue sizes and its listener running.
func queueModule(t *testing.T, s *fakeSMTP, size int) *Module {
	t.Helper()
	mail := smtpMailer(s, "shop@example.com", "Shop")
	mail.Jobs = make(chan Message, size)
	mail.Results = make(chan Result, size)
	m := &Module{Mail: mail}
	m.listen()
	return m
}

func shutdown(t *testing.T, m *Module, within time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	return m.Shutdown(ctx)
}

// Nothing in the framework reads Results. The listener used to block on it
// after 20 outcomes, and Queue on the full Jobs after 20 more, for good
// (#387). Every queued mail must go out with nobody reading.
func TestQueueSendsEveryMailWhenNobodyReadsResults(t *testing.T) {
	srv := newFakeSMTP(t)
	m := queueModule(t, srv, 20)

	done := make(chan error, 1)
	go func() {
		for i := 0; i < 60; i++ {
			if err := m.Queue(queuedMsg); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Queue: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Queue blocked with nobody reading Results")
	}
	if err := shutdown(t, m, 10*time.Second); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got := len(srv.received()); got != 60 {
		t.Errorf("the server received %d of 60 queued mails", got)
	}
}

// Shutdown closes Jobs; a Queue after it used to send on the closed channel
// and panic its caller.
func TestQueueAfterShutdownIsAnError(t *testing.T) {
	m := queueModule(t, newFakeSMTP(t), 1)
	if err := shutdown(t, m, time.Second); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := m.Queue(queuedMsg); !errors.Is(err, ErrQueueClosed) {
		t.Errorf("Queue after Shutdown = %v, want ErrQueueClosed", err)
	}
	if err := shutdown(t, m, time.Second); err != nil {
		t.Errorf("a second Shutdown = %v", err)
	}
}

// ShutdownAll can stop a module that was never initialized.
func TestShutdownBeforeInitialize(t *testing.T) {
	m := &Module{}
	if err := shutdown(t, m, time.Second); err != nil {
		t.Fatalf("Shutdown of an uninitialized module = %v", err)
	}
	if err := m.Queue(queuedMsg); !errors.Is(err, ErrQueueClosed) {
		t.Errorf("Queue on an uninitialized module = %v, want ErrQueueClosed", err)
	}
}

// A Queue waiting on a full queue gives up when Shutdown starts, and a
// Shutdown whose ctx ends while the mail server is slow returns the ctx's
// error; what was queued before it is still sent once the server answers.
func TestShutdownWakesAQueueWaitingOnAFullQueue(t *testing.T) {
	srv := newFakeSMTP(t)
	release := srv.hold(t)
	m := queueModule(t, srv, 1)

	for i := 0; i < 2; i++ { // one held in the listener's send, one in Jobs
		if err := m.Queue(queuedMsg); err != nil {
			t.Fatal(err)
		}
	}
	waiting := make(chan error, 1)
	go func() { waiting <- m.Queue(queuedMsg) }()
	select {
	case err := <-waiting:
		t.Fatalf("a Queue on a full queue returned at once: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	if err := shutdown(t, m, 100*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown while the server is slow = %v, want the ctx's deadline", err)
	}
	select {
	case err := <-waiting:
		if !errors.Is(err, ErrQueueClosed) {
			t.Errorf("the waiting Queue = %v, want ErrQueueClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting Queue did not return on Shutdown")
	}

	release()
	if err := shutdown(t, m, 10*time.Second); err != nil {
		t.Fatalf("Shutdown after the server answered: %v", err)
	}
	if got := len(srv.received()); got != 2 {
		t.Errorf("the server received %d of the 2 mails queued before Shutdown", got)
	}
}

// Queue racing Shutdown never panics, and every Queue that returned nil was
// sent.
func TestQueueRacingShutdown(t *testing.T) {
	srv := newFakeSMTP(t)
	m := queueModule(t, srv, 4)

	var queued atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < 20; i++ {
				err := m.Queue(queuedMsg)
				if errors.Is(err, ErrQueueClosed) {
					return
				}
				if err != nil {
					t.Error(err)
					return
				}
				queued.Add(1)
			}
		}()
	}
	close(start)
	if err := shutdown(t, m, 30*time.Second); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	wg.Wait()
	if got, want := int64(len(srv.received())), queued.Load(); got != want {
		t.Errorf("the server received %d mails, and Queue accepted %d", got, want)
	}
}

// A queued mail that fails is logged: nobody reads Results, so it was seen
// nowhere.
func TestAFailedQueuedMailIsLogged(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	srv := newFakeSMTP(t)
	srv.rejectMailFrom = true
	m := queueModule(t, srv, 1)
	if err := m.Queue(queuedMsg); err != nil {
		t.Fatal(err)
	}
	if err := shutdown(t, m, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(logs.Bytes(), []byte("email: queued message not sent")) {
		t.Errorf("the failed send was not logged; the log was %q", logs.String())
	}
}
