package email

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	netmail "net/mail"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/config"
)

// smtpCapture is one message as a fake SMTP server received it.
type smtpCapture struct {
	MailFrom string // the envelope sender, from MAIL FROM:<...>
	Data     string // the message, headers and body
}

// fakeSMTP is a minimal SMTP server on a loopback port: enough of RFC 5321
// for go-simple-mail without TLS or AUTH, recording what it is sent. The
// MailHog tests need Docker and do not run under -short, which is how CI
// runs, so the From of an SMTP send was never checked there (#272).
type fakeSMTP struct {
	ln   net.Listener
	mu   sync.Mutex
	msgs []smtpCapture
	wg   sync.WaitGroup

	// rejectMailFrom answers MAIL FROM with 550, a send that fails after
	// the client has connected.
	rejectMailFrom bool

	open     map[net.Conn]bool // connections the client has not closed
	accepted int
}

func newFakeSMTP(t *testing.T) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeSMTP{ln: ln, open: map[net.Conn]bool{}}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.open[c] = true
			s.accepted++
			s.mu.Unlock()
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.serve(c)
				s.mu.Lock()
				delete(s.open, c)
				s.mu.Unlock()
			}()
		}
	}()
	// Close what the client left open, so a send that leaks its connection
	// fails the test (see assertClosed) instead of hanging it in Wait.
	t.Cleanup(func() {
		ln.Close()
		s.mu.Lock()
		for c := range s.open {
			c.Close()
		}
		s.mu.Unlock()
		s.wg.Wait()
	})
	return s
}

// assertClosed fails t unless the client has closed every connection it
// opened, allowing it a moment to do so.
func (s *fakeSMTP) assertClosed(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		n, accepted := len(s.open), s.accepted
		s.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("%d of %d SMTP connections left open by the client", n, accepted)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *fakeSMTP) port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *fakeSMTP) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	reply := func(line string) { c.Write([]byte(line + "\r\n")) }
	reply("220 fake ESMTP")
	var cur smtpCapture
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(verb, "EHLO"), strings.HasPrefix(verb, "HELO"):
			reply("250 fake")
		case strings.HasPrefix(verb, "MAIL FROM:"):
			from := line[len("MAIL FROM:"):]
			if i := strings.IndexByte(from, ' '); i >= 0 {
				from = from[:i] // parameters such as SIZE=
			}
			cur = smtpCapture{MailFrom: strings.Trim(from, "<>")}
			if s.rejectMailFrom {
				reply("550 sender rejected")
				continue
			}
			reply("250 OK")
		case strings.HasPrefix(verb, "RCPT TO:"):
			reply("250 OK")
		case verb == "DATA":
			reply("354 end with <CRLF>.<CRLF>")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(strings.TrimPrefix(l, "."))
			}
			cur.Data = b.String()
			s.mu.Lock()
			s.msgs = append(s.msgs, cur)
			s.mu.Unlock()
			reply("250 OK queued")
		case verb == "QUIT":
			reply("221 bye")
			return
		default:
			reply("250 OK") // RSET, NOOP
		}
	}
}

func (s *fakeSMTP) received() []smtpCapture {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]smtpCapture(nil), s.msgs...)
}

// smtpMailer is a Mail that sends to s with the given sender defaults, as
// the module builds it from MAIL_FROM_ADDRESS and MAIL_FROM_NAME.
func smtpMailer(s *fakeSMTP, from, fromName string) *Mail {
	return &Mail{
		Templates:  "./testdata/email",
		Host:       "127.0.0.1",
		Port:       s.port(),
		Encryption: "none",
		From:       from,
		FromName:   fromName,
	}
}

