package redact_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/redact"
)

func TestSensitiveKeysAreRedactedWhole(t *testing.T) {
	r := redact.New(redact.Options{Keys: []string{"iban"}})
	for _, key := range []string{"password", "Password", "user.password", "api_key", "API-Key", "apiKey", "authorization",
		"card_number", "cardNumber", "cvc", "personnummer", "token", "refresh_token", "client_secret", "iban", "set-cookie",
		"access_token", "csrf_token", "password_hash", "set_cookie", "X-API-Key", "apikey", "cardnumber"} {
		if got := r.Value(key, "hunter2"); got != redact.Redacted {
			t.Errorf("%s = %v, want %q", key, got, redact.Redacted)
		}
	}
	if got := r.Value("password", 12345); got != redact.Redacted {
		t.Errorf("a non-string password = %v", got)
	}
	for _, key := range []string{"user", "order_id", "tokens_used", "path", "passage", "company", "expand", "session", "spinner", "panel", "secretary_name"} {
		if got := r.Value(key, "plain"); got != "plain" {
			t.Errorf("%s = %v, want it kept", key, got)
		}
	}
}

func TestCardNumbersAreMaskedWhereverTheyAre(t *testing.T) {
	r := redact.New(redact.Options{})
	for _, in := range []string{"4242424242424242", "4242 4242 4242 4242", "4242-4242-4242-4242", "5555555555554444", "378282246310005"} {
		got := r.String("paid with " + in + " today")
		if strings.Contains(got, in) || !strings.Contains(got, "[CARD ****") {
			t.Errorf("%q -> %q", in, got)
		}
	}
	if got := r.String("card 4242 4242 4242 4242"); !strings.Contains(got, "[CARD ****4242]") {
		t.Errorf("the last four are kept: %q", got)
	}
	// A card followed by more digits, such as an expiry year, is still one.
	for _, in := range []string{"4242424242424242 2026", "4242 4242 4242 4242 12/27", "3782 822463 10005 exp"} {
		if got := r.String(in); !strings.Contains(got, "[CARD ****") {
			t.Errorf("%q -> %q", in, got)
		}
	}
	// A longer number is not rewritten inside: no digit may touch a match.
	for _, in := range []string{"tracking 142424242424242421", "id 99424242424242424299", "x4242424242424242y"} {
		got := r.String(in)
		if in == "x4242424242424242y" {
			if got == in {
				t.Errorf("%q: letters are a boundary", in)
			}
			continue
		}
		if got != in {
			t.Errorf("%q -> %q, want it kept", in, got)
		}
	}
	// Digits that fail Luhn, such as an order number, are not a card.
	for _, in := range []string{"order 4242424242424241", "id 1234567890123456", "at 1766188800000"} {
		if got := r.String(in); got != in {
			t.Errorf("%q -> %q, want it kept", in, got)
		}
	}
}

func TestPersonnummerAreMasked(t *testing.T) {
	r := redact.New(redact.Options{})
	// 811228-9874 and 19811228-9874 are the Skatteverket example; 701063-2391
	// is a samordningsnummer (day + 60).
	for _, in := range []string{"811228-9874", "8112289874", "19811228-9874", "198112289874", "811228+9874", "701063-2391"} {
		if got := r.String("pnr " + in + "."); strings.Contains(got, in) || !strings.Contains(got, "[PERSONNUMMER]") {
			t.Errorf("%q -> %q", in, got)
		}
	}
	// A bad check digit, an impossible date (also for a samordningsnummer:
	// 30 February is day 90), digits around it, a phone number: kept.
	for _, in := range []string{"pnr 811228-9875", "pnr 811328-9874", "pnr 810290-9879", "id 1811228-98745", "tel 0701234567"} {
		if got := r.String(in); got != in {
			t.Errorf("%q -> %q, want it kept", in, got)
		}
	}
}

