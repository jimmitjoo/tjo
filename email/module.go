package email

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/jimmitjoo/tjo"
)

// Module implements the tjo.Module interface for email functionality.
// Use this to opt-in to email support in your application.
//
// Example:
//
//	app, err := tjo.New(rootPath, tjo.WithModules(email.NewModule()))
//
//	// Later, send email. The module is app.Background.Mail:
//	err := app.Background.Mail.Send(ctx, email.Message{To: "user@example.com", Subject: "Hello"})
type Module struct {
	Mail   *Mail
	config *Config

	// Shutdown state. stop is closed first, to wake a Queue waiting on a
	// full queue; Jobs is then closed under the write lock, so no Queue is
	// sending on it; stopped is closed when the listener has sent what was
	// queued before.
	mu       sync.RWMutex
	closed   bool
	stopOnce sync.Once // makes stop
	stop     chan struct{}
	shutOnce sync.Once // runs the shutdown once
	stopped  chan struct{}
}

// ErrQueueClosed is what Queue returns after Shutdown, or before Initialize.
var ErrQueueClosed = errors.New("email: the mail queue is not running")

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
	API        string
	APIKey     string
	APIURL     string
	Timeout    time.Duration
	rawTimeout string // MAILER_TIMEOUT from env, validated in Initialize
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
			API:        os.Getenv("MAILER_API"),
			APIKey:     os.Getenv("MAILER_KEY"),
			APIURL:     os.Getenv("MAILER_URL"),
			rawTimeout: os.Getenv("MAILER_TIMEOUT"),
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

	if c.Timeout == 0 && c.rawTimeout != "" {
		d, err := time.ParseDuration(c.rawTimeout)
		if err != nil || d <= 0 {
			return fmt.Errorf("email: invalid MAILER_TIMEOUT %q: must be a positive duration (e.g. 10s)", c.rawTimeout)
		}
		c.Timeout = d
	}
	if c.Timeout < 0 {
		return fmt.Errorf("email: invalid mail timeout %v: must be positive", c.Timeout)
	}
	if c.API != "" && c.API != "smtp" && c.APIURL != "" {
		if _, err := normalizeAPIURL(c.API, c.APIURL, c.Domain); err != nil {
			return err
		}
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
		Timeout:    c.Timeout,
		Jobs:       make(chan Message, 20),
		Results:    make(chan Result, 20),
	}

	m.listen()

	app.Background.Mail = m
	return nil
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// listen starts the listener Queue sends through.
func (m *Module) listen() {
	m.stopped = make(chan struct{})
	go func() {
		defer close(m.stopped)
		m.Mail.ListenForMail()
	}()
}

// stopCh is the channel Shutdown closes first, made on first use so that a
// Module that was never initialized can still be shut down.
func (m *Module) stopCh() chan struct{} {
	m.stopOnce.Do(func() { m.stop = make(chan struct{}) })
	return m.stop
}

// Shutdown stops the queue and waits, until ctx ends, for the listener to
// send what was queued before it. A Queue waiting on a full queue returns
// ErrQueueClosed at once, and so does every Queue after.
func (m *Module) Shutdown(ctx context.Context) error {
	stop := m.stopCh()
	m.shutOnce.Do(func() {
		close(stop)
		m.mu.Lock()
		m.closed = true
		if m.Mail != nil && m.Mail.Jobs != nil {
			close(m.Mail.Jobs)
		}
		m.mu.Unlock()
	})
	if m.stopped == nil {
		return nil
	}
	select {
	case <-m.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Send sends an email message using the configured provider, and is what
// makes the module a tjo.Mailer.
func (m *Module) Send(ctx context.Context, msg Message) error {
	return m.Mail.SendContext(ctx, msg)
}

var _ tjo.Mailer = (*Module)(nil)
var _ tjo.Module = (*Module)(nil)

// Queue hands msg to the listener to send in the background. It waits while
// the queue is full, and returns ErrQueueClosed after Shutdown (or if the
// module was never initialized). A queued message lives in memory: one still
// queued when the process dies is lost, and a failed send is logged.
func (m *Module) Queue(msg Message) error {
	stop := m.stopCh()
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed || m.Mail == nil || m.Mail.Jobs == nil {
		return ErrQueueClosed
	}
	select {
	case m.Mail.Jobs <- msg:
		return nil
	case <-stop:
		return ErrQueueClosed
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