// TestSMTPSendsFromTheDefaultSender is #272. SendUsingAPI filled an empty
// From and FromName from MAIL_FROM_ADDRESS and MAIL_FROM_NAME, and
// SendSMTPMessage did not: a message without a From went out over SMTP with
// the null envelope sender (MAIL FROM:<>) and no From header, which servers
// refuse or file as spam. FromName never reached an SMTP From header at all.
func TestSMTPSendsFromTheDefaultSender(t *testing.T) {
	cases := []struct {
		name                   string
		defFrom, defName       string
		msgFrom, msgName       string
		wantAddr, wantName     string
		wantEncodedHeaderMatch string // a substring the raw From header must have
	}{
		{
			name:    "empty From and FromName take the defaults",
			defFrom: "shop@example.com", defName: "Kopp och Honung",
			wantAddr: "shop@example.com", wantName: "Kopp och Honung",
		},
		{
			name:    "an explicit From and FromName are kept",
			defFrom: "shop@example.com", defName: "Kopp och Honung",
			msgFrom: "orders@example.com", msgName: "Orders",
			wantAddr: "orders@example.com", wantName: "Orders",
		},
		{
			name:    "an explicit From without a name takes the default name, as the API path does",
			defFrom: "shop@example.com", defName: "Kopp och Honung",
			msgFrom:  "orders@example.com",
			wantAddr: "orders@example.com", wantName: "Kopp och Honung",
		},
		{
			name:    "a non-ASCII name is encoded as an RFC 2047 encoded-word",
			defFrom: "asa@example.com", defName: "Åsa Öberg",
			wantAddr: "asa@example.com", wantName: "Åsa Öberg",
			wantEncodedHeaderMatch: "=?utf-8?q?",
		},
		{
			name:    "a From in name-addr form is split into address and name",
			defFrom: "shop@example.com", defName: "Kopp och Honung",
			msgFrom:  "Orders <orders@example.com>",
			wantAddr: "orders@example.com", wantName: "Orders",
		},
		{
			name:     "MAIL_FROM_ADDRESS in name-addr form",
			defFrom:  "Kopp och Honung <shop@example.com>",
			wantAddr: "shop@example.com", wantName: "Kopp och Honung",
		},
		{
			name:    "an explicit FromName beats the name in a name-addr From",
			defFrom: "shop@example.com",
			msgFrom: "Shop <orders@example.com>", msgName: "Orders",
			wantAddr: "orders@example.com", wantName: "Orders",
		},
		{
			name:    "a name in a name-addr From beats MAIL_FROM_NAME",
			defFrom: "shop@example.com", defName: "Kopp och Honung",
			msgFrom:  "Orders <orders@example.com>",
			wantAddr: "orders@example.com", wantName: "Orders",
		},
		{
			name:     "a colon in a quoted name is not a group",
			defFrom:  "shop@example.com",
			msgFrom:  `"Shop: Orders" <orders@example.com>`,
			wantAddr: "orders@example.com", wantName: "Shop: Orders",
		},
		{
			name:    "a colon in a comment is not a group",
			defFrom: "shop@example.com", defName: "Kopp och Honung",
			msgFrom:  "orders@example.com (Shop: Orders)",
			wantAddr: "orders@example.com", wantName: "Shop: Orders",
		},
		{
			name:    "a name with specials is quoted",
			defFrom: "shop@example.com", defName: `Kopp, "Honung" & Co`,
			wantAddr: "shop@example.com", wantName: `Kopp, "Honung" & Co`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeSMTP(t)
			m := smtpMailer(srv, tc.defFrom, tc.defName)
			err := m.Send(Message{
				From: tc.msgFrom, FromName: tc.msgName,
				To: "customer@example.com", Subject: "Kvitto",
				HTML: "<p>Tack</p>", Text: "Tack",
			})
			if err != nil {
				t.Fatalf("Send: %v", err)
			}
			srv.assertClosed(t)
			got := srv.received()
			if len(got) != 1 {
				t.Fatalf("the server received %d messages, want 1", len(got))
			}
			if got[0].MailFrom != tc.wantAddr {
				t.Errorf("envelope MAIL FROM:<%s>, want <%s>", got[0].MailFrom, tc.wantAddr)
			}
			parsed, err := netmail.ReadMessage(strings.NewReader(got[0].Data))
			if err != nil {
				t.Fatalf("the message does not parse: %v\n%s", err, got[0].Data)
			}
			raw := parsed.Header.Get("From")
			if raw == "" {
				t.Fatalf("no From header:\n%s", got[0].Data)
			}
			for _, r := range raw {
				if r > 127 {
					t.Errorf("From header %q has raw non-ASCII: it must be encoded", raw)
					break
				}
			}
			if tc.wantEncodedHeaderMatch != "" && !strings.Contains(strings.ToLower(raw), tc.wantEncodedHeaderMatch) {
				t.Errorf("From header %q, want an encoded-word (%s)", raw, tc.wantEncodedHeaderMatch)
			}
			addr, err := netmail.ParseAddress(raw)
			if err != nil {
				t.Fatalf("From header %q does not parse: %v", raw, err)
			}
			if addr.Address != tc.wantAddr || addr.Name != tc.wantName {
				t.Errorf("From header is %q <%s>, want %q <%s> (raw %q)", addr.Name, addr.Address, tc.wantName, tc.wantAddr, raw)
			}
		})
	}
}