func TestEmailsOnlyWhenAskedFor(t *testing.T) {
	in := "sent to jane.doe@example.com"
	if got := redact.New(redact.Options{}).String(in); got != in {
		t.Errorf("default: %q", got)
	}
	got := redact.New(redact.Options{Emails: true}).String(in)
	if strings.Contains(got, "jane.doe") || !strings.Contains(got, "@example.com") {
		t.Errorf("with Emails: %q", got)
	}
}

type secretUser struct{ Name, Password string }

func (u secretUser) LogValue() slog.Value {
	return slog.GroupValue(slog.String("name", u.Name), slog.String("password", u.Password))
}

func TestHandlerRedactsAttrsGroupsErrorsAndMessage(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(redact.New(redact.Options{}).Handler(slog.NewJSONHandler(&buf, nil)))
	log.With("token", "t-123").WithGroup("req").Info("charged 4242424242424242",
		"password", "hunter2",
		"user", secretUser{"ada", "pw-456"},
		"err", errors.New("declined for 811228-9874"),
		slog.Group("card", slog.String("cvc", "123")),
		"order", "A-1")
	out := buf.String()
	for _, leak := range []string{"t-123", "hunter2", "pw-456", "4242424242424242", "811228-9874", `"123"`} {
		if strings.Contains(out, leak) {
			t.Errorf("%q leaked: %s", leak, out)
		}
	}
	for _, kept := range []string{`"order":"A-1"`, `"name":"ada"`, "[CARD ****4242]"} {
		if !strings.Contains(out, kept) {
			t.Errorf("%q missing: %s", kept, out)
		}
	}
	if !log.Enabled(context.Background(), slog.LevelInfo) {
		t.Error("the wrapper changed Enabled")
	}
}

func TestOffRedactsNothing(t *testing.T) {
	if got := redact.Off().Value("password", "x"); got != "x" {
		t.Errorf("Off: %v", got)
	}
}

// A group's name is part of the key, both from WithGroup and from
// slog.Group, so api.key and password.raw are redacted (#542 review).
func TestHandlerRedactsUnderGroupNames(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(redact.New(redact.Options{}).Handler(slog.NewJSONHandler(&buf, nil)))
	log.WithGroup("api").Info("a", "key", "sk_live_group_1")
	log.WithGroup("password").Info("b", "raw", "hunter2_group_2")
	log.Info("c", slog.Group("api", slog.String("key", "sk_live_group_3")))
	log.WithGroup("api").With("key", "sk_live_group_4").Info("d")
	log.WithGroup("api").With("x", "1").Info("f", "key", "sk_live_group_7")
	log.WithGroup("req").Info("e", slog.Group("password", slog.String("raw", "pw_group_5")), "id", "kept-6")
	out := buf.String()
	for _, leak := range []string{"sk_live_group_1", "hunter2_group_2", "sk_live_group_3", "sk_live_group_4", "pw_group_5", "sk_live_group_7"} {
		if strings.Contains(out, leak) {
			t.Errorf("%q leaked: %s", leak, out)
		}
	}
	if !strings.Contains(out, "kept-6") {
		t.Errorf("a harmless key under a group was redacted: %s", out)
	}
}

// A personnummer after another number is masked as one, not read as a card
// that keeps its last four digits.
func TestAPersonnummerAfterANumberIsNotACard(t *testing.T) {
	got := redact.New(redact.Options{}).String("order 1007 19811228-9874")
	if strings.Contains(got, "9874") || !strings.Contains(got, "[PERSONNUMMER]") {
		t.Errorf("got %q", got)
	}
}

func TestPhrasesOfAnyLengthAndJoinedInsideGroups(t *testing.T) {
	r := redact.New(redact.Options{Keys: []string{"bank_account_number"}})
	for _, key := range []string{"bank_account_number", "user.bank_account_number", "user.bankAccountNumber", "user.bankaccountnumber", "user.cardnumber", "user.CardNumber", "billing.api_key"} {
		if !r.Sensitive(key) {
			t.Errorf("%s is not sensitive", key)
		}
	}
	for _, key := range []string{"bank_name", "account_id", "number", "user.account"} {
		if r.Sensitive(key) {
			t.Errorf("%s is sensitive", key)
		}
	}
}
