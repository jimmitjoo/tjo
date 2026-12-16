package email

import (
	"context"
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
//	// Later, send email:
//	if emailModule := app.Modules.Get("email"); emailModule != nil {
//	    m := emailModule.(*email.Module)
//	    m.Send(email.Message{To: "user@example.com", Subject: "Hello"})
//	}
type Module struct {
	Mail   *Mail
	config *Config
	opts   []Option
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

// NewModule creates a new email module, configured from the environment and
// then by the options.
func NewModule(opts ...Option) *Module {
	m := &Module{opts: opts}
	m.configure()
	return m
}

// configure reads the environment and applies the options on top.
//
// It runs twice, in NewModule and again in Initialize, and the second run is
// the one that counts. A module is constructed as an argument to tjo.New,
// before New has loaded .env, so the first read sees only what the process
// was started with.
//
// The defaults are the ones the framework's own mailer had before it was
// removed in favour of this module: port 587, TLS, and templates in the
// application's email directory. They are applied here, under the options, so
// that an explicit choice still wins.
func (m *Module) configure() {
	port, err := strconv.Atoi(os.Getenv("SMTP_PORT"))
	if err != nil {
		port = 587
	}

	m.config = &Config{
		Templates:  envOr("EMAIL_TEMPLATES", "email"),
		Host:       os.Getenv("SMTP_HOST"),
		Port:       port,
		Username:   os.Getenv("SMTP_USERNAME"),
		Password:   os.Getenv("SMTP_PASSWORD"),
		Encryption: envOr("SMTP_ENCRYPTION", "tls"),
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
	}

	for _, opt := range m.opts {
		opt(m)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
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

// Initialize sets up the email service.
// This is called automatically during app.New().
func (m *Module) Initialize(g interface{}) error {
	m.configure()

	m.Mail = &Mail{
		Templates:  m.config.Templates,
		Host:       m.config.Host,
		Port:       m.config.Port,
		Username:   m.config.Username,
		Password:   m.config.Password,
		Encryption: m.config.Encryption,
		Domain:     m.config.Domain,
		From:       m.config.From,
		FromName:   m.config.FromName,
		API:        m.config.API,
		APIKey:     m.config.APIKey,
		APIUrl:     m.config.APIURL,
		Jobs:       make(chan Message, 20),
		Results:    make(chan Result, 20),
	}

	// Start the mail listener goroutine
	go m.Mail.ListenForMail()

	return nil
}

// Shutdown gracefully stops the email module.
// Closes the Jobs channel to stop the listener goroutine.
func (m *Module) Shutdown(ctx context.Context) error {
	if m.Mail != nil && m.Mail.Jobs != nil {
		close(m.Mail.Jobs)
	}
	return nil
}

// Send sends an email message using the configured provider.
func (m *Module) Send(msg Message) error {
	return m.Mail.Send(msg)
}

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
