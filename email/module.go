package email

import (
	"context"
	"path/filepath"

	"github.com/jimmitjoo/tjo"
	"os"
	"strconv"
)

// Module implements the tjo.Module interface for email functionality.
// Use this to opt-in to email support in your application.
//
// Example:
//
//	app := tjo.Tjo{}
//	app.New(rootPath, email.NewModule())
//
//	// Later, send email. The module is app.Background.Mail:
//	err := app.Background.Mail.Send(ctx, email.Message{To: "user@example.com", Subject: "Hello"})
type Module struct {
	Mail   *Mail
	config *Config
}

// Config holds email module configuration
type Config struct {
	Templates string

	// SMTP settings
	Host       string
	Port       int
	Username   string
	Password   string
	Encryption string

	// Sender defaults
	Domain   string
	From     string
	FromName string

	// API provider settings (alternative to SMTP)
	API    string
	APIKey string
	APIURL string
}

// Option is a function that configures the email module
type Option func(*Module)

// NewModule creates a new email module with default configuration from environment.
func NewModule(opts ...Option) *Module {
	port, _ := strconv.Atoi(os.Getenv("SMTP_PORT"))

	m := &Module{
		config: &Config{
			Templates:  os.Getenv("EMAIL_TEMPLATES"),
			Host:       os.Getenv("SMTP_HOST"),
			Port:       port,
			Username:   os.Getenv("SMTP_USERNAME"),
			Password:   os.Getenv("SMTP_PASSWORD"),
			Encryption: os.Getenv("SMTP_ENCRYPTION"),
			Domain:     os.Getenv("MAIL_DOMAIN"),
			From:       os.Getenv("MAIL_FROM_ADDRESS"),
			FromName:   os.Getenv("MAIL_FROM_NAME"),
			// MAILER_*, not MAIL_API_*: these are the names the scaffolded
			// .env ships and the framework's own config reads. The module
			// used to read a different set, so registering it gave you two
			// mail paths configured by two spellings of the same setting.
			API:    os.Getenv("MAILER_API"),
			APIKey: os.Getenv("MAILER_KEY"),
			APIURL: os.Getenv("MAILER_URL"),
		},
	}

	for _, opt := range opts {
		opt(m)
	}

	return m
}

// WithConfig sets custom configuration for the email module
func WithConfig(cfg *Config) Option {
	return func(m *Module) {
		m.config = cfg
	}
}

// WithSMTP configures SMTP settings
func WithSMTP(host string, port int, username, password, encryption string) Option {
	return func(m *Module) {
		m.config.Host = host
		m.config.Port = port
		m.config.Username = username
		m.config.Password = password
		m.config.Encryption = encryption
	}
}

// WithFrom sets the default sender
func WithFrom(email, name string) Option {
	return func(m *Module) {
		m.config.From = email
		m.config.FromName = name
	}
}

// WithTemplates sets the email templates directory
func WithTemplates(path string) Option {
	return func(m *Module) {
		m.config.Templates = path
	}
}

// WithAPI configures an API-based email provider (mailgun, sendgrid, sparkpost)
func WithAPI(provider, apiKey, apiURL, domain string) Option {
	return func(m *Module) {
		m.config.API = provider
		m.config.APIKey = apiKey
		m.config.APIURL = apiURL
		m.config.Domain = domain
	}
}

// Name returns the module identifier
func (m *Module) Name() string {
	return "email"
}

// Initialize sets up the email service and makes it app.Background.Mail.
// Settings the module was not given fall back to the application's MAIL_*
// and SMTP_* configuration, and templates to RootPath/email, which is what the
// mailer tjo.New used to build itself did.
func (m *Module) Initialize(app *tjo.Tjo) error {
	c := m.config
	if app.Config != nil {
		mc := app.Config.Mail
		c.Host = or(c.Host, mc.SMTPHost)
		c.Username = or(c.Username, mc.SMTPUsername)
		c.Password = or(c.Password, mc.SMTPPassword)
		c.Encryption = or(c.Encryption, mc.SMTPEncryption)
		c.Domain = or(c.Domain, mc.Domain)
		c.From = or(c.From, mc.FromAddress)
		c.FromName = or(c.FromName, mc.FromName)
		c.API = or(c.API, mc.API)
		c.APIKey = or(c.APIKey, mc.APIKey)
		c.APIURL = or(c.APIURL, mc.APIURL)
		if c.Port == 0 {
			c.Port = mc.SMTPPort
		}
	}
	if c.Templates == "" {
		c.Templates = filepath.Join(app.RootPath, "email")
	}

	m.Mail = &Mail{
		Templates:  c.Templates,
		Host:       c.Host,
		Port:       c.Port,
		Username:   c.Username,
		Password:   c.Password,
		Encryption: c.Encryption,
		Domain:     c.Domain,
		From:       c.From,
		FromName:   c.FromName,
		API:        c.API,
		APIKey:     c.APIKey,
		APIUrl:     c.APIURL,
		Jobs:       make(chan Message, 20),
		Results:    make(chan Result, 20),
	}

	// Queue sends through this listener.
	go m.Mail.ListenForMail()

	app.Background.Mail = m
	return nil
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Shutdown gracefully stops the email module.
// Closes the Jobs channel to stop the listener goroutine.
func (m *Module) Shutdown(ctx context.Context) error {
	if m.Mail != nil && m.Mail.Jobs != nil {
		close(m.Mail.Jobs)
	}
	return nil
}

// Send sends an email message using the configured provider, and is what
// makes the module a tjo.Mailer.
func (m *Module) Send(ctx context.Context, msg Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return m.Mail.Send(msg)
}

var _ tjo.Mailer = (*Module)(nil)
var _ tjo.Module = (*Module)(nil)

// Queue adds an email message to the job queue for async sending.
func (m *Module) Queue(msg Message) {
	if m.Mail != nil && m.Mail.Jobs != nil {
		m.Mail.Jobs <- msg
	}
}

// IsConfigured returns true if email is properly configured
func (m *Module) IsConfigured() bool {
	if m.Mail == nil {
		return false
	}
	// Either SMTP or API must be configured
	hasSMTP := m.Mail.Host != "" && m.Mail.Port > 0
	hasAPI := m.Mail.API != "" && m.Mail.APIKey != ""
	return hasSMTP || hasAPI
}
