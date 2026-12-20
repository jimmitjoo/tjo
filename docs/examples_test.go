package docs_test

import (
	"bytes"
	"encoding/json"
	htmltemplate "html/template"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	texttemplate "text/template"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/otel"
)

type fencedBlock struct {
	file    string
	heading string
	lang    string
	line    int
	code    string
}

func extractFencedBlocks(t *testing.T, path string) []fencedBlock {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	lines := strings.Split(string(raw), "\n")
	var (
		h2, h3  string
		blocks  []fencedBlock
		inFence bool
		lang    string
		start   int
		buf     []string
	)
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if strings.HasPrefix(trimmed, "## ") {
				h2 = strings.TrimSpace(strings.TrimPrefix(trimmed, "## "))
				h3 = ""
			} else if strings.HasPrefix(trimmed, "### ") {
				h3 = strings.TrimSpace(strings.TrimPrefix(trimmed, "### "))
			} else if strings.HasPrefix(trimmed, "```") {
				inFence = true
				lang = strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
				start = i + 1
				buf = nil
			}
			continue
		}
		if trimmed == "```" {
			heading := h2
			if h3 != "" {
				heading = h2 + " > " + h3
			}
			blocks = append(blocks, fencedBlock{
				file:    filepath.Base(path),
				heading: heading,
				lang:    lang,
				line:    start,
				code:    strings.Join(buf, "\n"),
			})
			inFence = false
			continue
		}
		buf = append(buf, line)
	}
	return blocks
}

func findBlock(t *testing.T, blocks []fencedBlock, heading, lang string, occurrence int) fencedBlock {
	t.Helper()
	seen := 0
	for _, b := range blocks {
		if b.heading == heading && b.lang == lang {
			seen++
			if seen == occurrence {
				return b
			}
		}
	}
	t.Fatalf("could not find %q (%s) occurrence %d", heading, lang, occurrence)
	return fencedBlock{}
}

