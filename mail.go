package tjo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	htmltemplate "html/template"
	"io/fs"
	"net/http"
	"path"
	"sort"
	"sync"
	texttemplate "text/template"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/i18n"
)

// A mailable is a function that returns a MailMessage naming its template:
//
//	func ReceiptMail(o Order) tjo.MailMessage {
//	    return tjo.MailMessage{To: o.Email, Subject: "Your receipt", Template: "receipt", Data: o}
//	}
//
// SendMail renders it from the application's views, which are compiled into
// the binary like its pages:
//
//	views/mail/layout.html    {{define "layout"}}...{{template "content" .}}...{{end}}
//	views/mail/receipt.html   {{define "content"}}Hi {{ .Data.Name }}{{end}}
//	views/mail/receipt.txt    Hi {{ .Data.Name }}
//
// The HTML part is html/template, so data is escaped; the text part is
// text/template. Both see MailData and the t and n translation functions in
// the language on ctx.

// MailData is what a mail template sees.
type MailData struct {
	Subject string
	AppName string
	URL     string
	Data    any
}

// RenderMail fills msg.HTML and msg.Text from the views. A message without a
// Template, or with HTML already set, is returned as it is. The .html view is
// required and the .txt view is optional.
func (g *Tjo) RenderMail(ctx context.Context, msg MailMessage) (MailMessage, error) {
	if msg.Template == "" || msg.HTML != "" {
		return msg, nil
	}
	if g.Views == nil {
		return msg, errors.New("tjo: no views to render mail from")
	}
	data := MailData{Subject: msg.Subject, AppName: g.AppName, URL: g.Server.URL, Data: msg.Data}
	printer := i18n.From(ctx)
	funcs := map[string]any{
		"t": func(key string, args ...any) string { return printer.T(key, args...) },
		"n": func(key string, count int, args ...any) string { return printer.N(key, count, args...) },
	}

	page := "mail/" + msg.Template + ".html"
	if _, err := fs.Stat(g.Views, page); err != nil {
		return msg, fmt.Errorf("tjo: mail template %q: %w", page, err)
	}
	files := []string{page}
	layout := false
	if _, err := fs.Stat(g.Views, "mail/layout.html"); err == nil {
		files = append([]string{"mail/layout.html"}, files...)
		layout = true
	}
	ht, err := htmltemplate.New("mail").Funcs(funcs).ParseFS(g.Views, files...)
	if err != nil {
		return msg, fmt.Errorf("tjo: mail template %q: %w", msg.Template, err)
	}
	name := path.Base(page) // ParseFS names a template by its file
	if layout {
		name = "layout"
	}
	var html bytes.Buffer
	if err := ht.ExecuteTemplate(&html, name, data); err != nil {
		return msg, fmt.Errorf("tjo: mail template %q: %w", msg.Template, err)
	}

	var text bytes.Buffer
	if raw, err := fs.ReadFile(g.Views, "mail/"+msg.Template+".txt"); err == nil {
		tt, err := texttemplate.New("mail").Funcs(funcs).Parse(string(raw))
		if err != nil {
			return msg, fmt.Errorf("tjo: mail text %q: %w", msg.Template, err)
		}
		if err := tt.Execute(&text, data); err != nil {
			return msg, fmt.Errorf("tjo: mail text %q: %w", msg.Template, err)
		}
	}

	msg.HTML, msg.Text = html.String(), text.String()
	return msg, nil
}

// SendMail renders msg (see RenderMail) and sends it with the configured
// Mailer. Nothing is sent when rendering fails.
func (g *Tjo) SendMail(ctx context.Context, msg MailMessage) error {
	msg, err := g.RenderMail(ctx, msg)
	if err != nil {
		return err
	}
	return g.Background.Mail.Send(ctx, msg)
}

// mailPreviews holds the samples registered with MailPreview.
type mailPreviews struct {
	mu      sync.RWMutex
	samples map[string]func(context.Context) MailMessage
}

func (g *Tjo) previews() *mailPreviews {
	g.mailPreviewsOnce.Do(func() {
		g.mailPreviews = &mailPreviews{samples: map[string]func(context.Context) MailMessage{}}
	})
	return g.mailPreviews
}

// MailPreview registers a sample of a mail for the debug preview.
func (g *Tjo) MailPreview(name string, sample func(context.Context) MailMessage) {
	p := g.previews()
	p.mu.Lock()
	p.samples[name] = sample
	p.mu.Unlock()
}

// MailPreviews lists the registered samples and renders each one's HTML part,
// for mounting in routes:
//
//	a.App.HTTP.Router.Mount("/_mail", a.App.MailPreviews())
//
// It answers 404 unless the application is in debug mode: it renders mail
// with sample data, and production has no reason to serve that. The framework
// does not mount it itself, because chi refuses middleware added after a
// route and applications add theirs after New.
func (g *Tjo) MailPreviews() http.Handler {
	r := chi.NewRouter()
	r.Get("/", func(w http.ResponseWriter, req *http.Request) {
		if !g.Debug {
			http.NotFound(w, req)
			return
		}
		p := g.previews()
		p.mu.RLock()
		names := make([]string, 0, len(p.samples))
		for name := range p.samples {
			names = append(names, name)
		}
		p.mu.RUnlock()
		sort.Strings(names)
		list := htmltemplate.Must(htmltemplate.New("list").Parse(
			`<!doctype html><title>Mail previews</title><h1>Mail previews</h1><ul>{{range .}}<li><a href="/_mail/{{.}}">{{.}}</a></li>{{end}}</ul>`))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = list.Execute(w, names)
	})
	r.Get("/{name}", func(w http.ResponseWriter, req *http.Request) {
		if !g.Debug {
			http.NotFound(w, req)
			return
		}
		p := g.previews()
		p.mu.RLock()
		sample, ok := p.samples[chi.URLParam(req, "name")]
		p.mu.RUnlock()
		if !ok {
			http.NotFound(w, req)
			return
		}
		msg, err := g.RenderMail(req.Context(), sample(req.Context()))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(msg.HTML))
	})
	return r
}
