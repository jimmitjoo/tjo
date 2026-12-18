package tjo_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/tjotest"
)

type receipt struct {
	Name  string
	Total string
}

func receiptMail(to string, r receipt) tjo.MailMessage {
	return tjo.MailMessage{To: to, Subject: "Your receipt", Template: "receipt", Data: r}
}

var mailViews = fstest.MapFS{
	"mail/layout.html":  {Data: []byte(`{{define "layout"}}<html><body><h1>{{ .Subject }}</h1>{{template "content" .}}</body></html>{{end}}`)},
	"mail/receipt.html": {Data: []byte(`{{define "content"}}<p>Hi {{ .Data.Name }}, total {{ .Data.Total }}</p>{{end}}`)},
	"mail/receipt.txt":  {Data: []byte(`Hi {{ .Data.Name }}, total {{ .Data.Total }}`)},
}

// A mailable renders from the application's views (embedded with the binary,
// like pages), wrapped in the mail layout, with a plain-text part, and the
// data is escaped in the HTML part.
func TestSendMailRendersFromTheViews(t *testing.T) {
	app := tjotest.New(t, func(g *tjo.Tjo) { g.Views = mailViews })

	err := app.SendMail(context.Background(), receiptMail("a@example.com", receipt{Name: `<b>Åsa</b>`, Total: "199 kr"}))
	if err != nil {
		t.Fatal(err)
	}
	sent := app.Mails()
	if len(sent) != 1 {
		t.Fatalf("sent %d mails", len(sent))
	}
	m := sent[0]
	if !strings.Contains(m.HTML, "<h1>Your receipt</h1>") || !strings.Contains(m.HTML, "total 199 kr") {
		t.Errorf("HTML = %s", m.HTML)
	}
	if strings.Contains(m.HTML, "<b>Åsa</b>") || !strings.Contains(m.HTML, "&lt;b&gt;") {
		t.Errorf("the HTML part did not escape the name: %s", m.HTML)
	}
	if m.Text != "Hi <b>Åsa</b>, total 199 kr" {
		t.Errorf("Text = %q", m.Text)
	}
}

func TestAMissingMailTemplateIsAnError(t *testing.T) {
	app := tjotest.New(t, func(g *tjo.Tjo) { g.Views = mailViews })
	err := app.SendMail(context.Background(), tjo.MailMessage{To: "a@example.com", Template: "nope"})
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("err = %v", err)
	}
	if len(app.Mails()) != 0 {
		t.Fatal("a mail went out without its body")
	}
}

// In debug the registered previews are listed and rendered at /_mail.
func TestMailPreviewsInDebug(t *testing.T) {
	app := tjotest.New(t, func(g *tjo.Tjo) { g.Views = mailViews })
	app.Debug = true
	app.Router().Mount("/_mail", app.MailPreviews())
	app.MailPreview("receipt", func(context.Context) tjo.MailMessage {
		return receiptMail("preview@example.com", receipt{Name: "Ada", Total: "10 kr"})
	})

	list := app.Get("/_mail")
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), `/_mail/receipt`) {
		t.Fatalf("list = %d: %s", list.Code, list.Body.String())
	}
	page := app.Get("/_mail/receipt")
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "Hi Ada, total 10 kr") {
		t.Fatalf("preview = %d: %s", page.Code, page.Body.String())
	}
	if res := app.Get("/_mail/unknown"); res.Code != http.StatusNotFound {
		t.Fatalf("unknown preview = %d", res.Code)
	}
}

// Outside debug the previews answer 404 even when mounted: they render mail
// with sample data, and production has no business serving that.
func TestMailPreviewsAreAbsentOutsideDebug(t *testing.T) {
	app := tjotest.New(t, func(g *tjo.Tjo) { g.Views = mailViews })
	app.Router().Mount("/_mail", app.MailPreviews())
	app.MailPreview("receipt", func(context.Context) tjo.MailMessage { return receiptMail("x@example.com", receipt{}) })
	if res := app.Get("/_mail/receipt"); res.Code != http.StatusNotFound {
		t.Fatalf("preview outside debug = %d", res.Code)
	}
}

// A template in a subfolder renders without a layout too: the parsed template
// is named by its file, not by its path.
func TestAMailInASubfolderWithoutALayout(t *testing.T) {
	app := tjotest.New(t, func(g *tjo.Tjo) {
		g.Views = fstest.MapFS{"mail/orders/shipped.html": {Data: []byte(`<p>Shipped {{ .Data }}</p>`)}}
	})
	msg, err := app.RenderMail(context.Background(), tjo.MailMessage{Template: "orders/shipped", Data: "#42"})
	if err != nil || msg.HTML != "<p>Shipped #42</p>" {
		t.Fatalf("HTML = %q, err = %v", msg.HTML, err)
	}
}