// stripLeadingImports removes top-level import declarations from a snippet so
// it can be placed inside a compiled check function.
func stripLeadingImports(code string) string {
	lines := strings.Split(code, "\n")
	var out []string
	inImportBlock := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if inImportBlock {
			if trimmed == ")" {
				inImportBlock = false
			}
			continue
		}
		if strings.HasPrefix(trimmed, "import (") {
			inImportBlock = true
			continue
		}
		if strings.HasPrefix(trimmed, "import \"") {
			continue
		}
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// TestDocGoExamplesCompile extracts Go code examples from docs/modules.md,
// docs/extending.md and docs/admin.md and compiles them against the real
// framework packages via `go build -overlay` so API renames or wrong signatures
// fail CI instead of readers (issue #324).
func TestDocGoExamplesCompile(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go toolchain")
	}

	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}

	modulesBlocks := extractFencedBlocks(t, filepath.Join(repoRoot, "docs", "modules.md"))
	extendingBlocks := extractFencedBlocks(t, filepath.Join(repoRoot, "docs", "extending.md"))
	adminBlocks := extractFencedBlocks(t, filepath.Join(repoRoot, "docs", "admin.md"))

	quickStart := findBlock(t, modulesBlocks, "Quick Start", "go", 1)
	smsUsage := findBlock(t, modulesBlocks, "SMS Module > Usage", "go", 1)
	emailUsage := findBlock(t, modulesBlocks, "Email Module > Usage", "go", 1)
	wsUsage := findBlock(t, modulesBlocks, "WebSocket Module > Usage", "go", 1)
	otelUsage := findBlock(t, modulesBlocks, "OpenTelemetry Module > Usage", "go", 1)
	otelDB := findBlock(t, modulesBlocks, "OpenTelemetry Module > Database Tracing", "go", 1)
	lifecycle := findBlock(t, modulesBlocks, "Module Lifecycle", "go", 1)

	cacheUsage := findBlock(t, extendingBlocks, "Custom Cache Implementation", "go", 2)
	fsUsage := findBlock(t, extendingBlocks, "Custom Filesystem", "go", 2)
	extSMSUsage := findBlock(t, extendingBlocks, "Custom SMS Provider", "go", 2)
	jobUsage := findBlock(t, extendingBlocks, "Custom Job Handler", "go", 2)
	jobEnqueue := findBlock(t, extendingBlocks, "Custom Job Handler", "go", 3)
	rateUsage := findBlock(t, extendingBlocks, "Custom Rate Limiter", "go", 2)

	adminThreeLines := findBlock(t, adminBlocks, "Three lines", "go", 1)
	adminUploads := findBlock(t, adminBlocks, "Uploads", "go", 1)
	adminOps := findBlock(t, adminBlocks, "The ops dashboard", "go", 1)

	uploadsCode := stripLeadingImports(adminUploads.code)
	if strings.HasPrefix(uploadsCode, "Uploads:") {
		uploadsCode = "var panel *admin.Panel\n_ = admin.Config{\n" + uploadsCode + "\n}"
	}

	tmp := t.TempDir()
	overlay := map[string]string{}
	writeVirtual := func(relRepoPath, content string) {
		t.Helper()
		local := filepath.Join(tmp, filepath.FromSlash(relRepoPath))
		if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(local, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		overlay[filepath.Join(repoRoot, filepath.FromSlash(relRepoPath))] = local
	}

	// Minimal placeholder packages matching the doc examples' user-app types.
	writeVirtual("docs/doccheck/mycache/stub.go", `package mycache
import "context"
type MyCache struct{}
func (*MyCache) Has(context.Context, string) (bool, error) { return false, nil }
func (*MyCache) Get(context.Context, string) (any, error) { return nil, nil }
func (*MyCache) Set(context.Context, string, any, ...int) error { return nil }
func (*MyCache) Forget(context.Context, string) error { return nil }
func (*MyCache) EmptyByMatch(context.Context, string) error { return nil }
func (*MyCache) Flush(context.Context) error { return nil }
`)
	writeVirtual("docs/doccheck/mystorage/stub.go", `package mystorage
import (
	"context"
	"github.com/jimmitjoo/tjo/filesystems"
)
type MyStorage struct{}
func (*MyStorage) Put(context.Context, string, string) error { return nil }
func (*MyStorage) Get(context.Context, string, ...string) error { return nil }
func (*MyStorage) List(context.Context, string) ([]filesystems.Listing, error) { return nil, nil }
func (*MyStorage) Delete(context.Context, []string) error { return nil }
`)
	writeVirtual("docs/doccheck/mysms/stub.go", `package mysms
type MyProvider struct{ APIKey string }
func (*MyProvider) Send(string, string, bool) error { return nil }
`)
	writeVirtual("docs/doccheck/myjobs/stub.go", `package myjobs
import (
	"context"
	"github.com/jimmitjoo/tjo/jobs"
)
type EmailHandler struct{}
func (*EmailHandler) Handle(context.Context, *jobs.Job) error { return nil }
`)
	writeVirtual("docs/doccheck/mylimiter/stub.go", `package mylimiter
import "github.com/jimmitjoo/tjo/api"
type RedisLimiter struct{}
func (*RedisLimiter) Allow(string) (bool, *api.RateLimitInfo) { return true, nil }
func (*RedisLimiter) Reset(string) {}
`)
	writeVirtual("docs/doccheck/data/stub.go", `package data
type User struct{ ID int64 }
`)

	checkSrc := `package doccheck

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/api"
	"github.com/jimmitjoo/tjo/database"
	"github.com/jimmitjoo/tjo/docs/doccheck/data"
	"github.com/jimmitjoo/tjo/docs/doccheck/mycache"
	"github.com/jimmitjoo/tjo/docs/doccheck/myjobs"
	"github.com/jimmitjoo/tjo/docs/doccheck/mylimiter"
	"github.com/jimmitjoo/tjo/docs/doccheck/mysms"
	"github.com/jimmitjoo/tjo/docs/doccheck/mystorage"
	"github.com/jimmitjoo/tjo/email"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/ops"
	"github.com/jimmitjoo/tjo/otel"
	"github.com/jimmitjoo/tjo/sms"
	"github.com/jimmitjoo/tjo/websocket"
)

var (
	_ = errors.New
	_ = log.Println
	_ = os.Getenv
	_ = time.Second
)

func validateToken(string) (string, error) { return "", nil }

func docModulesSMS(app *tjo.Tjo, rootPath string) error {
` + smsUsage.code + `
	return nil
}

func docModulesEmail(ctx context.Context, app *tjo.Tjo, rootPath string) error {
` + emailUsage.code + `
	return err
}

func docModulesWebSocket(app *tjo.Tjo, rootPath string) {
` + wsUsage.code + `
}

func docModulesOTelUsage(app *tjo.Tjo, rootPath string) {
` + otelUsage.code + `
}

func docModulesOTelDB(ctx context.Context, db *sql.DB, userID int64) (*sql.Rows, error) {
` + otelDB.code + `
	return rows, err
}

func docModulesLifecycle(app *tjo.Tjo) {
` + lifecycle.code + `
}

func docExtendingCache(rootPath string) error {
` + cacheUsage.code + `
	return nil
}

func docExtendingFS(rootPath string) error {
` + fsUsage.code + `
	_, _ = fs, ok
	return nil
}

func docExtendingSMS(rootPath string) error {
` + extSMSUsage.code + `
	return nil
}

func docExtendingJobs(rootPath string) error {
` + jobUsage.code + `
	return nil
}

func docExtendingJobEnqueue(app *tjo.Tjo) error {
` + jobEnqueue.code + `
	return err
}

func docExtendingRateLimiter() *api.API {
` + rateUsage.code + `
	return apiHandler
}

func docAdminThreeLines(app *tjo.Tjo, rules admin.Authorizer, mux chi.Router) {
` + stripLeadingImports(adminThreeLines.code) + `
}

func docAdminUploads(app *tjo.Tjo, rules admin.Authorizer) error {
	_ = rules
` + uploadsCode + `
	_ = panel
	return nil
}

func docAdminOps(app *tjo.Tjo, rootPath string, panel *admin.Panel, queue *jobs.SQLQueue, workflows *jobs.Workflows) error {
` + stripLeadingImports(adminOps.code) + `
	return nil
}
`
	writeVirtual("docs/doccheck/check.go", checkSrc)
	writeVirtual("docs/doccheck/quickstart/main.go", "package main\n\n"+quickStart.code+"\n\nvar rootPath string\n")

	overlayFile := filepath.Join(tmp, "overlay.json")
	payload, err := json.Marshal(struct {
		Replace map[string]string
	}{Replace: overlay})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overlayFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(gobin, "build", "-overlay", overlayFile, "./docs/doccheck", "./docs/doccheck/quickstart")
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("documented Go examples failed to compile:\n%s", out)
	}
}

