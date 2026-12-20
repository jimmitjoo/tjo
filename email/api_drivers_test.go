package email

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	netmail "net/mail"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo"
)

type redirectTransport struct {
	srv   *url.URL
	mu    sync.Mutex
	hosts []string
	paths []string
}

func (r *redirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.hosts = append(r.hosts, req.URL.Host)
	r.paths = append(r.paths, req.URL.Path)
	r.mu.Unlock()
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host = r.srv.Scheme, r.srv.Host
	out.Host = r.srv.Host
	return (&http.Transport{}).RoundTrip(out)
}

func (r *redirectTransport) seenHosts() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.hosts...)
}

func (r *redirectTransport) seenPaths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.paths...)
}

func stubTransport(t *testing.T, h http.Handler) (*httptest.Server, *redirectTransport) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	rt := &redirectTransport{srv: u}
	old := http.DefaultTransport
	http.DefaultTransport = rt
	t.Cleanup(func() { http.DefaultTransport = old })
	return srv, rt
}

// #383: A provider that accepts the connection and never answers must not hold
// Module.Send past its context deadline, and because the request was already
// written, the returned error wraps both ErrOutcomeUnknown and DeadlineExceeded.
func TestSendGridAndSparkPostHonourContextDeadline(t *testing.T) {
	for _, tc := range []struct {
		provider string
		apiURL   string
	}{
		{"sendgrid", "https://api.sendgrid.com"},
		{"sparkpost", "https://api.sparkpost.com"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			gotReq := make(chan struct{}, 1)
			release := make(chan struct{})

			stubTransport(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				select {
				case gotReq <- struct{}{}:
				default:
				}
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}))
			// Registered after stubTransport so LIFO closes release before srv.Close().
			t.Cleanup(func() { close(release) })

			mod := &Module{
				Mail: &Mail{
					Domain:   "mg.example.com",
					From:     "shop@example.com",
					FromName: "Shop",
					API:      tc.provider,
					APIKey:   "key-123",
					APIUrl:   tc.apiURL,
				},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()

			done := make(chan error, 1)
			go func() {
				done <- mod.Send(ctx, Message{To: "ada@example.com", Subject: "Hi", HTML: "<p>Hi</p>", Text: "Hi"})
			}()

			select {
			case err := <-done:
				if err == nil {
					t.Fatal("Send succeeded against a hanging server, want timeout error")
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("err = %v, want context.DeadlineExceeded in chain", err)
				}
				select {
				case <-gotReq:
					if !errors.Is(err, ErrOutcomeUnknown) {
						t.Errorf("request was written before timeout, err = %v, want ErrOutcomeUnknown in chain", err)
					}
				default:
				}
			case <-time.After(1500 * time.Millisecond):
				t.Fatalf("%s Send still blocked after 150ms context expired", tc.provider)
			}
		})
	}
}

