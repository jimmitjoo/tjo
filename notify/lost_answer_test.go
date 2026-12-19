package notify_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/notify"
	"github.com/jimmitjoo/tjo/sms"
)

type onlySMS struct{ Text string }

func (onlySMS) Channels(notify.Recipient) []string               { return []string{notify.SMS} }
func (o onlySMS) ToSMS(context.Context, notify.Recipient) string { return o.Text }

type onlyWebhook struct{ URL string }

func (onlyWebhook) Channels(notify.Recipient) []string { return []string{notify.Webhook} }
func (o onlyWebhook) ToWebhook(context.Context, notify.Recipient) (string, any) {
	return o.URL, map[string]any{"event": "order.shipped"}
}

// flakySMS is an SMS provider whose every send fails with err.
type flakySMS struct {
	err   error
	sends atomic.Int32
}

func (f *flakySMS) Send(to, msg string, unicode bool) error {
	f.sends.Add(1)
	return f.err
}

// jobOutcome is the first event that says what became of the queue's job:
// completed, retrying or failed.
func jobOutcome(t *testing.T, m *jobs.JobManager) <-chan jobs.JobEvent {
	t.Helper()
	out := make(chan jobs.JobEvent, 1)
	var once sync.Once
	m.AddEventListenerFunc(func(e *jobs.JobEvent) {
		switch e.Type {
		case jobs.EventJobCompleted, jobs.EventJobRetrying, jobs.EventJobFailed:
			once.Do(func() { out <- *e })
		}
	})
	return out
}

func wait(t *testing.T, events <-chan jobs.JobEvent) jobs.JobEvent {
	t.Helper()
	select {
	case e := <-events:
		return e
	case <-time.After(15 * time.Second):
		t.Fatal("the queued notification's job did not finish")
		return jobs.JobEvent{}
	}
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logs
}

// The provider sent the SMS and the answer was lost. Retrying sends the
// customer the same text again, and the account pays twice: the job ends
// after one attempt, and the unknown outcome is logged, without the number
// or the text.
func TestQueuedSMSWithAnUnknownOutcomeIsNotSentAgain(t *testing.T) {
	app, n := setup(t)
	notify.Register[onlySMS](n)
	logs := captureLogs(t)
	provider := &flakySMS{err: fmt.Errorf("twilio: %w: connection reset", sms.ErrOutcomeUnknown)}
	app.Background.SMS = provider
	events := jobOutcome(t, app.Background.Jobs)
	if err := app.Background.Jobs.Start(); err != nil {
		t.Fatal(err)
	}
	defer app.Background.Jobs.Shutdown(context.Background())

	if err := n.Queue(context.Background(), ada, onlySMS{Text: "Your code is 1234"}); err != nil {
		t.Fatal(err)
	}
	if e := wait(t, events); e.Type != jobs.EventJobCompleted {
		t.Errorf("the job's outcome = %s (%v), want completed without a retry", e.Type, e.Error)
	}
	if got := provider.sends.Load(); got != 1 {
		t.Errorf("the provider was asked %d times, want once", got)
	}
	log := logs.String()
	if !strings.Contains(log, "notify: SMS outcome unknown") {
		t.Errorf("the unknown outcome was not logged; the log was %q", log)
	}
	for _, private := range []string{ada.Phone, "1234"} {
		if strings.Contains(log, private) {
			t.Errorf("the log has %q in it: %q", private, log)
		}
	}
}

// An SMS the provider surely did not send is retried as before.
func TestQueuedSMSThatWasNotSentIsRetried(t *testing.T) {
	app, n := setup(t)
	notify.Register[onlySMS](n)
	provider := &flakySMS{err: errors.New("dial tcp: connection refused")}
	app.Background.SMS = provider
	events := jobOutcome(t, app.Background.Jobs)
	if err := app.Background.Jobs.Start(); err != nil {
		t.Fatal(err)
	}
	defer app.Background.Jobs.Shutdown(context.Background())

	if err := n.Queue(context.Background(), ada, onlySMS{Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if e := wait(t, events); e.Type != jobs.EventJobRetrying {
		t.Errorf("the job's outcome = %s, want a retry", e.Type)
	}
}

// Notifier.Send gives the caller the unknown outcome to decide on.
func TestSendReturnsAnUnknownSMSOutcome(t *testing.T) {
	app, n := setup(t)
	app.Background.SMS = &flakySMS{err: fmt.Errorf("vonage: %w", sms.ErrOutcomeUnknown)}
	err := n.Send(context.Background(), ada, onlySMS{Text: "hi"})
	if !errors.Is(err, sms.ErrOutcomeUnknown) {
		t.Errorf("Send = %v, want it to wrap sms.ErrOutcomeUnknown", err)
	}
}

// keys records each request's Idempotency-Key; the first request is read and
// then dropped without an answer, the rest are answered 200.
func dropFirst(keys *[]string, mu *sync.Mutex) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		*keys = append(*keys, r.Header.Get("Idempotency-Key"))
		first := len(*keys) == 1
		mu.Unlock()
		if first {
			c, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				panic(err)
			}
			c.Close()
		}
	}
}

// The receiver got the first POST and the answer was lost; the retry must
// carry the same Idempotency-Key, so the receiver can tell it is the same
// delivery. The key is the job's id and the channel.
func TestQueuedWebhookRetryCarriesTheSameIdempotencyKey(t *testing.T) {
	app, n := setup(t)
	notify.Register[onlyWebhook](n)
	var mu sync.Mutex
	var keys []string
	hook := httptest.NewServer(dropFirst(&keys, &mu))
	defer hook.Close()

	done := make(chan *jobs.Job, 1)
	app.Background.Jobs.AddEventListenerFunc(func(e *jobs.JobEvent) {
		if e.Type == jobs.EventJobCompleted {
			done <- e.Job
		}
	})
	if err := app.Background.Jobs.Start(); err != nil {
		t.Fatal(err)
	}
	defer app.Background.Jobs.Shutdown(context.Background())

	if err := n.Queue(context.Background(), ada, onlyWebhook{URL: hook.URL}); err != nil {
		t.Fatal(err)
	}
	var job *jobs.Job
	select {
	case job = <-done: // after the queue's retry backoff
	case <-time.After(30 * time.Second):
		t.Fatal("the webhook's job did not complete")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(keys) != 2 {
		t.Fatalf("the receiver got %d POSTs, want the lost one and its retry", len(keys))
	}
	want := job.ID + ":" + notify.Webhook
	for i, k := range keys {
		if k != want {
			t.Errorf("POST %d has Idempotency-Key %q, want %q", i+1, k, want)
		}
	}
}

// A webhook sent at once carries a key too, a new one for each Send.
func TestSentWebhookCarriesAnIdempotencyKey(t *testing.T) {
	_, n := setup(t)
	var mu sync.Mutex
	var keys []string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		mu.Unlock()
	}))
	defer hook.Close()

	for i := 0; i < 2; i++ {
		if err := n.Send(context.Background(), ada, onlyWebhook{URL: hook.URL}); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(keys) != 2 || keys[0] == "" || keys[1] == "" || keys[0] == keys[1] {
		t.Errorf("the keys of two Sends = %q, want two different, non-empty keys", keys)
	}
}
