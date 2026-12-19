package email

import (
	"bytes"
	"errors"
	"fmt"
	htmltemplate "html/template"
	"io/ioutil"
	"log/slog"
	netmail "net/mail"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	apimail "github.com/ainsleyclark/go-mail"
	"github.com/jimmitjoo/tjo"
	"github.com/vanng822/go-premailer/premailer"
	mail "github.com/xhit/go-simple-mail/v2"
	"golang.org/x/net/idna"
)

type Mail struct {
	Domain     string
	Templates  string
	Host       string
	Port       int
	Username   string
	Password   string
	Encryption string
	From       string
	FromName   string
	Jobs       chan Message
	Results    chan Result
	API        string
	APIKey     string
	APIUrl     string
}

// Message is one email. It is the framework's tjo.MailMessage, so a message
// built for app.Background.Mail and one built for this package are the same.
type Message = tjo.MailMessage

type Result struct {
	Success bool
	Error   error
}

// ListenForMail sends queued messages until Jobs is closed.
//
// The loop ranges rather than doing a bare `msg := <-m.Jobs`. A closed channel
// yields the zero Message immediately and forever, so the single-value receive
// turned Module.Shutdown -- which closes Jobs precisely to stop this goroutine
// -- into a hot spin that tried to send the empty message millions of times a
// second instead of returning.
//
// A failed send is logged. Each outcome also goes to Results if there is room
// for it, and is dropped if not: nothing in the framework reads Results, and a
// listener waiting for a reader stopped sending mail (#387).
func (m *Mail) ListenForMail() {
	for msg := range m.Jobs {
		r := Result{Success: true}
		if err := m.Send(msg); err != nil {
			slog.Error("email: queued message not sent", "error", err)
			r = Result{Error: err}
		}
		select {
		case m.Results <- r:
		default:
		}
	}
}

func (m *Mail) Send(msg Message) error {
	var err error
	if m.API != "" && m.APIKey != "" && m.APIUrl != "" && m.API != "smtp" {
		// TODO: err = m.SendAPI(msg)
		return m.ChooseAPI(msg)
	} else {
		err = m.SendSMTPMessage(msg)
	}
	return err
}

func (m *Mail) ChooseAPI(msg Message) error {
	switch m.API {
	case "mailgun", "sparkpost", "sendgrid":
		return m.SendUsingAPI(msg, m.API)
	default:
		return fmt.Errorf("API %s is not supported", m.API)
	}
}

// withSender fills an empty From and FromName from the defaults, which the
// module takes from MAIL_FROM_ADDRESS and MAIL_FROM_NAME. Every transport
// starts with it. Only the API path used to, so a message without a From went
// out over SMTP with the null sender, MAIL FROM:<>, and no From header, which
// servers refuse or file as spam (#272).
//
// The From is one address, bare or in name-addr form ("Shop <shop@example>"),
// as net/mail.ParseAddress reads it, and leaves here bare. The name is the
// message's FromName, else the one in its From (or in MAIL_FROM_ADDRESS when
// that is the From), else MAIL_FROM_NAME; a name of only spaces is none.
// Parsing here, before any transport, is what refuses a list or a line
// break: once the name is formatted in front of the address for the SMTP
// header, go-simple-mail no longer sees either. The address that leaves is
// ASCII (see asciiAddress).
func (m *Mail) withSender(msg Message) (Message, error) {
	from := msg.From
	if from == "" {
		from = m.From
	}
	if from == "" {
		return msg, errors.New("email: the message has no From and no default sender is configured: set MAIL_FROM_ADDRESS")
	}
	addr, err := netmail.ParseAddress(from)
	if err == nil && isGroup(from) {
		err = errors.New("a group is not a mailbox")
	}
	if err != nil {
		return msg, fmt.Errorf("email: From %q is not one email address: %w", from, err)
	}
	if msg.From, err = asciiAddress(addr.Address); err != nil {
		return msg, fmt.Errorf("email: From %q: %w", from, err)
	}
	msg.FromName = strings.TrimSpace(msg.FromName)
	if msg.FromName == "" {
		msg.FromName = strings.TrimSpace(addr.Name)
	}
	if msg.FromName == "" {
		msg.FromName = strings.TrimSpace(m.FromName)
	}
	return msg, nil
}