// #385: Mailgun configured via Module.Initialize with an EU MAILER_URL must
// send to the EU host, not hardcode api.mailgun.net.
func TestMailgunUsesConfiguredURLFromModuleInitialize(t *testing.T) {
	_, rt := stubTransport(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"<1@mg.example.com>","message":"Queued. Thank you."}`)
	}))

	t.Setenv("MAILER_API", "mailgun")
	t.Setenv("MAILER_KEY", "key-123")
	t.Setenv("MAILER_URL", "https://api.eu.mailgun.net/v3")
	t.Setenv("MAIL_DOMAIN", "mg.example.com")
	t.Setenv("MAIL_FROM_ADDRESS", "shop@example.com")
	t.Setenv("MAIL_FROM_NAME", "Shop")

	mod := NewModule()
	app := &tjo.Tjo{RootPath: t.TempDir(), Background: &tjo.BackgroundService{}}
	if err := mod.Initialize(app); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	t.Cleanup(func() { _ = mod.Shutdown(context.Background()) })

	if err := mod.Send(context.Background(), Message{To: "ada@example.com", Subject: "Hi", HTML: "<p>Hi</p>", Text: "Hi"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	hosts := rt.seenHosts()
	paths := rt.seenPaths()
	if len(hosts) != 1 || hosts[0] != "api.eu.mailgun.net" {
		t.Fatalf("Mailgun sent to %v, want [api.eu.mailgun.net]", hosts)
	}
	if len(paths) != 1 || paths[0] != "/v3/mg.example.com/messages" {
		t.Fatalf("Mailgun path = %v, want [/v3/mg.example.com/messages]", paths)
	}
}

func TestNormalizeAPIURLTable(t *testing.T) {
	valid := []struct {
		name     string
		provider string
		rawURL   string
		domain   string
		want     string
	}{
		{"sendgrid us base", "sendgrid", "https://api.sendgrid.com", "", "https://api.sendgrid.com/v3/mail/send"},
		{"sendgrid us trailing slash", "sendgrid", "https://api.sendgrid.com/", "", "https://api.sendgrid.com/v3/mail/send"},
		{"sendgrid us v3", "sendgrid", "https://api.sendgrid.com/v3", "", "https://api.sendgrid.com/v3/mail/send"},
		{"sendgrid us full", "sendgrid", "https://api.sendgrid.com/v3/mail/send", "", "https://api.sendgrid.com/v3/mail/send"},
		{"sendgrid eu base", "sendgrid", "https://api.eu.sendgrid.com", "", "https://api.eu.sendgrid.com/v3/mail/send"},
		{"sendgrid loopback http", "sendgrid", "http://127.0.0.1:8080", "", "http://127.0.0.1:8080/v3/mail/send"},

		{"sparkpost us base", "sparkpost", "https://api.sparkpost.com", "", "https://api.sparkpost.com/api/v1/transmissions"},
		{"sparkpost us v1", "sparkpost", "https://api.sparkpost.com/api/v1", "", "https://api.sparkpost.com/api/v1/transmissions"},
		{"sparkpost us full", "sparkpost", "https://api.sparkpost.com/api/v1/transmissions", "", "https://api.sparkpost.com/api/v1/transmissions"},
		{"sparkpost eu v1", "sparkpost", "https://api.eu.sparkpost.com/api/v1/", "", "https://api.eu.sparkpost.com/api/v1/transmissions"},
		{"sparkpost localhost http", "sparkpost", "http://localhost:9999/api/v1", "", "http://localhost:9999/api/v1/transmissions"},

		{"mailgun us v3", "mailgun", "https://api.mailgun.net/v3", "mg.example.com", "https://api.mailgun.net/v3/mg.example.com/messages"},
		{"mailgun us base", "mailgun", "https://api.mailgun.net", "mg.example.com", "https://api.mailgun.net/v3/mg.example.com/messages"},
		{"mailgun eu v3", "mailgun", "https://api.eu.mailgun.net/v3/", "mg.example.com", "https://api.eu.mailgun.net/v3/mg.example.com/messages"},
		{"mailgun ipv6 loopback", "mailgun", "http://[::1]:8080/v3", "mg.example.com", "http://[::1]:8080/v3/mg.example.com/messages"},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			got, err := normalizeAPIURL(tc.provider, tc.rawURL, tc.domain)
			if err != nil {
				t.Fatalf("normalizeAPIURL(%q, %q, %q) unexpected error: %v", tc.provider, tc.rawURL, tc.domain, err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}

	invalid := []struct {
		name     string
		provider string
		rawURL   string
		domain   string
	}{
		{"empty url", "sendgrid", "", ""},
		{"placeholder text", "sendgrid", "placeholder", ""},
		{"non-loopback http", "sendgrid", "http://api.sendgrid.com", ""},
		{"ftp scheme", "sendgrid", "ftp://api.sendgrid.com", ""},
		{"userinfo in url", "mailgun", "https://api:secret@api.mailgun.net/v3", "mg.example.com"},
		{"query string", "sendgrid", "https://api.sendgrid.com/v3?x=1", ""},
		{"fragment", "sparkpost", "https://api.sparkpost.com#frag", ""},
		{"sendgrid unknown path", "sendgrid", "https://api.sendgrid.com/v2/send", ""},
		{"sparkpost unknown path", "sparkpost", "https://api.sparkpost.com/v2", ""},
		{"mailgun unknown path", "mailgun", "https://api.mailgun.net/v4", "mg.example.com"},
		{"mailgun missing domain", "mailgun", "https://api.eu.mailgun.net/v3", ""},
		{"unknown provider", "postmark", "https://api.postmarkapp.com", ""},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			got, err := normalizeAPIURL(tc.provider, tc.rawURL, tc.domain)
			if err == nil {
				t.Fatalf("normalizeAPIURL(%q, %q, %q) = %q, want error", tc.provider, tc.rawURL, tc.domain, got)
			}
		})
	}
}

func TestModuleInitializeRejectsInvalidAPIURLAndTimeout(t *testing.T) {
	t.Run("placeholder sendgrid MAILER_URL refused at startup", func(t *testing.T) {
		t.Setenv("MAILER_API", "sendgrid")
		t.Setenv("MAILER_KEY", "SG.key")
		t.Setenv("MAILER_URL", "true")
		mod := NewModule()
		app := &tjo.Tjo{RootPath: t.TempDir(), Background: &tjo.BackgroundService{}}
		err := mod.Initialize(app)
		if err == nil {
			_ = mod.Shutdown(context.Background())
			t.Fatal("Initialize accepted invalid MAILER_URL, want startup error")
		}
		if !strings.Contains(err.Error(), "https://api.sendgrid.com") {
			t.Errorf("startup error %q should list accepted sendgrid URL forms", err.Error())
		}
	})

	t.Run("invalid MAILER_TIMEOUT refused at startup", func(t *testing.T) {
		t.Setenv("MAILER_TIMEOUT", "not-a-duration")
		mod := NewModule()
		app := &tjo.Tjo{RootPath: t.TempDir(), Background: &tjo.BackgroundService{}}
		if err := mod.Initialize(app); err == nil {
			_ = mod.Shutdown(context.Background())
			t.Fatal("Initialize accepted invalid MAILER_TIMEOUT, want startup error")
		}
	})

	t.Run("valid MAILER_TIMEOUT applied", func(t *testing.T) {
		t.Setenv("MAILER_TIMEOUT", "25s")
		mod := NewModule()
		app := &tjo.Tjo{RootPath: t.TempDir(), Background: &tjo.BackgroundService{}}
		if err := mod.Initialize(app); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		t.Cleanup(func() { _ = mod.Shutdown(context.Background()) })
		if mod.Mail.Timeout != 25*time.Second {
			t.Errorf("Mail.Timeout = %v, want 25s", mod.Mail.Timeout)
		}
	})
}

// Strict fakes check method, path, auth header, absence of Idempotency-Key,
// message fields, and attachment bytes for all three providers.
func TestAPIStrictProviderFakes(t *testing.T) {
	attPath := filepath.Join(t.TempDir(), "invoice.pdf")
	if err := os.WriteFile(attPath, []byte("%PDF-1.7 invoice"), 0o600); err != nil {
		t.Fatal(err)
	}
	msg := Message{
		To:          "Ada Lovelace <ada@example.com>",
		Subject:     "Order #42",
		HTML:        "<p>Thanks</p>",
		Text:        "Thanks",
		Attachments: []string{attPath},
	}

	t.Run("sendgrid", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.Method != http.MethodPost || r.URL.Path != "/v3/mail/send" {
				t.Errorf("request = %s %s, want POST /v3/mail/send", r.Method, r.URL.Path)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer SG.test-key" {
				t.Errorf("Authorization = %q, want Bearer SG.test-key", got)
			}
			if got := r.Header.Get("Idempotency-Key"); got != "" {
				t.Errorf("Idempotency-Key = %q, must never be set on mail APIs", got)
			}
			var body struct {
				Personalizations []struct {
					To []struct{ Email, Name string } `json:"to"`
				} `json:"personalizations"`
				From    struct{ Email, Name string } `json:"from"`
				Subject string                       `json:"subject"`
				Content []struct {
					Type  string `json:"type"`
					Value string `json:"value"`
				} `json:"content"`
				Attachments []struct {
					Content     string `json:"content"`
					Type        string `json:"type"`
					Filename    string `json:"filename"`
					Disposition string `json:"disposition"`
				} `json:"attachments"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode sendgrid body: %v", err)
			}
			if body.From.Email != "shop@example.com" || body.From.Name != "Shop" {
				t.Errorf("from = %+v", body.From)
			}
			if len(body.Personalizations) != 1 || len(body.Personalizations[0].To) != 1 ||
				body.Personalizations[0].To[0].Email != "ada@example.com" ||
				body.Personalizations[0].To[0].Name != "Ada Lovelace" {
				t.Errorf("personalizations = %+v", body.Personalizations)
			}
			if len(body.Content) != 2 || body.Content[0].Type != "text/plain" || body.Content[1].Type != "text/html" {
				t.Errorf("content order/types = %+v, want text/plain before text/html", body.Content)
			}
			if len(body.Attachments) != 1 || body.Attachments[0].Filename != "invoice.pdf" || body.Attachments[0].Disposition != "attachment" {
				t.Fatalf("attachments = %+v", body.Attachments)
			}
			raw, err := base64.StdEncoding.DecodeString(body.Attachments[0].Content)
			if err != nil || string(raw) != "%PDF-1.7 invoice" {
				t.Errorf("attachment content = %q (err=%v)", string(raw), err)
			}
			w.WriteHeader(http.StatusAccepted)
		}))
		defer srv.Close()

		m := &Mail{From: "shop@example.com", FromName: "Shop", API: "sendgrid", APIKey: "SG.test-key", APIUrl: srv.URL}
		if err := m.SendContext(context.Background(), msg); err != nil {
			t.Fatalf("sendgrid SendContext: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
	})

	t.Run("sparkpost", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.Method != http.MethodPost || r.URL.Path != "/api/v1/transmissions" {
				t.Errorf("request = %s %s, want POST /api/v1/transmissions", r.Method, r.URL.Path)
			}
			if got := r.Header.Get("Authorization"); got != "sp-secret-key" {
				t.Errorf("Authorization = %q, want raw sp-secret-key", got)
			}
			if got := r.Header.Get("Idempotency-Key"); got != "" {
				t.Errorf("Idempotency-Key = %q, must never be set on mail APIs", got)
			}
			var body struct {
				Recipients []struct {
					Address struct{ Email, Name string } `json:"address"`
				} `json:"recipients"`
				Content struct {
					From        struct{ Email, Name string } `json:"from"`
					Subject     string                       `json:"subject"`
					HTML        string                       `json:"html"`
					Text        string                       `json:"text"`
					Attachments []struct {
						Type string `json:"type"`
						Name string `json:"name"`
						Data string `json:"data"`
					} `json:"attachments"`
				} `json:"content"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode sparkpost body: %v", err)
			}
			if len(body.Recipients) != 1 || body.Recipients[0].Address.Email != "ada@example.com" || body.Recipients[0].Address.Name != "Ada Lovelace" {
				t.Errorf("recipients = %+v", body.Recipients)
			}
			if body.Content.From.Email != "shop@example.com" || body.Content.From.Name != "Shop" {
				t.Errorf("from = %+v", body.Content.From)
			}
			if len(body.Content.Attachments) != 1 || body.Content.Attachments[0].Name != "invoice.pdf" {
				t.Fatalf("attachments = %+v", body.Content.Attachments)
			}
			raw, err := base64.StdEncoding.DecodeString(body.Content.Attachments[0].Data)
			if err != nil || string(raw) != "%PDF-1.7 invoice" {
				t.Errorf("attachment data = %q (err=%v)", string(raw), err)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":{"total_rejected_recipients":0,"total_accepted_recipients":1,"id":"sp-1"}}`)
		}))
		defer srv.Close()

		m := &Mail{From: "shop@example.com", FromName: "Shop", API: "sparkpost", APIKey: "sp-secret-key", APIUrl: srv.URL}
		if err := m.SendContext(context.Background(), msg); err != nil {
			t.Fatalf("sparkpost SendContext: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
	})

	t.Run("mailgun", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.Method != http.MethodPost || r.URL.Path != "/v3/mg.example.com/messages" {
				t.Errorf("request = %s %s, want POST /v3/mg.example.com/messages", r.Method, r.URL.Path)
			}
			user, pass, ok := r.BasicAuth()
			if !ok || user != "api" || pass != "mg-secret-key" {
				t.Errorf("BasicAuth = (%q, %q, %v), want (api, mg-secret-key, true)", user, pass, ok)
			}
			if got := r.Header.Get("Idempotency-Key"); got != "" {
				t.Errorf("Idempotency-Key = %q, must never be set on mail APIs", got)
			}
			_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil {
				t.Fatalf("Content-Type: %v", err)
			}
			mr := multipart.NewReader(r.Body, params["boundary"])
			fields := map[string]string{}
			var attName string
			var attBytes []byte
			for {
				p, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				b, _ := io.ReadAll(p)
				if p.FormName() == "attachment" {
					attName = p.FileName()
					attBytes = b
				} else {
					fields[p.FormName()] = string(b)
				}
			}
			addr, err := netmail.ParseAddress(fields["from"])
			if err != nil || addr.Address != "shop@example.com" || addr.Name != "Shop" {
				t.Errorf("from = %q (err=%v)", fields["from"], err)
			}
			toParsed, err := netmail.ParseAddress(fields["to"])
			if err != nil || toParsed.Address != "ada@example.com" || toParsed.Name != "Ada Lovelace" {
				t.Errorf("to = %q (err=%v)", fields["to"], err)
			}
			if fields["subject"] != "Order #42" || fields["text"] != "Thanks" {
				t.Errorf("fields = %+v", fields)
			}
			if attName != "invoice.pdf" || string(attBytes) != "%PDF-1.7 invoice" {
				t.Errorf("attachment = (%q, %q)", attName, string(attBytes))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"<1@mg.example.com>","message":"Queued. Thank you."}`)
		}))
		defer srv.Close()

		m := &Mail{Domain: "mg.example.com", From: "shop@example.com", FromName: "Shop", API: "mailgun", APIKey: "mg-secret-key", APIUrl: srv.URL + "/v3"}
		if err := m.SendContext(context.Background(), msg); err != nil {
			t.Fatalf("mailgun SendContext: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
	})
}

// Assert exactly one HTTP request on 500, 429, and a connection dropped after
// reading the request body (which must wrap ErrOutcomeUnknown).
func TestAPINeverRetriesPOST(t *testing.T) {
	for _, provider := range []string{"sendgrid", "sparkpost", "mailgun"} {
		t.Run(provider+"/500", func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"error":"upstream"}`)
			}))
			defer srv.Close()

			m := &Mail{Domain: "mg.example.com", From: "shop@example.com", FromName: "Shop", API: provider, APIKey: "k-secret", APIUrl: srv.URL}
			err := m.SendContext(context.Background(), Message{To: "ada@example.com", Subject: "Hi", HTML: "<p>Hi</p>", Text: "Hi"})
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != 500 || !apiErr.Retryable() {
				t.Fatalf("err = %v, want retryable 500 *APIError", err)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("500 caused %d requests, want exactly 1", got)
			}
		})

		t.Run(provider+"/429", func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("Retry-After", "12")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":"slow down"}`)
			}))
			defer srv.Close()

			m := &Mail{Domain: "mg.example.com", From: "shop@example.com", FromName: "Shop", API: provider, APIKey: "k-secret", APIUrl: srv.URL}
			err := m.SendContext(context.Background(), Message{To: "ada@example.com", Subject: "Hi", HTML: "<p>Hi</p>", Text: "Hi"})
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != 429 || !apiErr.Retryable() || apiErr.RetryAfter != 12*time.Second {
				t.Fatalf("err = %v, want 429 *APIError with RetryAfter=12s", err)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("429 caused %d requests, want exactly 1", got)
			}
		})

		t.Run(provider+"/dropped_after_write", func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = io.ReadAll(r.Body)
				c, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Errorf("hijack: %v", err)
					return
				}
				_ = c.Close()
			}))
			defer srv.Close()

			m := &Mail{Domain: "mg.example.com", From: "shop@example.com", FromName: "Shop", API: provider, APIKey: "k-secret", APIUrl: srv.URL}
			err := m.SendContext(context.Background(), Message{To: "ada@example.com", Subject: "Hi", HTML: "<p>Hi</p>", Text: "Hi"})
			if !errors.Is(err, ErrOutcomeUnknown) {
				t.Fatalf("dropped connection after write returned %v, want ErrOutcomeUnknown", err)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("dropped connection caused %d requests, want exactly 1", got)
			}
		})
	}
}

