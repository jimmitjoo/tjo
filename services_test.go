package tjo

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/cache"
)

// setServiceEnv configures an application through the environment only.
func setServiceEnv(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{
		"APP_NAME": "Services", "DEBUG": "false", "PORT": "4000",
		"SESSION_TYPE": "cookie", "COOKIE_NAME": "tjo", "COOKIE_LIFETIME": "1440",
		"DATABASE_TYPE": "", "CACHE": "", "SMS_PROVIDER": "", "OTEL_ENABLED": "false",
		"S3_KEY": "", "S3_SECRET": "", "S3_BUCKET": "", "MINIO_ENDPOINT": "", "MINIO_SECRET": "", "MINIO_BUCKET": "",
		"SMTP_HOST": "", "MAILER_API": "",
		"KEY": "12345678901234567890123456789012",
	} {
		t.Setenv(k, v)
	}
}

// mailModule provides a Mailer, the way the email module does.
type mailModule struct{ sent []MailMessage }

func (m *mailModule) Name() string                   { return "email" }
func (m *mailModule) Shutdown(context.Context) error { return nil }
func (m *mailModule) Initialize(app *Tjo) error {
	app.Background.Mail = m
	return nil
}
func (m *mailModule) Send(_ context.Context, msg MailMessage) error {
	m.sent = append(m.sent, msg)
	return nil
}

// TestServicesComeFromModules covers issue #97. The core built a mailer and an
// SMS provider itself, which is why it imported every vendor SDK. Without a
// module, sending is an error rather than a silent drop; with one, it is the
// module's.
func TestServicesComeFromModules(t *testing.T) {
	setServiceEnv(t)

	bare := &Tjo{}
	if err := bare.New(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if err := bare.Background.Mail.Send(context.Background(), MailMessage{To: "a@example.com"}); !errors.Is(err, ErrNoMailer) {
		t.Errorf("Mail.Send without a module = %v, want ErrNoMailer", err)
	}
	if err := bare.Background.SMS.Send("+46700000000", "hi", false); !errors.Is(err, ErrNoSMSSender) {
		t.Errorf("SMS.Send without a module = %v, want ErrNoSMSSender", err)
	}

	mail := &mailModule{}
	withMail := &Tjo{}
	if err := withMail.New(t.TempDir(), mail); err != nil {
		t.Fatal(err)
	}
	if err := withMail.Background.Mail.Send(context.Background(), MailMessage{To: "a@example.com"}); err != nil || len(mail.sent) != 1 {
		t.Errorf("Mail.Send through the module = %v, sent %d", err, len(mail.sent))
	}
}

// TestConfiguredServiceWithoutItsModuleIsAnError: configuration that used to
// make the core build a service now needs the module that builds it. Going on
// without would turn a missing line into a missing cache or a lost upload.
func TestConfiguredServiceWithoutItsModuleIsAnError(t *testing.T) {
	cases := []struct {
		name, want string
		env        map[string]string
	}{
		{"badger", "badgercache.NewModule()", map[string]string{"CACHE": "badger"}},
		// Redis sessions give the application a Redis cache, so "is there a
		// cache" is the wrong question: there is one, and it is not Badger.
		{"badger beside redis sessions", "badgercache.NewModule()", map[string]string{"CACHE": "badger", "SESSION_TYPE": "redis", "REDIS_HOST": "127.0.0.1"}},
		{"s3", "s3filesystem.NewModule()", map[string]string{"S3_KEY": "k", "S3_SECRET": "s", "S3_BUCKET": "b"}},
		{"email over smtp", "email.NewModule()", map[string]string{"SMTP_HOST": "smtp.example.com"}},
		{"email over an api", "email.NewModule()", map[string]string{"MAILER_API": "mailgun"}},
		{"sms", "sms.NewModule()", map[string]string{"SMS_PROVIDER": "twilio"}},
		{"otel", "otel.NewModule()", map[string]string{"OTEL_ENABLED": "true", "OTEL_SERVICE_NAME": "svc", "OTEL_EXPORTER": "none"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setServiceEnv(t)
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			err := (&Tjo{}).New(t.TempDir())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("New() = %v, want an error naming %s", err, c.want)
			}
		})
	}
}

// captureStdout returns what f wrote to os.Stdout, where the structured
// logger writes by default.
func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	out := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		out <- string(b)
	}()
	defer func() { os.Stdout = orig }()
	f()
	w.Close()
	return <-out
}

