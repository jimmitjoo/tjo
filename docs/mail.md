# Mail

A mail is a function that returns a `tjo.MailMessage` naming its template,
and its templates live with the other views, so they are compiled into the
binary:

```go
func ReceiptMail(o Order) tjo.MailMessage {
	return tjo.MailMessage{
		To:       o.Email,
		Subject:  "Your receipt",
		Template: "receipt",
		Data:     o,
	}
}

err := app.SendMail(ctx, ReceiptMail(order))
```

```
views/mail/layout.html    {{define "layout"}}<html>...{{template "content" .}}...</html>{{end}}
views/mail/receipt.html   {{define "content"}}<p>Hi {{ .Data.Name }}</p>{{end}}
views/mail/receipt.txt    Hi {{ .Data.Name }}
```

`tjo make mail Receipt` writes the two templates, and the layout if the
project has none.

The HTML part is rendered with `html/template`, so the data is escaped like on
any page; the text part with `text/template`. Both get:

| Field | |
|---|---|
| `.Subject` | the message's subject |
| `.AppName` | `APP_NAME` |
| `.URL` | the application's URL, for absolute links |
| `.Data` | the message's `Data` |

and `t` and `n` translate in the language on `ctx`. The `.txt` view is
optional; the `.html` view is required, and a missing one is an error before
anything is sent. The email module inlines the CSS of the HTML part.

## Sender

A message without a `From` is sent from `MAIL_FROM_ADDRESS`. Its name is the
message's `FromName`, else the name in its `From`, else `MAIL_FROM_NAME`.
Either `From` may be a bare address or name-addr (`Shop <shop@example.com>`),
but only one mailbox: a list or a group is an error. A name of only spaces
counts as none. A mail can name its own sender:

```go
tjo.MailMessage{From: "orders@example.com", FromName: "Orders", To: o.Email, Subject: "Your order", Template: "order", Data: o}
```

With neither a `From` nor `MAIL_FROM_ADDRESS`, sending is an error.

The address is sent as ASCII. An internationalised domain is converted to
its A-label (`shop@exämple.se` is sent as `shop@xn--exmple-cua.se`). A local
part must be plain ASCII (letters, digits, dots and ``!#$%&'*+-/=?^_`{|}~``):
one that is not ASCII (`åsa@`) or needs quotes (`"a b"@`) is an error, since
the module does not use SMTPUTF8.

Where the name ends up depends on the transport:

| Transport | `From` sent |
|---|---|
| SMTP | `"Name" <address>`, RFC 2047 encoded when the name is not ASCII, so `MAIL_FROM_NAME=Åsa Öberg` works as it is |
| `sendgrid` | name and address |
| `sparkpost` | name and address |
| `mailgun` | `"Name" <address>` as one value, encoded like SMTP's |

## When a provider refuses

A mail API that answers with a status outside 2xx (or a SparkPost 200 whose
`results.total_accepted_recipients` is not 1) makes the send an error, an
`*email.APIError` with the provider, the status, the start of its answer and
its `Retry-After`. Occurrences of the API key and recipient address in the
provider's error body are replaced with `[redacted]` before truncation so logs
never carry credentials or addresses. `Retryable()` is true for 429 and 5xx,
where the same mail may go through later, and false for the rest (a revoked
key, a message the provider refuses). Note that a 5xx from a proxy (such as
502 or 504) can still be ambiguous if the provider already accepted the mail,
and none of the three mail APIs take an idempotency key:

```go
var apiErr *email.APIError
if errors.As(err, &apiErr) && apiErr.Retryable() {
	// try again after apiErr.RetryAfter, or let the queue do it
}
```

If the request reached the provider (`WroteRequest`) and the answer was then
lost (timeout, cancelled context, or dropped connection), `Send` never retries
the `POST` automatically and wraps the error in `email.ErrOutcomeUnknown`
(keeping `ctx.Err()` or `*url.Error` in the chain) so callers can avoid sending
the same email twice. API sends default to a 10 second timeout (configurable
via `MAILER_TIMEOUT` or `Mail.Timeout`, covering both upload and response).

Before v0.23.0 a SendGrid refusal was reported as sent: its SDK returns a
4xx or 5xx without an error. Mailgun and SparkPost already returned one.

## Previews

In debug, `/_mail` lists the samples registered with `MailPreview` and renders
each one's HTML part:

```go
app.MailPreview("receipt", func(ctx context.Context) tjo.MailMessage {
	return ReceiptMail(Order{Email: "preview@example.com", Name: "Ada", Total: "199 kr"})
})
```

The skeleton mounts it (`a.App.HTTP.Router.Mount("/_mail", a.App.MailPreviews())`).
Outside debug every path under it answers 404.

## Before v0.19.0

Templates in `email/*.html.tmpl` and `*.plain.tmpl`, sent with
`app.Background.Mail.Send` and a `Template` name, keep working: the email
module still renders those from its templates directory when a message has no
rendered `HTML`. They are read from disk at send time, so a binary deployed
without that directory cannot send them; moving them to `views/mail` fixes
that.