// A misconfigured proxy or verbose provider that echoes the entire request
// (headers including Authorization and body including recipient, whether bare
// or with a display name) in a 400 must never leak the API key, recipient
// address, or recipient display name into APIError or logs.
func TestAPIErrorRedactsKeyAndRecipient(t *testing.T) {
	const (
		secretKey     = "SG.super-secret-api-key-999"
		recipientAddr = "Ada.Private@Example.com"
		recipientName = "Ada Private"
	)
	basicToken := base64.StdEncoding.EncodeToString([]byte("api:" + secretKey))

	recipientCases := []struct {
		label       string
		to          string
		mustNotLeak []string
	}{
		{
			label:       "bare",
			to:          recipientAddr,
			mustNotLeak: []string{secretKey, basicToken, recipientAddr},
		},
		{
			label:       "display-name",
			to:          recipientName + " <" + recipientAddr + ">",
			mustNotLeak: []string{secretKey, basicToken, recipientAddr, recipientName},
		},
		{
			label: "json-escaped-name",
			to:    "Ada & Co <" + recipientAddr + ">",
			mustNotLeak: []string{
				secretKey, basicToken, recipientAddr,
				"Ada & Co", `Ada \u0026 Co`, `Ada \\u0026 Co`,
			},
		},
		{
			label: "non-ascii-q-encoded-name",
			to:    "Åsa Öberg <" + recipientAddr + ">",
			mustNotLeak: []string{
				secretKey, basicToken, recipientAddr,
				"Åsa Öberg", mime.QEncoding.Encode("utf-8", "Åsa Öberg"),
			},
		},
	}

	for _, provider := range []string{"sendgrid", "sparkpost", "mailgun"} {
		for _, rc := range recipientCases {
			t.Run(provider+"/"+rc.label, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					reqBody, _ := io.ReadAll(r.Body)
					// JSON-encode the echoed request too, which escapes < and >
					// to \u003c and \u003e just like a real JSON error response.
					jsonEcho, _ := json.Marshal(map[string]string{
						"auth": r.Header.Get("Authorization"),
						"to":   rc.to,
						"body": string(reqBody),
					})
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write(jsonEcho)
				}))
				defer srv.Close()

				var logBuf bytes.Buffer
				prev := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
				t.Cleanup(func() { slog.SetDefault(prev) })

				m := &Mail{
					Domain:   "mg.example.com",
					From:     "shop@example.com",
					FromName: "Shop",
					API:      provider,
					APIKey:   secretKey,
					APIUrl:   srv.URL,
					Jobs:     make(chan Message, 1),
					Results:  make(chan Result, 1),
				}
				m.Jobs <- Message{To: rc.to, Subject: "Hi", HTML: "<p>Hi</p>", Text: "Hi"}
				close(m.Jobs)
				m.ListenForMail()

				res := <-m.Results
				if res.Success || res.Error == nil {
					t.Fatalf("expected error from 400 echo stub, got %+v", res)
				}
				var apiErr *APIError
				if !errors.As(res.Error, &apiErr) {
					t.Fatalf("error %v is not *APIError", res.Error)
				}
				for _, surface := range []struct {
					name string
					text string
				}{
					{"APIError.Error()", apiErr.Error()},
					{"APIError.Body", apiErr.Body},
					{"slog output", logBuf.String()},
				} {
					lower := strings.ToLower(surface.text)
					for _, leaked := range rc.mustNotLeak {
						if strings.Contains(surface.text, leaked) || strings.Contains(lower, strings.ToLower(leaked)) {
							t.Errorf("%s leaked %q: %s", surface.name, leaked, surface.text)
						}
					}
				}
			})
		}
	}
}