// TestMinIOSettingsWithoutTheModuleWarn: every .env that tjo new generated
// before #97 carries live MINIO_* values for a MinIO the application never
// used, so MinIO configured without its module is not evidence of a lost
// upload. Refusing to start broke every existing project on upgrade; it is a
// warning that names the line to add.
func TestMinIOSettingsWithoutTheModuleWarn(t *testing.T) {
	setServiceEnv(t)
	t.Setenv("MINIO_ENDPOINT", "127.0.0.1:9000")
	t.Setenv("MINIO_SECRET", "password")
	t.Setenv("MINIO_BUCKET", "testbucket")

	var err error
	logged := captureStdout(t, func() { err = (&Tjo{}).New(t.TempDir()) })
	if err != nil {
		t.Fatalf("New() = %v, want it to start", err)
	}
	if !strings.Contains(logged, "miniofilesystem.NewModule()") {
		t.Errorf("no warning naming miniofilesystem.NewModule(); logged:\n%s", logged)
	}
}

// cacheModule provides a cache, the way badgercache does.
type cacheModule struct{ cache.Cache }

func (cacheModule) Name() string                   { return "badger-cache" }
func (cacheModule) Shutdown(context.Context) error { return nil }
func (m cacheModule) Initialize(app *Tjo) error {
	app.Data.Cache = m
	return nil
}

// TestBadgerModuleBesideRedisSessionsStarts is the other half of the
// "badger beside redis sessions" case: with the module, the cache is the
// module's and New starts.
func TestBadgerModuleBesideRedisSessionsStarts(t *testing.T) {
	setServiceEnv(t)
	t.Setenv("CACHE", "badger")
	t.Setenv("SESSION_TYPE", "redis")
	t.Setenv("REDIS_HOST", "127.0.0.1")

	m := cacheModule{}
	app := &Tjo{}
	if err := app.New(t.TempDir(), m); err != nil {
		t.Fatalf("New() = %v with a module providing the cache", err)
	}
	if app.Data.Cache != cache.Cache(m) {
		t.Errorf("Data.Cache = %T, want the module's", app.Data.Cache)
	}
}

// Background.ScheduleCron runs fn with a cron inside each process, in local
// time and with no lock, so every instance runs it on every tick. Its doc
// said nothing of that, and someone leaving the deprecated Jobs.ScheduleCron
// (#363) could land on it and keep the behaviour they were leaving (#498).
func TestBackgroundScheduleCronIsDeprecatedForTheScheduler(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "services.go", nil, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	docs := map[string]string{}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Doc == nil || fn.Recv == nil || len(fn.Recv.List) != 1 {
			continue
		}
		if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok {
			if id, ok := star.X.(*ast.Ident); ok && id.Name == "BackgroundService" {
				docs[fn.Name.Name] = fn.Doc.Text()
			}
		}
	}
	for name, replacement := range map[string]string{"ScheduleCron": "app.Schedule.Add", "UnscheduleCron": "app.Schedule.Remove"} {
		doc := docs[name]
		var deprecated string
		for _, para := range strings.Split(doc, "\n\n") {
			if strings.HasPrefix(para, "Deprecated: ") {
				deprecated = para
			}
		}
		if deprecated == "" {
			t.Errorf("%s has no \"Deprecated: \" paragraph in its doc comment:\n%s", name, doc)
			continue
		}
		if !strings.Contains(deprecated, replacement) {
			t.Errorf("%s's deprecation does not name %s:\n%s", name, replacement, deprecated)
		}
	}
	if doc := docs["ScheduleCron"]; !strings.Contains(doc, "every instance") || !strings.Contains(doc, "OnOneInstance") || !strings.Contains(doc, "UTC") {
		t.Errorf("ScheduleCron's doc should say it runs on every instance, and that app.Schedule runs in UTC and once with OnOneInstance:\n%s", doc)
	}
}

func TestLoadTimeDoesNotCompileRegexpPerCall(t *testing.T) {
	app := &Tjo{}
	start := time.Now()
	app.LoadTime(start)

	// testing.AllocsPerRun reads process-wide runtime.MemStats, so background
	// goroutines from earlier tests in the package can add a few allocs/op.
	// Per-call regexp.Compile in LoadTime costs ~28+ allocs/op.
	if allocs := testing.AllocsPerRun(100, func() {
		app.LoadTime(start)
	}); allocs >= 16 {
		t.Errorf("LoadTime allocated %.0f times/op, want < 16 (regexp compiled per call?)", allocs)
	}
}

func BenchmarkLoadTime(b *testing.B) {
	app := &Tjo{}
	start := time.Now()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		app.LoadTime(start)
	}
}
