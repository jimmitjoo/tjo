package logging

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/redact"
)

// The framework's logger redacts by default, on both of its paths and on
// loggers derived with WithFields (#173).
func TestLoggerRedactsByDefault(t *testing.T) {
	var buf bytes.Buffer
	l := New(Config{Level: InfoLevel, Writer: &buf, EnableJSON: true})

	l.WithField("order", "A-1").WithFields(map[string]interface{}{"api_key": "k-1"}).
		Info("paid with 4242 4242 4242 4242", map[string]interface{}{"password": "hunter2", "note": "pnr 811228-9874"})
	slog.New(l.WithField("trace", "x").Handler()).WithGroup("user").Info("login",
		"password", "pw-2", "err", errors.New("card 5555555555554444 declined"))

	out := buf.String()
	for _, leak := range []string{"k-1", "hunter2", "4242 4242 4242 4242", "811228-9874", "pw-2", "5555555555554444"} {
		if strings.Contains(out, leak) {
			t.Errorf("%q leaked:\n%s", leak, out)
		}
	}
	for _, kept := range []string{`"order":"A-1"`, "[CARD ****4242]", "[CARD ****4444]", `"user.password":"[REDACTED]"`} {
		if !strings.Contains(out, kept) {
			t.Errorf("%q missing:\n%s", kept, out)
		}
	}
}

func TestLoggerRedactsTheUserIDWithEmails(t *testing.T) {
	var buf bytes.Buffer
	l := New(Config{Level: InfoLevel, Writer: &buf, EnableJSON: true, Redact: redact.New(redact.Options{Emails: true})})
	l.WithUserID("jane@example.com").Info("x")
	if strings.Contains(buf.String(), "jane@") {
		t.Errorf("user_id leaked: %s", buf.String())
	}
}

func TestLoggerRedactOff(t *testing.T) {
	var buf bytes.Buffer
	l := New(Config{Level: InfoLevel, Writer: &buf, EnableJSON: true, Redact: redact.Off()})
	l.WithField("x", 1).Info("m", map[string]interface{}{"password": "visible"})
	if !strings.Contains(buf.String(), "visible") {
		t.Errorf("Off redacted: %s", buf.String())
	}
}
