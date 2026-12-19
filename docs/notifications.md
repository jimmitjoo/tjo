# Notifications

One notification, several channels: mail, SMS, the database (for an in-app
list) and a webhook.

```go
type OrderShipped struct {
	OrderID string `json:"order_id"`
}

func (o OrderShipped) Channels(to notify.Recipient) []string {
	return []string{notify.Mail, notify.Database}
}

func (o OrderShipped) ToMail(ctx context.Context, to notify.Recipient) tjo.MailMessage {
	return tjo.MailMessage{To: to.Email, Subject: "Your order is on its way", Template: "order-shipped", Data: o}
}

func (o OrderShipped) ToDatabase(ctx context.Context, to notify.Recipient) map[string]any {
	return map[string]any{"order_id": o.OrderID}
}
```

```go
n := notify.New(app)
n.Migrate(ctx)                       // the database channel's table, once at start
notify.Register[OrderShipped](n)     // needed for Queue

to := notify.Recipient{ID: user.ID, Email: user.Email, Phone: user.Phone, Locale: user.Locale}
err := n.Send(ctx, to, OrderShipped{OrderID: "42"})   // now
err = n.Queue(ctx, to, OrderShipped{OrderID: "42"})   // as jobs
```

| Channel | Method | Goes through |
|---|---|---|
| `notify.Mail` | `ToMail(ctx, to) tjo.MailMessage` | `app.SendMail` (views/mail, see mail.md) |
| `notify.SMS` | `ToSMS(ctx, to) string` | the SMS module |
| `notify.Database` | `ToDatabase(ctx, to) map[string]any` | the `tjo_notifications` table |
| `notify.Webhook` | `ToWebhook(ctx, to) (url string, body any)` | a JSON POST; non-2xx is a failure |

A channel the notification names without its method is an error. `Channels`
gets the recipient, so a notification can skip SMS for someone without a
phone number.

**Queued**, each channel is its own job: a webhook that is down is retried on
its own, and the mail that already went out is not sent again. The
notification is JSON-encoded into the job, so its fields must be exported and
the type registered with `notify.Register` in every process that runs
workers.

**When the answer is lost.** A provider can do the work and the answer still
never arrive: a timeout or a reset after the request was written.
- **SMS:** the SMS providers report that as `sms.ErrOutcomeUnknown`, and so
  does a `504` from the provider's gateway. Twilio and Vonage take no
  idempotency key, so a queued SMS with that outcome is **not retried**: it
  is logged as `notify: SMS outcome unknown, not retried` (with the job id,
  not the number or the text) and the job completes. A queued SMS is sent at
  most once. One that surely did not go out (a failed dial, or an error
  answer from the provider) is retried as before. `n.Send` returns the error,
  so `errors.Is(err, sms.ErrOutcomeUnknown)` lets the caller decide.
- **Webhooks:** a webhook is retried, and every POST carries an
  `Idempotency-Key` header so the receiver can drop a delivery it already
  has. A queued delivery's key is `<job id>:webhook` and is the same on each
  retry; `n.Send` uses a new random key per call.

**Language.** Text is rendered with the recipient's `Locale`, so `t` in the
mail template and `i18n.From(ctx)` in `ToSMS` speak the recipient's language,
not the language of the request that caused the notification.

**In-app list.** `n.Unread(ctx, recipientID)` returns the unread ones, newest
first; `n.MarkRead(ctx, recipientID, id)` marks one read, and only the
recipient's own.

The notification webhook channel sends a plain POST with a ten-second timeout.
For HMAC-signed webhook delivery with retries and a persistent delivery log,
use `webhook.Outbound` (see [docs/webhooks.md](webhooks.md)).

**Webhook addresses.** A webhook URL often comes from a user (an endpoint a
customer configures), so the channel guards it the way `webhook.Outbound`
does. It refuses to connect to a loopback, private, link-local or other
non-public address, and the check is made on the address the name resolves to,
so a public name pointing at `127.0.0.1` is refused too. It does not follow
redirects: a 3xx is a failure, so a public endpoint cannot send the POST on
to an internal one. It ignores `HTTP_PROXY`. To post to a service on your own
network, or to an `httptest` server in a test, allow it:

```go
n := notify.New(app, notify.WithAllowPrivateURLs())
```