func TestSparkPost200RejectedRecipientIsAnError(t *testing.T) {
	t.Run("rejected recipient in 200 JSON", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":{"total_rejected_recipients":1,"total_accepted_recipients":0,"id":"sp-2"}}`)
		}))
		defer srv.Close()

		m := &Mail{From: "shop@example.com", FromName: "Shop", API: "sparkpost", APIKey: "sp-key", APIUrl: srv.URL}
		err := m.SendContext(context.Background(), Message{To: "suppressed@example.com", Subject: "Hi", HTML: "<p>Hi</p>", Text: "Hi"})
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusOK {
			t.Fatalf("SparkPost 200 with rejected recipient returned %v, want *APIError", err)
		}
	})

	t.Run("unreadable 200 JSON wraps ErrOutcomeUnknown without leaking body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":{"to":"ada@example.com"`)
		}))
		defer srv.Close()

		m := &Mail{From: "shop@example.com", FromName: "Shop", API: "sparkpost", APIKey: "sp-key", APIUrl: srv.URL}
		err := m.SendContext(context.Background(), Message{To: "ada@example.com", Subject: "Hi", HTML: "<p>Hi</p>", Text: "Hi"})
		if !errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("truncated SparkPost 200 returned %v, want ErrOutcomeUnknown", err)
		}
		if strings.Contains(err.Error(), "ada@example.com") {
			t.Errorf("error leaked raw 2xx body: %v", err)
		}
	})
}

func TestDefaultClientTimeoutBoundsUnboundedContext(t *testing.T) {
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	m := &Mail{
		From:     "shop@example.com",
		FromName: "Shop",
		API:      "sendgrid",
		APIKey:   "SG.key",
		APIUrl:   srv.URL,
		Timeout:  80 * time.Millisecond,
	}

	done := make(chan error, 1)
	go func() {
		done <- m.Send(Message{To: "ada@example.com", Subject: "Hi", HTML: "<p>Hi</p>", Text: "Hi"})
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Send with 80ms Mail.Timeout succeeded against hanging server")
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("Send with 80ms Mail.Timeout still blocked after 1.5s")
	}
}

func TestEmailLinksNoThirdPartyMailSDKs(t *testing.T) {
	cmd := exec.Command("go", "list", "-f", `{{join .Deps "\n"}}`, ".")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list deps: %v", err)
	}
	forbidden := []string{
		"github.com/ainsleyclark/go-mail",
		"github.com/sendgrid/",
		"github.com/mailgun/",
		"github.com/SparkPost/",
	}
	for _, dep := range strings.Split(string(out), "\n") {
		for _, prefix := range forbidden {
			if strings.HasPrefix(dep, prefix) {
				t.Errorf("email package links forbidden mail SDK %s", dep)
			}
		}
	}
}