// With no From on the message and none configured, Send says so instead of
// handing the server the null sender, which reads as a bounce.
func TestSendWithoutAnySenderFails(t *testing.T) {
	srv := newFakeSMTP(t)
	m := smtpMailer(srv, "", "")
	err := m.Send(Message{To: "customer@example.com", Subject: "Kvitto", HTML: "<p>Tack</p>"})
	if err == nil || !strings.Contains(err.Error(), "MAIL_FROM_ADDRESS") {
		t.Errorf("Send = %v, want an error naming MAIL_FROM_ADDRESS", err)
	}
	if got := srv.received(); len(got) != 0 {
		t.Errorf("the server received %d messages from the null sender", len(got))
	}
}

// The same through the path an application's mail takes: the module, set up
// from the application's MAIL_* and SMTP_* configuration, is
// app.Background.Mail, which app.SendMail calls.
func TestTheModuleSendsFromMailFromAddressOverSMTP(t *testing.T) {
	srv := newFakeSMTP(t)
	m := &Module{config: &Config{}}
	app := &tjo.Tjo{
		RootPath:   t.TempDir(),
		Background: &tjo.BackgroundService{},
		Config: &config.Config{Mail: config.MailConfig{
			SMTPHost: "127.0.0.1", SMTPPort: srv.port(), SMTPEncryption: "none",
			FromAddress: "shop@example.com", FromName: "Åsa Öberg",
		}},
	}
	if err := m.Initialize(app); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Shutdown(context.Background()) })

	err := app.Background.Mail.Send(context.Background(), Message{
		To: "customer@example.com", Subject: "Kvitto", HTML: "<p>Tack</p>",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	got := srv.received()
	if len(got) != 1 {
		t.Fatalf("the server received %d messages, want 1", len(got))
	}
	if got[0].MailFrom != "shop@example.com" {
		t.Errorf("envelope MAIL FROM:<%s>, want <shop@example.com>", got[0].MailFrom)
	}
	parsed, err := netmail.ReadMessage(strings.NewReader(got[0].Data))
	if err != nil {
		t.Fatal(err)
	}
	addr, err := netmail.ParseAddress(parsed.Header.Get("From"))
	if err != nil || addr.Address != "shop@example.com" || addr.Name != "Åsa Öberg" {
		t.Errorf("From header %q (%v), want Åsa Öberg <shop@example.com>", parsed.Header.Get("From"), err)
	}
}

// A From is one address. On main, net/mail rejected anything else when the
// header was set; with the name formatted in front of it, a list or a line
// break went on to the envelope as a malformed MAIL FROM instead. Checked
// before connecting, so nothing reaches the server.
func TestAFromThatIsNotOneAddressIsRefused(t *testing.T) {
	for _, from := range []string{
		"a@example.com, victim@evil.test",
		"g: victim@evil.test;",
		"Shop <shop@example.com>, g: victim@evil.test;",
		"undisclosed-recipients:;",
		"a@example.com\r\nRCPT TO:<victim@evil.test>",
		"\"a\r\nRCPT TO:<victim@evil.test>\"@example.com",
		"not an address",
	} {
		t.Run(from, func(t *testing.T) {
			srv := newFakeSMTP(t)
			m := smtpMailer(srv, "shop@example.com", "Shop")
			err := m.Send(Message{From: from, To: "customer@example.com", Subject: "Kvitto", HTML: "<p>Tack</p>"})
			if err == nil {
				t.Errorf("Send(From %q) = nil, want an error", from)
			}
			if got := srv.received(); len(got) != 0 {
				t.Errorf("the server received %d messages, MAIL FROM:<%s>", len(got), got[0].MailFrom)
			}
			srv.assertClosed(t)
		})
	}
}

// A send that fails after connecting closed nothing: the connection stayed
// open until the server timed it out, one per failed mail.
func TestAFailedSendClosesItsConnection(t *testing.T) {
	cases := []struct {
		name   string
		reject bool
		msg    Message
	}{
		{name: "no recipient", msg: Message{To: "", Subject: "K", HTML: "<p>x</p>"}},
		{name: "an invalid recipient", msg: Message{To: "not an address", Subject: "K", HTML: "<p>x</p>"}},
		{name: "a missing attachment", msg: Message{To: "c@example.com", Subject: "K", HTML: "<p>x</p>", Attachments: []string{"testdata/does-not-exist.pdf"}}},
		{name: "the server refuses the sender", reject: true, msg: Message{To: "c@example.com", Subject: "K", HTML: "<p>x</p>"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeSMTP(t)
			srv.rejectMailFrom = tc.reject
			m := smtpMailer(srv, "shop@example.com", "Shop")
			if err := m.Send(tc.msg); err == nil {
				t.Fatal("Send = nil, want an error")
			}
			srv.assertClosed(t)
		})
	}
}

// The API path starts with withSender too. SparkPost is the go-mail driver
// whose URL can be pointed at a test server (mailgun and sendgrid call their
// own hosts), so it stands in for the three: each is configured with the
// From and FromName that withSender returns.
func TestTheAPIPathSendsFromTheDefaultSender(t *testing.T) {
	cases := []struct {
		name               string
		msgFrom, msgName   string
		wantAddr, wantName string
	}{
		{name: "empty From and FromName take the defaults", wantAddr: "shop@example.com", wantName: "Kopp och Honung"},
		{name: "an explicit From and FromName are kept", msgFrom: "orders@example.com", msgName: "Orders", wantAddr: "orders@example.com", wantName: "Orders"},
		{name: "a From in name-addr form is split", msgFrom: "Orders <orders@example.com>", wantAddr: "orders@example.com", wantName: "Orders"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu   sync.Mutex
				from struct{ Email, Name string }
				hits int
			)
			api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Content struct {
						From struct {
							Email string `json:"email"`
							Name  string `json:"name"`
						} `json:"from"`
					} `json:"content"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("the API got a body that is not JSON: %v", err)
				}
				mu.Lock()
				from.Email, from.Name = body.Content.From.Email, body.Content.From.Name
				hits++
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"results":{"total_rejected_recipients":0,"total_accepted_recipients":1,"id":"1"}}`)
			}))
			defer api.Close()
			// gosparkpost insists on https and posts with http.DefaultClient,
			// so that client trusts the test server for the length of the
			// test. Nothing in this package runs in parallel.
			saved := http.DefaultClient.Transport
			http.DefaultClient.Transport = api.Client().Transport
			defer func() { http.DefaultClient.Transport = saved }()

			m := &Mail{
				Templates: "./testdata/email",
				From:      "shop@example.com", FromName: "Kopp och Honung",
				API: "sparkpost", APIKey: "test-key", APIUrl: api.URL,
			}
			err := m.Send(Message{From: tc.msgFrom, FromName: tc.msgName, To: "customer@example.com", Subject: "Kvitto", HTML: "<p>Tack</p>", Text: "Tack"})
			if err != nil {
				t.Fatalf("Send: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if hits != 1 {
				t.Fatalf("the API was called %d times, want 1", hits)
			}
			if from.Email != tc.wantAddr || from.Name != tc.wantName {
				t.Errorf("the API was sent From %q <%s>, want %q <%s>", from.Name, from.Email, tc.wantName, tc.wantAddr)
			}
		})
	}
}
