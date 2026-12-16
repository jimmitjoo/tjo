package email

import (
	"context"
	"testing"
)

var mailEnv = []string{
	"EMAIL_TEMPLATES", "SMTP_HOST", "SMTP_PORT", "SMTP_USERNAME", "SMTP_PASSWORD", "SMTP_ENCRYPTION",
	"MAIL_DOMAIN", "MAIL_FROM_ADDRESS", "MAIL_FROM_NAME", "MAILER_API", "MAILER_KEY", "MAILER_URL",
}

func clearMailEnv(t *testing.T) {
	t.Helper()
	for _, key := range mailEnv {
		t.Setenv(key, "")
	}
}

// TestModule_MatchesTheMailerTheCoreBuilt pins the module to what the core's
// own mailer was, field for field, because the core's is gone (#97) and the
// module is now the only one.
//
// They differed in three ways, each of which made registering the module worse
// than leaving it out:
//
//   - NewModule read the environment when it was constructed. A module is an
//     argument to tjo.New, so that is before New loads .env, and an application
//     configured through .env got a mailer with no host.
//   - The core defaulted SMTP_PORT to 587 and SMTP_ENCRYPTION to tls. The
//     module defaulted them to 0 and "".
//   - The core looked for templates in <root>/email. The module looked in "",
//     which renders as /welcome.html.tmpl, at the root of the filesystem.
func TestModule_MatchesTheMailerTheCoreBuilt(t *testing.T) {
	clearMailEnv(t)

	m := NewModule()

	// What godotenv does inside New, after the module already exists.
	t.Setenv("SMTP_HOST", "smtp.example.com")
	t.Setenv("SMTP_USERNAME", "user")
	t.Setenv("SMTP_PASSWORD", "pass")
	t.Setenv("MAIL_DOMAIN", "example.com")
	t.Setenv("MAIL_FROM_ADDRESS", "hello@example.com")
	t.Setenv("MAIL_FROM_NAME", "Example")

	if err := m.Initialize(nil); err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown(context.Background())

	got := *m.Mail
	got.Jobs, got.Results = nil, nil

	want := Mail{
		Templates:  "email",
		Host:       "smtp.example.com",
		Port:       587,
		Username:   "user",
		Password:   "pass",
		Encryption: "tls",
		Domain:     "example.com",
		From:       "hello@example.com",
		FromName:   "Example",
	}
	if got != want {
		t.Errorf("mailer =\n%+v\nwant\n%+v", got, want)
	}
}

// An option is an explicit choice and has to survive the late read.
func TestModule_OptionsOverrideTheEnvironment(t *testing.T) {
	clearMailEnv(t)

	m := NewModule(
		WithSMTP("smtp.option.example", 2525, "u", "p", "none"),
		WithTemplates("/srv/app/email"),
	)

	t.Setenv("SMTP_HOST", "smtp.env.example")
	t.Setenv("SMTP_PORT", "25")
	t.Setenv("EMAIL_TEMPLATES", "/elsewhere")

	if err := m.Initialize(nil); err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown(context.Background())

	if m.Mail.Host != "smtp.option.example" || m.Mail.Port != 2525 || m.Mail.Encryption != "none" {
		t.Errorf("SMTP = %s:%d (%s), want the values the option gave", m.Mail.Host, m.Mail.Port, m.Mail.Encryption)
	}
	if m.Mail.Templates != "/srv/app/email" {
		t.Errorf("Templates = %q, want the directory the option gave", m.Mail.Templates)
	}
}
