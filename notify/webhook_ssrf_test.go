package notify_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/notify"
	"github.com/jimmitjoo/tjo/tjotest"
)

type hookOnly struct{ URL string }

func (hookOnly) Channels(notify.Recipient) []string { return []string{notify.Webhook} }
func (h hookOnly) ToWebhook(context.Context, notify.Recipient) (string, any) {
	return h.URL, map[string]any{"event": "test"}
}

// A webhook URL can come from a user (an endpoint a customer configures), so
// the channel must not reach the application's own network: not by a URL
// that names a loopback or private address, and not by a redirect from a
// public one. webhook.Outbound guards against both; the notify channel used
// a plain http.Client and did neither (#356).
func TestAWebhookToAPrivateAddressIsRefused(t *testing.T) {
	var hits atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer internal.Close()

	app := tjotest.New(t, func(*tjo.Tjo) {})
	n := notify.New(app.Tjo) // no opt-out: production
	if err := n.Send(context.Background(), ada, hookOnly{URL: internal.URL}); err == nil {
		t.Fatal("a webhook to a loopback address was sent")
	}
	if hits.Load() != 0 {
		t.Fatalf("the loopback server was reached %d times", hits.Load())
	}
}

func TestAWebhookDoesNotFollowRedirects(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var reached atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Add(1) }))
			defer target.Close()
			hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+"/internal", status)
			}))
			defer hook.Close()

			app := tjotest.New(t, func(*tjo.Tjo) {})
			// Private URLs allowed only so the test servers can be reached;
			// the redirect must be refused regardless.
			n := notify.New(app.Tjo, notify.WithAllowPrivateURLs())
			if err := n.Send(context.Background(), ada, hookOnly{URL: hook.URL}); err == nil {
				t.Fatalf("a webhook answered %d and Send reported success", status)
			}
			if reached.Load() != 0 {
				t.Fatalf("the notification was re-sent to the redirect target")
			}
		})
	}
}