// asciiAddress returns addr as an SMTP envelope and a header can carry it
// without SMTPUTF8, which go-simple-mail does not ask for. An internationalised
// domain becomes its A-label (exämple.se, xn--exmple-cua.se). A local part
// must be a dot-atom of ASCII: åsa@ went out as raw UTF-8 in MAIL FROM and
// in a header encoded twice over, and net/mail returns a quoted local part
// ("a b"@) unquoted, which the envelope then cut at the space.
func asciiAddress(addr string) (string, error) {
	at := strings.LastIndexByte(addr, '@')
	if at < 0 {
		return "", errors.New("no domain")
	}
	local, domain := addr[:at], addr[at+1:]
	if !isDotAtom(local) {
		return "", fmt.Errorf("the local part %q must be ASCII letters, digits, dots and !#$%%&'*+-/=?^_`{|}~", local)
	}
	if !strings.HasPrefix(domain, "[") && !isASCII(domain) {
		ascii, err := idna.Lookup.ToASCII(domain)
		if err != nil {
			return "", fmt.Errorf("the domain %q is not a valid internationalised domain name: %w", domain, err)
		}
		domain = ascii
	}
	return local + "@" + domain, nil
}

// isDotAtom reports whether s is an RFC 5322 dot-atom: atext separated by
// single dots, none at either end.
func isDotAtom(s string) bool {
	if s == "" || s[0] == '.' || s[len(s)-1] == '.' || strings.Contains(s, "..") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte(".!#$%&'*+-/=?^_`{|}~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// isGroup reports whether s has a ':' or ';' outside a quoted string, a
// comment and a domain literal: RFC 5322 group syntax, "g: a@example.com;".
// net/mail.ParseAddress accepts a group of one and returns its member, and
// ParseAddressList flattens groups too, so neither tells a group from a
// mailbox. Neither character is valid anywhere else in a mailbox.
func isGroup(s string) bool {
	quoted, comment, literal := false, 0, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case (quoted || comment > 0) && c == '\\':
			i++ // a quoted-pair: the next character is literal
		case quoted:
			quoted = c != '"'
		case comment > 0:
			if c == '(' {
				comment++
			} else if c == ')' {
				comment--
			}
		case literal:
			literal = c != ']'
		case c == '"':
			quoted = true
		case c == '(':
			comment = 1
		case c == '[':
			literal = true
		case c == ':' || c == ';':
			return true
		}
	}
	return false
}

func (m *Mail) SendUsingAPI(msg Message, transport string) error {
	msg, err := m.withSender(msg)
	if err != nil {
		return err
	}

	cfg := apimail.Config{
		URL:         m.APIUrl,
		APIKey:      m.APIKey,
		Domain:      m.Domain,
		FromAddress: msg.From,
		FromName:    msg.FromName,
	}
	// go-mail's mailgun driver sends FromAddress as the whole From and has no
	// name of its own, so it gets the name formatted in, as SMTP's header
	// does. sendgrid and sparkpost send FromName beside the address and
	// would show it twice.
	if transport == "mailgun" {
		cfg.FromAddress = (&netmail.Address{Name: msg.FromName, Address: msg.From}).String()
	}

	driver, err := apimail.NewClient(transport, cfg)
	if err != nil {
		return err
	}

	formattedMessage, err := m.buildHTMLMessage(msg)
	if err != nil {
		return err
	}
	plainTextMessage, err := m.buildPlainTextMessage(msg)
	if err != nil {
		return err
	}

	tx := &apimail.Transmission{
		Recipients: []string{msg.To},
		Subject:    msg.Subject,
		HTML:       formattedMessage,
		PlainText:  plainTextMessage,
	}

	// add attachments
	err = m.addAPIAttachments(msg, tx)
	if err != nil {
		return err
	}

	resp, err := driver.Send(tx)
	if err != nil {
		return err
	}
	// sendgrid-go returns a 4xx or 5xx as a response and a nil error, so the
	// status is the only sign the mail was refused (#318).
	return checkAPIResponse(transport, resp)
}

// addAPIAttachments takes the transmission by pointer: given a copy, the
// attachments never reached the one that is sent (#224).
func (m *Mail) addAPIAttachments(msg Message, tx *apimail.Transmission) error {
	if len(msg.Attachments) > 0 {
		var attachments []apimail.Attachment

		for _, attachment := range msg.Attachments {
			var attach apimail.Attachment
			content, err := ioutil.ReadFile(attachment)
			if err != nil {
				return err
			}

			fileName := filepath.Base(attachment)
			attach.Bytes = content
			attach.Filename = fileName
			attachments = append(attachments, attach)

		}

		tx.Attachments = attachments
	}

	return nil
}

