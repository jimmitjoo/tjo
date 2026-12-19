package notify_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/i18n"
	"github.com/jimmitjoo/tjo/notify"
	"github.com/jimmitjoo/tjo/tjotest"
	"golang.org/x/text/language"
)

// orderShipped goes out by mail, SMS, the database and a webhook.
type orderShipped struct {
	OrderID string `json:"order_id"`
	Webhook string `json:"webhook"`
}

func (o orderShipped) Channels(notify.Recipient) []string {
	return []string{notify.Mail, notify.SMS, notify.Database, notify.Webhook}
}

func (o orderShipped) ToMail(ctx context.Context, to notify.Recipient) tjo.MailMessage {
	return tjo.MailMessage{To: to.Email, Subject: "Shipped", Template: "shipped", Data: o.OrderID}
}

func (o orderShipped) ToSMS(ctx context.Context, to notify.Recipient) string {
	return "Order " + o.OrderID + " is on its way"
}

func (o orderShipped) ToDatabase(ctx context.Context, to notify.Recipient) map[string]any {
	return map[string]any{"order_id": o.OrderID}
}

func (o orderShipped) ToWebhook(ctx context.Context, to notify.Recipient) (string, any) {
	return o.Webhook, map[string]any{"event": "order.shipped", "order_id": o.OrderID}
}

var views = fstest.MapFS{"mail/shipped.html": {Data: []byte(`<p>Order {{ .Data }} shipped</p>`)}}

func setup(t *testing.T) (*tjotest.App, *notify.Notifier) {
	t.Helper()
	app := tjotest.New(t, func(g *tjo.Tjo) { g.Views = views })
	// The webhook tests post to httptest servers on 127.0.0.1.
	n := notify.New(app.Tjo, notify.WithAllowPrivateURLs())
	if err := n.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	notify.Register[orderShipped](n)
	return app, n
}

var ada = notify.Recipient{ID: "user-1", Email: "ada@example.com", Phone: "+46700000000"}

func TestSendDeliversOnEveryChannel(t *testing.T) {
	app, n := setup(t)
	var hooks atomic.Int32
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hooks.Add(1) }))
	defer hook.Close()

	if err := n.Send(context.Background(), ada, orderShipped{OrderID: "42", Webhook: hook.URL}); err != nil {
		t.Fatal(err)
	}
	if m := app.Mails(); len(m) != 1 || !strings.Contains(m[0].HTML, "Order 42 shipped") {
		t.Errorf("mails = %+v", m)
	}
	if s := app.Texts(); len(s) != 1 || s[0].To != ada.Phone {
		t.Errorf("texts = %+v", s)
	}
	if hooks.Load() != 1 {
		t.Errorf("webhook called %d times", hooks.Load())
	}
	unread, err := n.Unread(context.Background(), ada.ID)
	if err != nil || len(unread) != 1 || unread[0].Data["order_id"] != "42" {
		t.Fatalf("unread = %+v, err = %v", unread, err)
	}
	if err := n.MarkRead(context.Background(), ada.ID, unread[0].ID); err != nil {
		t.Fatal(err)
	}
	if unread, _ := n.Unread(context.Background(), ada.ID); len(unread) != 0 {
		t.Fatalf("still unread after MarkRead: %+v", unread)
	}
}

// One recipient cannot mark another's notification read.
func TestMarkReadIsScopedToTheRecipient(t *testing.T) {
	_, n := setup(t)
	if err := n.Send(context.Background(), ada, onlyDatabase{}); err != nil {
		t.Fatal(err)
	}
	unread, _ := n.Unread(context.Background(), ada.ID)
	_ = n.MarkRead(context.Background(), "someone-else", unread[0].ID)
	if again, _ := n.Unread(context.Background(), ada.ID); len(again) != 1 {
		t.Fatal("another recipient marked it read")
	}
}

type onlyDatabase struct{}

func (onlyDatabase) Channels(notify.Recipient) []string { return []string{notify.Database} }
func (onlyDatabase) ToDatabase(context.Context, notify.Recipient) map[string]any {
	return map[string]any{"x": 1}
}

// A channel the notification names but does not implement is a mistake in
// code, reported rather than skipped.
func TestAChannelWithoutItsMethodIsAnError(t *testing.T) {
	_, n := setup(t)
	if err := n.Send(context.Background(), ada, smsWithoutMethod{}); err == nil {
		t.Fatal("no error for a channel the notification cannot render")
	}
}

type smsWithoutMethod struct{}

func (smsWithoutMethod) Channels(notify.Recipient) []string { return []string{notify.SMS} }