// TestDocEmailModuleTemplatesDefineBody verifies the email/welcome.*.tmpl
// snippets in docs/modules.md actually render when executed with template name
// "body", matching email/mail.go:389 and :414.
func TestDocEmailModuleTemplatesDefineBody(t *testing.T) {
	blocks := extractFencedBlocks(t, "modules.md")
	htmlBlock := findBlock(t, blocks, "Email Module > Email Templates", "html", 1)
	plainBlock := findBlock(t, blocks, "Email Module > Email Templates", "", 1)

	data := map[string]any{"name": "John"}

	ht, err := htmltemplate.New("email-html").Parse(htmlBlock.code)
	if err != nil {
		t.Fatalf("parse docs/modules.md HTML email template: %v", err)
	}
	var htmlOut bytes.Buffer
	if err := ht.ExecuteTemplate(&htmlOut, "body", data); err != nil {
		t.Errorf("docs/modules.md email/welcome.html.tmpl fails ExecuteTemplate(\"body\"): %v", err)
	} else if !strings.Contains(htmlOut.String(), "Welcome, John!") {
		t.Errorf("rendered HTML template missing expected body, got: %q", htmlOut.String())
	}

	tt, err := texttemplate.New("email-plain").Parse(plainBlock.code)
	if err != nil {
		t.Fatalf("parse docs/modules.md plain email template: %v", err)
	}
	var plainOut bytes.Buffer
	if err := tt.ExecuteTemplate(&plainOut, "body", data); err != nil {
		t.Errorf("docs/modules.md email/welcome.plain.tmpl fails ExecuteTemplate(\"body\"): %v", err)
	} else if !strings.Contains(plainOut.String(), "Welcome, John!") {
		t.Errorf("rendered plain template missing expected body, got: %q", plainOut.String())
	}

	raw, err := os.ReadFile("modules.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "views/mail/") || !strings.Contains(string(raw), "app.SendMail") {
		t.Errorf("docs/modules.md should also note that generated apps keep mail templates in views/mail/ for app.SendMail")
	}
}

// TestDocWebSocketClientProtocolMatchesHub verifies the JS snippet in
// docs/modules.md sends the message shape websocket/hub.go dispatches on
// (type: join_room, room_message, leave_room) rather than action: join/message/leave.
func TestDocWebSocketClientProtocolMatchesHub(t *testing.T) {
	blocks := extractFencedBlocks(t, "modules.md")
	jsBlock := findBlock(t, blocks, "WebSocket Module > Client-side JavaScript", "javascript", 1)

	if strings.Contains(jsBlock.code, "action:") {
		t.Errorf("docs/modules.md JS example still uses non-existent 'action' key instead of 'type':\n%s", jsBlock.code)
	}
	for _, want := range []string{"join_room", "room_message", "leave_room"} {
		if !strings.Contains(jsBlock.code, want) {
			t.Errorf("docs/modules.md JS example missing hub message type %q", want)
		}
	}
}

