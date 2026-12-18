package email

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apimail "github.com/ainsleyclark/go-mail"
)

func TestMail_SendSMTPMessage(t *testing.T) {
	requiresMailServer(t)

	msg := Message{
		From:        "test@test.com",
		FromName:    "Test",
		To:          "to@test.com",
		Subject:     "Test",
		Template:    "test",
		Attachments: []string{"testdata/email/test.plain.tmpl"},
	}

	err := mailer.SendSMTPMessage(msg)
	if err != nil {
		t.Error(err)
	}
}

func TestMail_SendUsingChan(t *testing.T) {
	requiresMailServer(t)

	msg := Message{
		From:        "test@test.com",
		FromName:    "Test",
		To:          "to@test.com",
		Subject:     "Test",
		Template:    "test",
		Attachments: []string{"testdata/email/test.plain.tmpl"},
	}

	mailer.Jobs <- msg
	result := <-mailer.Results
	if !result.Success {
		t.Error(result.Error)
	}

	msg.To = "not_a_valid_email"
	mailer.Jobs <- msg
	result = <-mailer.Results
	if result.Success {
		t.Error("no error received with invalid To address")
	}
}

func TestMail_SendUsingAPI(t *testing.T) {
	msg := Message{
		To:          "to@test.com",
		Subject:     "Test",
		Template:    "test",
		Attachments: []string{"testdata/email/test.plain.tmpl"},
	}

	mailer.API = "non_existent_api"
	mailer.APIKey = "no_valid_api_key"
	mailer.APIUrl = "https://www.fakeurl.com"

	err := mailer.SendUsingAPI(msg, "unknown_api")
	if err == nil {
		t.Error("no error received with invalid API")
	}

	mailer.API = ""
	mailer.APIKey = ""
	mailer.APIUrl = ""
}

func TestMail_BuildHTMLMessage(t *testing.T) {
	msg := Message{
		From:        "test@test.com",
		FromName:    "Test",
		To:          "to@test.com",
		Subject:     "Test",
		Template:    "test",
		Attachments: []string{"testdata/email/test.plain.tmpl"},
	}

	_, err := mailer.buildHTMLMessage(msg)
	if err != nil {
		t.Error(err)
	}
}

func TestMail_BuildPlainTextMessage(t *testing.T) {
	msg := Message{
		From:        "test@test.com",
		FromName:    "Test",
		To:          "to@test.com",
		Subject:     "Test",
		Template:    "test",
		Attachments: []string{"testdata/email/test.plain.tmpl"},
	}

	_, err := mailer.buildPlainTextMessage(msg)
	if err != nil {
		t.Error(err)
	}
}

func TestMail_send(t *testing.T) {
	requiresMailServer(t)

	msg := Message{
		From:        "test@test.com",
		FromName:    "Test",
		To:          "to@test.com",
		Subject:     "Test",
		Template:    "test",
		Attachments: []string{"testdata/email/test.plain.tmpl"},
	}

	err := mailer.Send(msg)
	if err != nil {
		t.Error(err)
	}

	mailer.API = "non_existent_api"
	mailer.APIKey = "no_valid_api_key"
	mailer.APIUrl = "https://www.fakeurl.com"

	err = mailer.Send(msg)
	if err == nil {
		t.Error("no error received with invalid API credentials")
	}

	mailer.API = ""
	mailer.APIKey = ""
	mailer.APIUrl = ""
}

func TestMail_ChooseAPI(t *testing.T) {
	msg := Message{
		From:        "test@test.com",
		FromName:    "Test",
		To:          "to@test.com",
		Subject:     "Test",
		Template:    "test",
		Attachments: []string{"testdata/email/test.plain.tmpl"},
	}

	mailer.API = "non_existent_api"

	err := mailer.ChooseAPI(msg)
	if err == nil {
		t.Error("no error received with invalid API")
	}
}

// TestListenForMailStopsOnClose covers issue #12. A bare `msg := <-m.Jobs`
// receives the zero value from a closed channel forever, so closing Jobs --
// which is exactly how Module.Shutdown stops this goroutine -- spun at full
// tilt instead of returning. Measured over 3.4 million send attempts in four
// seconds before the fix.
func TestListenForMailStopsOnClose(t *testing.T) {
	m := &Mail{
		Templates: "./testdata/email",
		Jobs:      make(chan Message, 1),
		Results:   make(chan Result, 100),
	}

	done := make(chan struct{})
	go func() {
		m.ListenForMail()
		close(done)
	}()

	close(m.Jobs)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ListenForMail did not return after Jobs was closed")
	}

	// A spinning loop would have stuffed the Results buffer with failures for
	// the zero-value message it kept receiving.
	if n := len(m.Results); n > 0 {
		t.Errorf("ListenForMail produced %d results from a closed channel", n)
	}
}

// A name is user input. Rendered with text/template it went into the HTML
// mail as markup, so a sign-up named <img src=x onerror=...> put that tag in
// the welcome mail. The HTML part is escaped like any page.
func TestTheHTMLPartEscapesItsData(t *testing.T) {
	msg := Message{Template: "test", Data: map[string]string{
		"Name":    `<img src=x onerror="alert(1)">`,
		"Message": `<a href="https://evil.example">click</a>`,
	}}
	html, err := mailer.buildHTMLMessage(msg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(html, "<img") || strings.Contains(html, `<a href="https://evil`) {
		t.Fatalf("user data was rendered as markup:\n%s", html)
	}
}

// A message rendered by app.SendMail carries its bodies; the module sends them
// as they are (the HTML still gets its CSS inlined) and reads no template.
func TestPrerenderedBodiesAreSentAsTheyAre(t *testing.T) {
	msg := Message{Template: "does-not-exist", HTML: "<p style=\"color:red\">Hi</p>", Text: "Hi"}
	html, err := mailer.buildHTMLMessage(msg)
	if err != nil || !strings.Contains(html, "Hi") {
		t.Fatalf("html = %q, err = %v", html, err)
	}
	text, err := mailer.buildPlainTextMessage(msg)
	if err != nil || text != "Hi" {
		t.Fatalf("text = %q, err = %v", text, err)
	}
}

// Issue #224: the API drivers (mailgun, sparkpost, sendgrid) sent mail
// without its attachments, because they were added to a copy of the
// transmission.
func TestAPIAttachmentsReachTheTransmission(t *testing.T) {
	f := filepath.Join(t.TempDir(), "invoice.pdf")
	if err := os.WriteFile(f, []byte("%PDF-1.7"), 0o600); err != nil {
		t.Fatal(err)
	}
	tx := &apimail.Transmission{}
	if err := (&Mail{}).addAPIAttachments(Message{Attachments: []string{f}}, tx); err != nil {
		t.Fatal(err)
	}
	if len(tx.Attachments) != 1 || tx.Attachments[0].Filename != "invoice.pdf" || string(tx.Attachments[0].Bytes) != "%PDF-1.7" {
		t.Fatalf("attachments = %+v", tx.Attachments)
	}
}
