package tjo

import (
	"context"
	"errors"
	"net/http"

	"github.com/jimmitjoo/tjo/cache"
)

// The services an application plugs in. The core declares what it needs from
// each and imports no implementation, so an application links the AWS SDK, a
// mail vendor or the OpenTelemetry SDK only if it registers the module that
// uses one (issue #97). Before, the core imported them all, and an application
// that rendered one page linked 701 packages.

// MailMessage is one email. Template names the templates a Mailer renders, as
// <Template>.html.tmpl and <Template>.plain.tmpl.
type MailMessage struct {
	From        string
	FromName    string
	To          string
	Subject     string
	Template    string
	Attachments []string
	Data        any

	// HTML and Text are the rendered bodies. SendMail fills them from the
	// views (mail/<Template>.html and .txt); a Mailer sends them as they are
	// instead of rendering Template itself.
	HTML string
	Text string
}

// Mailer sends email. The email module is one: tjo.New(root, tjo.WithModules(email.NewModule())).
type Mailer interface {
	Send(ctx context.Context, msg MailMessage) error
}

// SMSSender sends text messages. The sms module is one.
type SMSSender interface {
	Send(to, message string, unicode bool) error
}

// Tracer wraps every request in a trace. The otel module is one.
type Tracer interface {
	Middleware() func(http.Handler) http.Handler
}

// ErrNoMailer and ErrNoSMSSender are what sending returns when no module
// provides the service. An error rather than a silent no-op: mail that is
// dropped without a word is found by the user who never got it.
var (
	ErrNoMailer    = errors.New("tjo: no mailer is registered; pass email.NewModule() to New")
	ErrNoSMSSender = errors.New("tjo: no SMS sender is registered; pass sms.NewModule() to New")
)

type noMailer struct{}

func (noMailer) Send(context.Context, MailMessage) error { return ErrNoMailer }

type noSMSSender struct{}

func (noSMSSender) Send(string, string, bool) error { return ErrNoSMSSender }

// requireConfiguredServices refuses configuration that selects a service no
// module provides. CACHE=badger without the badger module, or S3 credentials
// without the S3 module, used to work because the core built them itself.
// Silently doing without would turn a missing line into a missing cache or a
// lost upload, so it is an error that names the line.
func (g *Tjo) requireConfiguredServices() error {
	var missing []string

	// Whether a cache exists is the wrong question: with SESSION_TYPE=redis
	// the core sets its Redis cache as Data.Cache, so CACHE=badger without the
	// module started and silently cached in Redis.
	if g.Config.App.Cache == "badger" && (g.Data.Cache == nil || g.Data.Cache == cache.Cache(g.Data.redisCache)) {
		missing = append(missing, "CACHE=badger needs badgercache.NewModule() (github.com/jimmitjoo/tjo/cache/badgercache)")
	}
	if g.Config.Storage.IsS3Enabled() && !g.Data.Files.Has("s3") {
		missing = append(missing, "S3_* is set and needs s3filesystem.NewModule() (github.com/jimmitjoo/tjo/filesystems/s3filesystem)")
	}
	// Mail settings used to make the core build a mailer. Without this check
	// an application that upgraded without the module started normally and
	// found out at its first send, from ErrNoMailer.
	if g.Config.Mail.SMTPHost != "" || g.Config.Mail.API != "" {
		if _, none := g.Background.Mail.(noMailer); none {
			missing = append(missing, "SMTP_HOST or MAILER_API is set and needs email.NewModule() (github.com/jimmitjoo/tjo/email)")
		}
	}
	if g.Config.App.SMSProvider != "" {
		if _, none := g.Background.SMS.(noSMSSender); none {
			missing = append(missing, "SMS_PROVIDER is set and needs sms.NewModule() (github.com/jimmitjoo/tjo/sms)")
		}
	}
	if g.Config.OTel.IsEnabled() && g.Logging.Tracer == nil {
		missing = append(missing, "OTEL_ENABLED=true needs otel.NewModule() (github.com/jimmitjoo/tjo/otel)")
	}

	// A warning, not an error, for MinIO alone. Every .env that tjo new
	// generated before this check carried live MINIO_* values for a MinIO
	// nobody had set up, so MINIO_SECRET being set says nothing about whether
	// the application stores files there, and refusing to start broke every
	// one of those projects on upgrade.
	if g.Config.Storage.IsMinIOEnabled() && !g.Data.Files.Has("minio") {
		g.Logging.Logger.Warn("MINIO_* is set but no module provides MinIO storage: pass " +
			"miniofilesystem.NewModule() to New (github.com/jimmitjoo/tjo/filesystems/miniofilesystem) " +
			"to store files there, or remove the MINIO_* settings")
	}

	if len(missing) == 0 {
		return nil
	}
	msg := "configuration selects services no registered module provides:"
	for _, m := range missing {
		msg += "\n  - " + m
	}
	return errors.New(msg)
}