// TestDocAdminMountAndOpsGuard verifies docs/admin.md uses chi's mux.Mount (so
// subpaths like /admin/users do not 404) and guards tracing.Provider after
// app.New (since Provider is nil before app.New and when tracing is off).
func TestDocAdminMountAndOpsGuard(t *testing.T) {
	blocks := extractFencedBlocks(t, "admin.md")

	threeLines := findBlock(t, blocks, "Three lines", "go", 1)
	if strings.Contains(threeLines.code, `mux.Handle("/admin/"`) {
		t.Errorf("docs/admin.md still mounts admin with mux.Handle(\"/admin/\", ...), which 404s on /admin/users in chi")
	}
	if !strings.Contains(threeLines.code, `mux.Mount("/admin"`) {
		t.Errorf("docs/admin.md should mount admin with mux.Mount(\"/admin\", ...)")
	}

	// Prove the chi behaviour directly with a live admin panel.
	panel := admin.New(admin.Config{Authorizer: admin.AllowAll})
	type userRow struct{ ID int64 }
	panel.Register(admin.Resource{Model: userRow{}, Table: "users"})

	badMux := chi.NewRouter()
	badMux.Handle("/admin/", http.StripPrefix("/admin", panel.Handler("/admin")))
	badRec := httptest.NewRecorder()
	badMux.ServeHTTP(badRec, httptest.NewRequest(http.MethodGet, "/admin/users", nil))
	if badRec.Code != http.StatusNotFound {
		t.Fatalf("expected mux.Handle(\"/admin/\", ...) to 404 on /admin/users, got %d", badRec.Code)
	}

	goodMux := chi.NewRouter()
	goodMux.Mount("/admin", http.StripPrefix("/admin", panel.Handler("/admin")))
	goodRec := httptest.NewRecorder()
	goodMux.ServeHTTP(goodRec, httptest.NewRequest(http.MethodGet, "/admin/users", nil))
	if goodRec.Code == http.StatusNotFound {
		t.Fatalf("expected mux.Mount(\"/admin\", ...) to route /admin/users to the panel, got 404")
	}

	// Verify otel.NewModule() starts with nil Provider, and docs/admin.md runs
	// tjo.New before guarding tracing.Provider != nil.
	if m := otel.NewModule(); m.Provider != nil {
		t.Fatalf("expected otel.NewModule().Provider to be nil before tjo.New")
	}
	opsBlock := findBlock(t, blocks, "The ops dashboard", "go", 1)
	newIdx := strings.Index(opsBlock.code, "tjo.New(")
	provIdx := strings.Index(opsBlock.code, "tracing.Provider")
	if newIdx < 0 || provIdx < 0 || newIdx > provIdx {
		t.Errorf("docs/admin.md ops dashboard example must call tjo.New(...) before reading tracing.Provider")
	}
	if !strings.Contains(opsBlock.code, "tracing.Provider != nil") {
		t.Errorf("docs/admin.md ops dashboard example must guard tracing.Provider != nil before calling TracerProvider()")
	}
}

// TestDocsDoNotAdvertiseBadgerSessionStore guards issue #324: config/config.go
// rejects SESSION_TYPE=badger at startup (only cookie, redis and database exist),
// so docs must not claim Badger is a session backend.
func TestDocsDoNotAdvertiseBadgerSessionStore(t *testing.T) {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}

	checks := []struct {
		rel string
		bad *regexp.Regexp
	}{
		{
			rel: "docs/configuration.md",
			bad: regexp.MustCompile(`(?i)\*\*badger\*\*:.*session`),
		},
		{
			rel: "docs/framework-comparison.md",
			bad: regexp.MustCompile(`(?i)Session Stores\s*\|[^|\n]*Badger`),
		},
		{
			rel: "llms.txt",
			bad: regexp.MustCompile("(?i)`cache`,\\s*`session`:\\s*Redis and Badger"),
		},
		{
			rel: "AGENTS.md",
			bad: regexp.MustCompile("(?i)`cache/`,\\s*`session/`\\s*\\|\\s*Redis and Badger"),
		},
		{
			rel: "skills/tjo/reference/packages.md",
			bad: regexp.MustCompile("(?i)`session`\\s*\\|[^|\n]*Badger"),
		},
	}

	for _, c := range checks {
		body, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(c.rel)))
		if err != nil {
			t.Fatalf("read %s: %v", c.rel, err)
		}
		if match := c.bad.FindString(string(body)); match != "" {
			t.Errorf("%s still advertises Badger as a session store: %q", c.rel, match)
		}
	}
}
