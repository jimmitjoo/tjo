package email

import (
	"bufio"
	"context"
	"net"
	netmail "net/mail"
	"strings"
	"sync"
	"testing"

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
}

func newFakeSMTP(t *testing.T) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeSMTP{ln: ln}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.serve(c)
			}()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		s.wg.Wait()
	})
	return s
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