func (m *Mail) SendSMTPMessage(msg Message) error {
	msg, err := m.withSender(msg)
	if err != nil {
		return err
	}

	formattedMessage, err := m.buildHTMLMessage(msg)
	if err != nil {
		return err
	}

	plainTextMessage, err := m.buildPlainTextMessage(msg)
	if err != nil {
		return err
	}

	// net/mail formats the header: it quotes a name with specials (a comma
	// would otherwise split it into two addresses) and writes a non-ASCII one
	// as an RFC 2047 encoded-word. go-simple-mail parses the string back with
	// net/mail.ParseAddress, takes the envelope sender from it, and stores the
	// header as Address.String(). That is ASCII because withSender made the
	// address ASCII, so go-simple-mail does not encode the header again; with
	// a non-ASCII address it did, into one encoded-word for the whole value.
	from := (&netmail.Address{Name: msg.FromName, Address: msg.From}).String()

	// The message is built, and its errors (an address, an attachment)
	// returned, before connecting: a send that failed after Connect used to
	// leave the connection open.
	email := mail.NewMSG()
	email.SetFrom(from).AddTo(msg.To).SetSubject(msg.Subject)
	email.SetBody(mail.TextHTML, formattedMessage)
	// A mail rendered without a .txt view has no text part to offer.
	if plainTextMessage != "" {
		email.AddAlternative(mail.TextPlain, plainTextMessage)
	}
	for _, attachment := range msg.Attachments {
		email.AddAttachment(attachment)
	}
	if err := email.GetError(); err != nil {
		return err
	}

	server := mail.NewSMTPClient()
	server.Host = m.Host
	server.Port = m.Port
	server.Username = m.Username
	server.Password = m.Password
	server.Encryption = m.getEncryption(m.Encryption)
	server.KeepAlive = false
	server.ConnectTimeout = 10 * time.Second
	server.SendTimeout = 10 * time.Second

	smtpClient, err := server.Connect()
	if err != nil {
		return err
	}
	// Send QUITs and closes on most paths, not on all of them (no recipient
	// returns before it); closing twice is harmless.
	defer smtpClient.Close()

	return email.Send(smtpClient)
}

func (m *Mail) getEncryption(encryption string) mail.Encryption {
	switch encryption {
	case "tls":
		return mail.EncryptionSTARTTLS
	case "ssl":
		return mail.EncryptionSSL
	case "none":
		return mail.EncryptionNone
	default:
		return mail.EncryptionSTARTTLS
	}
}

func (m *Mail) buildHTMLMessage(msg Message) (string, error) {
	if msg.HTML != "" {
		return m.inlineCSS(msg.HTML)
	}

	templateToRender := fmt.Sprintf("%s/%s.html.tmpl", m.Templates, msg.Template)

	// html/template, not text/template: the data is often user input (a name,
	// an address), and the HTML part is a web page in a mail client.
	t, err := htmltemplate.New("email-html").ParseFiles(templateToRender)
	if err != nil {
		return "", err
	}

	var htmlMessage bytes.Buffer
	if err = t.ExecuteTemplate(&htmlMessage, "body", msg.Data); err != nil {
		return "", err
	}

	formattedMessage := htmlMessage.String()
	formattedMessage, err = m.inlineCSS(formattedMessage)
	if err != nil {
		return "", err
	}

	return formattedMessage, nil
}

func (m *Mail) buildPlainTextMessage(msg Message) (string, error) {
	if msg.HTML != "" || msg.Text != "" {
		return msg.Text, nil // rendered by app.SendMail
	}
	templateToRender := fmt.Sprintf("%s/%s.plain.tmpl", m.Templates, msg.Template)

	t, err := template.New("email-html").ParseFiles(templateToRender)
	if err != nil {
		return "", err
	}

	var htmlMessage bytes.Buffer
	if err = t.ExecuteTemplate(&htmlMessage, "body", msg.Data); err != nil {
		return "", err
	}

	formattedMessage := htmlMessage.String()

	return formattedMessage, nil
}

func (m *Mail) inlineCSS(s string) (string, error) {
	options := premailer.Options{
		RemoveClasses:     false,
		CssToAttributes:   false,
		KeepBangImportant: true,
	}

	prem, err := premailer.NewPremailerFromString(s, &options)
	if err != nil {
		return "", err
	}

	s, err = prem.Transform()
	if err != nil {
		return "", err
	}

	return s, nil
}