// Queued, each channel is its own job: a channel that fails is retried on its
// own, and the ones that succeeded are not sent again.
func TestQueuedChannelsRetryIndependently(t *testing.T) {
	app, n := setup(t)
	var calls atomic.Int32
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer hook.Close()

	if err := app.Background.Jobs.Start(); err != nil {
		t.Fatal(err)
	}
	defer app.Background.Jobs.Shutdown(context.Background())

	if err := n.Queue(context.Background(), ada, orderShipped{OrderID: "7", Webhook: hook.URL}); err != nil {
		t.Fatal(err)
	}

	// The queue's own retry backoff: five seconds and jitter.
	deadline := time.Now().Add(20 * time.Second)
	for calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if calls.Load() != 2 {
		t.Fatalf("webhook called %d times, want a failure and a retry", calls.Load())
	}
	time.Sleep(200 * time.Millisecond)
	if m := app.Mails(); len(m) != 1 {
		t.Fatalf("mail sent %d times, want once", len(m))
	}
	if s := app.Texts(); len(s) != 1 {
		t.Fatalf("SMS sent %d times, want once", len(s))
	}
}

func TestQueueNeedsTheTypeRegistered(t *testing.T) {
	app := tjotest.New(t, func(g *tjo.Tjo) { g.Views = views })
	n := notify.New(app.Tjo)
	if err := n.Queue(context.Background(), ada, orderShipped{}); err == nil {
		t.Fatal("queued a notification type that cannot be decoded by a worker")
	}
}

type greeting struct{}

func (greeting) Channels(notify.Recipient) []string { return []string{notify.Mail} }
func (greeting) ToMail(ctx context.Context, to notify.Recipient) tjo.MailMessage {
	return tjo.MailMessage{To: to.Email, Template: "greeting"}
}

// The recipient's language, not the request's: a Swedish admin shipping an
// order for an English customer sends English. An empty or malformed locale
// means the fallback language, and never a panic.
func TestTextIsInTheRecipientsLanguage(t *testing.T) {
	i18n.Default().SetString(language.English, "notifytest.hello", "Hello")
	i18n.Default().SetString(language.Swedish, "notifytest.hello", "Hej")
	app := tjotest.New(t, func(g *tjo.Tjo) {
		g.Views = fstest.MapFS{"mail/greeting.html": {Data: []byte(`{{ t "notifytest.hello" }}`)}}
	})
	n := notify.New(app.Tjo)
	swedishRequest := i18n.WithPrinter(context.Background(), i18n.Default().Printer(language.Swedish))

	for _, c := range []struct{ locale, want string }{{"", "Hello"}, {"sv", "Hej"}, {"sv_SE.UTF-8", "Hello"}, {"en", "Hello"}} {
		before := len(app.Mails())
		if err := n.Send(swedishRequest, notify.Recipient{Email: "a@example.com", Locale: c.locale}, greeting{}); err != nil {
			t.Fatalf("locale %q: %v", c.locale, err)
		}
		if got := app.Mails()[before].HTML; got != c.want {
			t.Errorf("locale %q: mail says %q, want %q", c.locale, got, c.want)
		}
	}
}

// Without an SMS module the channel fails with an error, not a nil pointer.
func TestSMSWithoutAnSMSModuleIsAnError(t *testing.T) {
	n := notify.New(&tjo.Tjo{Background: &tjo.BackgroundService{}})
	if err := n.Send(context.Background(), ada, smsOnly{}); err == nil {
		t.Fatal("no error without an SMS module")
	}
}

type smsOnly struct{}

func (smsOnly) Channels(notify.Recipient) []string             { return []string{notify.SMS} }
func (smsOnly) ToSMS(context.Context, notify.Recipient) string { return "hi" }

// A pointer type is named by what it points at, so two pointer types do not
// share a name, and a value registered as T can be queued as *T.
func TestPointerNotificationsAreNamedByTheirType(t *testing.T) {
	app, n := setup(t)
	notify.Register[*smsOnly](n)
	if err := n.Queue(context.Background(), ada, &orderShipped{OrderID: "1"}); err != nil {
		t.Fatalf("*orderShipped after Register[orderShipped]: %v", err)
	}
	if err := n.Queue(context.Background(), ada, &smsOnly{}); err != nil {
		t.Fatalf("Register[*smsOnly]: %v", err)
	}
	if err := n.Send(context.Background(), ada, nil); err == nil {
		t.Fatal("a nil notification was accepted")
	}
	_ = app
}
