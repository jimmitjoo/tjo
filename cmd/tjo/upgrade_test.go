package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestUpgradeEndToEndFromOlderVersionBuildsAndPassesTests(t *testing.T) {
	dir := t.TempDir()
	framework, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	sum, err := os.ReadFile(filepath.Join(framework, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}

	write := func(rel, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	origGoMod := `module demoapp

go 1.24.0

require (
	github.com/CloudyKit/jet/v6 v6.2.0
	github.com/go-chi/chi/v5 v5.2.3
	github.com/jimmitjoo/tjo v0.16.0
	github.com/jimmitjoo/tjo/email v0.14.0
)

replace github.com/jimmitjoo/tjo => ` + framework + "\n"

	// Legacy Go file using removed/renamed pre-v0.17 APIs and an unused jet import.
	origLegacyGo := `package legacy

import (
	"context"
	"net/http"

	"github.com/CloudyKit/jet/v6"
	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/filesystems"
)

type Handler struct {
	App *tjo.Tjo
}

func (h *Handler) Middleware(next http.Handler) http.Handler {
	return h.App.NoSurf(next)
}

func (h *Handler) DSN() string {
	return h.App.BuildDSN()
}

func (h *Handler) Token() string {
	return h.App.RandomString(16)
}

func (h *Handler) Clean(in string) string {
	return h.App.SanitizeHTML(in)
}

func (h *Handler) RespondJSON(w http.ResponseWriter, payload any) error {
	return h.App.WriteJson(w, http.StatusOK, payload)
}

func (h *Handler) RenderHome(w http.ResponseWriter, r *http.Request) error {
	return h.App.HTTP.Render.Page(w, r, "home", nil, map[string]string{"ok": "yes"})
}

func (h *Handler) RenderAbout(w http.ResponseWriter, r *http.Request) error {
	return h.App.HTTP.Render.GoPage(w, r, "about", nil)
}

func (h *Handler) SaveAndRead(ctx context.Context, fs filesystems.FS, path, folder string) error {
	if err := fs.PutContext(ctx, path, folder); err != nil {
		return err
	}
	return fs.GetContext(ctx, folder, path)
}
`

	// No "context" import: the migrate-context rewrite adds it.
	legacyMigrateGo := `package legacy

import "github.com/jimmitjoo/tjo"

func Migrations(app *tjo.Tjo, dsn string) error {
	if err := app.Migrate(); err != nil {
		return err
	}
	if err := app.MigrateUp(dsn); err != nil {
		return err
	}
	if err := app.Steps(-1, dsn); err != nil {
		return err
	}
	if err := app.MigrateForce(dsn); err != nil {
		return err
	}
	db, err := app.OpenDB("sqlite", dsn)
	if err != nil {
		return err
	}
	db.Close()
	return app.MigrateDownAll(dsn)
}
`

	legacyTestGo := `package legacy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/config"
)

func TestUpgradedLegacyCodeWorks(t *testing.T) {
	app := &tjo.Tjo{
		RootPath: "/srv/demo",
		Config: &config.Config{
			Database: config.DatabaseConfig{Type: "sqlite", Name: "demo.db"},
		},
	}
	h := &Handler{App: app}

	if got := h.DSN(); got != "/srv/demo/data/demo.db" {
		t.Fatalf("DSN() = %q, want /srv/demo/data/demo.db", got)
	}
	if tok := h.Token(); len(tok) != 16 {
		t.Fatalf("len(Token()) = %d, want 16", len(tok))
	}
	if got := h.Clean("<script>alert(1)</script><b>ok</b>"); strings.Contains(got, "<script>") {
		t.Fatalf("Clean() left script tag: %q", got)
	}

	rec := httptest.NewRecorder()
	if err := h.RespondJSON(rec, map[string]string{"status": "ok"}); err != nil {
		t.Fatalf("RespondJSON: %v", err)
	}
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ok") {
		t.Fatalf("RespondJSON = %d %q", rec.Code, rec.Body.String())
	}
}
`

	write("go.mod", origGoMod)
	write("go.sum", string(sum))
	write("legacy/legacy.go", origLegacyGo)
	write("legacy/migrate.go", legacyMigrateGo)
	write("legacy/legacy_test.go", legacyTestGo)

	runGo := func(args ...string) ([]byte, error) {
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off")
		return cmd.CombinedOutput()
	}

	// Fail-first proof: before `tjo upgrade`, the legacy app cannot compile.
	if out, err := runGo("build", "./..."); err == nil {
		t.Fatalf("expected legacy pre-v0.17 app to fail go build before upgrade, but it succeeded:\n%s", out)
	}

	// 1. --dry-run reports planned changes and changelog steps without touching disk.
	var stdout, stderr bytes.Buffer
	if err := doUpgrade(dir, []string{"--dry-run", "--to", "v0.24.0"}, &stdout, &stderr); err != nil {
		t.Fatalf("doUpgrade --dry-run: %v", err)
	}
	dryOut := stdout.String()
	for _, want := range []string{
		"Upgrade dry-run: v0.16.0 -> v0.24.0",
		"shim-csrf",
		"shim-dsn",
		"shim-core",
		"helper-api",
		"helper-sanitize",
		"fs-context",
		"render-page",
		"one-module",
		"drop-jet",
		"migrate-context",
		"v0.17.0:",
		"v0.23.0:",
		"v0.24.0:",
		"Dry run complete; no files were modified.",
	} {
		if !strings.Contains(dryOut, want) {
			t.Errorf("dry-run output missing %q:\n%s", want, dryOut)
		}
	}
	if strings.Contains(dryOut, "  v0.15.0:") || strings.Contains(dryOut, "  v0.16.0:") {
		t.Errorf("dry-run output included notes for <= current version v0.16.0:\n%s", dryOut)
	}
	if gotMod, _ := os.ReadFile(filepath.Join(dir, "go.mod")); string(gotMod) != origGoMod {
		t.Fatal("--dry-run modified go.mod")
	}
	if gotGo, _ := os.ReadFile(filepath.Join(dir, "legacy", "legacy.go")); string(gotGo) != origLegacyGo {
		t.Fatal("--dry-run modified legacy/legacy.go")
	}

	// 2. Apply upgrade.
	stdout.Reset()
	stderr.Reset()
	if err := doUpgrade(dir, []string{"--to", "v0.24.0"}, &stdout, &stderr); err != nil {
		t.Fatalf("doUpgrade: %v", err)
	}

	gotModBytes, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	gotMod := string(gotModBytes)
	if !strings.Contains(gotMod, "go 1.26.0") ||
		!strings.Contains(gotMod, "github.com/jimmitjoo/tjo v0.24.0") ||
		strings.Contains(gotMod, "github.com/jimmitjoo/tjo/email") ||
		strings.Contains(gotMod, jetImportPath) ||
		!strings.Contains(gotMod, "replace github.com/jimmitjoo/tjo =>") {
		t.Fatalf("unexpected upgraded go.mod:\n%s", gotMod)
	}

	// 3. Upgraded app builds, vets, and passes race tests.
	for _, args := range [][]string{
		{"build", "./..."},
		{"vet", "./..."},
		{"test", goTestTimeout(t), "-race", "./..."},
	} {
		if out, err := runGo(args...); err != nil {
			gotSrc, _ := os.ReadFile(filepath.Join(dir, "legacy", "legacy.go"))
			t.Fatalf("go %v failed after upgrade: %v\n%s\n--- legacy.go ---\n%s", args, err, out, gotSrc)
		}
	}

	gotMigrate, err := os.ReadFile(filepath.Join(dir, "legacy", "migrate.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"context"`, "app.Migrate(context.TODO())", "app.MigrateUp(context.TODO(), dsn)",
		"app.MigrateSteps(context.TODO(), -1, dsn)", "app.MigrateForce(context.TODO(), dsn)",
		`app.OpenDB(context.TODO(), "sqlite", dsn)`, "app.MigrateDownAll(context.TODO(), dsn)"} {
		if !strings.Contains(string(gotMigrate), want) {
			t.Errorf("upgraded legacy/migrate.go lacks %q:\n%s", want, gotMigrate)
		}
	}

	// 4. Second run is idempotent.
	stdout.Reset()
	stderr.Reset()
	if err := doUpgrade(dir, []string{"--to", "v0.24.0"}, &stdout, &stderr); err != nil {
		t.Fatalf("second doUpgrade: %v", err)
	}
	if !strings.Contains(stdout.String(), "Mechanical changes: none") {
		t.Fatalf("second upgrade was not idempotent:\n%s", stdout.String())
	}
}

func TestUpgradePreviousMinorGeneratedAppBuildsAndPassesTests(t *testing.T) {
	dir := t.TempDir()
	framework, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	sum, err := os.ReadFile(filepath.Join(framework, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}

	dbGo, err := skeletonFS.ReadFile("skeleton/data/db.go.txt")
	if err != nil {
		t.Fatal(err)
	}
	modelsGo, err := skeletonFS.ReadFile("skeleton/data/models.go.txt")
	if err != nil {
		t.Fatal(err)
	}
	write := func(rel, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module prevapp\n\ngo 1.26.0\n\nrequire github.com/jimmitjoo/tjo v0.23.0\n\nreplace github.com/jimmitjoo/tjo => "+framework+"\n")
	write("go.sum", string(sum))
	write("data/db.go", string(dbGo))
	write("data/models.go", string(modelsGo))

	var stdout, stderr bytes.Buffer
	if err := doUpgrade(dir, []string{"--to", "v0.24.0"}, &stdout, &stderr); err != nil {
		t.Fatalf("doUpgrade v0.23.0 -> v0.24.0: %v", err)
	}
	out := stdout.String()
	if !strings.Contains(out, "v0.24.0:") || strings.Contains(out, "  v0.23.0:") {
		t.Fatalf("expected only v0.24.0 notes when upgrading from v0.23.0, got:\n%s", out)
	}

	for _, args := range [][]string{{"build", "./..."}, {"vet", "./..."}, {"test", goTestTimeout(t), "-race", "./..."}} {
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off")
		if cmdOut, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %v failed: %v\n%s", args, err, cmdOut)
		}
	}
}

func TestUpgradeRunsGoGetAndGoInstallTogether(t *testing.T) {
	dir := t.TempDir()
	goMod := `module hostedapp

go 1.26.0

require (
	github.com/jimmitjoo/tjo v0.14.0
	github.com/jimmitjoo/tjo/email v0.14.0
	github.com/jimmitjoo/tjo/otel v0.14.0
)
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}

	var calls []string
	origExec := upgradeExec
	upgradeExec = func(execDir, name string, args ...string) error {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return nil
	}
	t.Cleanup(func() { upgradeExec = origExec })

	var stdout, stderr bytes.Buffer
	if err := doUpgrade(dir, []string{"--to", "v0.24.0"}, &stdout, &stderr); err != nil {
		t.Fatalf("doUpgrade: %v", err)
	}

	want := []string{
		"go get github.com/jimmitjoo/tjo@v0.24.0 github.com/jimmitjoo/tjo/email@none github.com/jimmitjoo/tjo/otel@none",
		"go mod tidy",
		"go install github.com/jimmitjoo/tjo/cmd/tjo@v0.24.0",
	}
	if len(calls) != len(want) {
		t.Fatalf("exec calls = %q, want %q", calls, want)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Errorf("call[%d] = %q, want %q", i, calls[i], want[i])
		}
	}

	// Second run on an already-upgraded module must be a no-op with 0 go commands.
	calls = nil
	stdout.Reset()
	if err := doUpgrade(dir, []string{"--to", "v0.24.0"}, &stdout, &stderr); err != nil {
		t.Fatalf("second doUpgrade: %v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("expected 0 exec calls on already-upgraded module, got %q", calls)
	}

	calls = nil
	if err := doUpgrade(dir, []string{"--to", "v0.24.0", "--no-get", "--no-cli"}, &stdout, &stderr); err != nil {
		t.Fatalf("doUpgrade --no-get --no-cli: %v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("expected 0 exec calls with --no-get --no-cli, got %q", calls)
	}
}

func TestUpgradeManualWarningsPreserveNonNilJetVars(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("go.mod", "module warnapp\n\ngo 1.26.0\n\nrequire (\n\tgithub.com/CloudyKit/jet/v6 v6.2.0\n\tgithub.com/jimmitjoo/tjo v0.16.0\n)\n")
	write("views/home.jet", "<h1>hi</h1>\n")
	src := `package main

import (
	"net/http"

	"github.com/CloudyKit/jet/v6"
	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/otel"
	"github.com/jimmitjoo/tjo/security"
)

func f(app *tjo.Tjo, w http.ResponseWriter, r *http.Request) {
	vars := make(jet.VarMap)
	_ = app.HTTP.Render.Page(w, r, "home", vars, nil)
	_ = security.SecureMiddleware
	_ = otel.ExporterZipkin
}
`
	write("main.go", src)

	var stdout, stderr bytes.Buffer
	if err := doUpgrade(dir, []string{"--to", "v0.24.0", "--no-get", "--no-cli"}, &stdout, &stderr); err != nil {
		t.Fatalf("doUpgrade: %v", err)
	}
	out := stdout.String()
	for _, want := range []string{
		"views/home.jet",
		"5-argument Render.Page has non-nil Jet vars",
		"SecureMiddleware",
		"Zipkin",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("expected warning mentioning %q, got:\n%s", want, out)
		}
	}
	gotMod, _ := os.ReadFile(filepath.Join(dir, "go.mod"))
	if !strings.Contains(string(gotMod), jetImportPath) {
		t.Fatalf("go.mod dropped %s while jet.VarMap is still used:\n%s", jetImportPath, gotMod)
	}
}

// What v0.24.0 removed is named where a project still uses it: the
// standard-library loggers on Logging, and the table copy of an in-memory job
// queue. An Error method on anything else is left alone (#178).
func TestUpgradeWarnsAboutWhatV024Removed(t *testing.T) {
	// v0.23.0 is in the module cache, so its types resolve; v99.0.0 does not
	// exist, which leaves only the names to go by.
	for _, version := range []string{"v0.23.0", "v99.0.0"} {
		t.Run(version, func(t *testing.T) { testUpgradeWarnsAboutWhatV024Removed(t, version) })
	}
}

func testUpgradeWarnsAboutWhatV024Removed(t *testing.T, version string) {
	dir := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module warnapp\n\ngo 1.26.0\n\nrequire github.com/jimmitjoo/tjo "+version+"\n")
	write("main.go", `package main

import (
	"database/sql"
	"errors"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/jobs"
)

func f(app *tjo.Tjo, jm *jobs.JobManager, db *sql.DB) {
	app.Logging.Error.Println("failed")
	app.Logging.Info.Printf("started %d", 1)
	_ = jm.SetPersistence(db)
	_ = jobs.ManagerConfig{EnablePersistence: true}
	_ = errors.New("x").Error()
}
`)

	var stdout, stderr bytes.Buffer
	if err := doUpgrade(dir, []string{"--to", "v0.24.0", "--no-get", "--no-cli"}, &stdout, &stderr); err != nil {
		t.Fatalf("doUpgrade: %v", err)
	}
	out := stdout.String()
	for _, want := range []string{
		"main.go:12", "main.go:13", "Logging.Logger",
		"main.go:14", "SetPersistence",
		"main.go:15", "EnablePersistence",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("expected the warnings to mention %q, got:\n%s", want, out)
		}
	}
	if strings.Contains(out, "main.go:16") {
		t.Errorf("error.Error() is not the removed logger, got:\n%s", out)
	}
}

func TestUpgradeRejectsBadFlagsAndNonTjoProjects(t *testing.T) {
	var stdout, stderr bytes.Buffer
	dir := t.TempDir()

	if err := doUpgrade(dir, []string{"--bogus"}, &stdout, &stderr); err == nil {
		t.Fatal("expected error for unknown flag")
	}
	if err := doUpgrade(dir, []string{"--to", "not-a-version"}, &stdout, &stderr); err == nil {
		t.Fatal("expected error for invalid --to version")
	}
	if err := doUpgrade(dir, []string{"--to", "v0.24.0"}, &stdout, &stderr); err == nil {
		t.Fatal("expected error when go.mod is missing")
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module plain\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := doUpgrade(dir, []string{"--to", "v0.24.0"}, &stdout, &stderr); err == nil {
		t.Fatal("expected error when go.mod does not require github.com/jimmitjoo/tjo")
	}
}

func TestUpgradeNotesCoverEveryChangelogUpgradingSection(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	have := make(map[string]bool, len(upgradeReleaseNotes))
	for _, rel := range upgradeReleaseNotes {
		have[rel.Version] = true
	}

	releaseRe := regexp.MustCompile(`^## \[(\d+\.\d+\.\d+)\]`)
	var current string
	for _, line := range strings.Split(string(raw), "\n") {
		if m := releaseRe.FindStringSubmatch(line); m != nil {
			current = "v" + m[1]
			continue
		}
		if strings.HasPrefix(line, "### Upgrading from ") && current != "" {
			v, err := parseSemver(current)
			if err != nil {
				continue
			}
			v015, _ := parseSemver("v0.15.0")
			if v.compare(v015) >= 0 && !have[current] {
				t.Errorf("CHANGELOG.md has an Upgrading section for %s, but upgradeReleaseNotes does not include it", current)
			}
		}
	}
}

func TestUpgradeSkipsNonTjoReceiversAndPreservesLineNumbers(t *testing.T) {
	dir := t.TempDir()
	framework, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	sum, err := os.ReadFile(filepath.Join(framework, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}

	write := func(rel, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("go.mod", "module usertypes\n\ngo 1.26.0\n\nrequire github.com/jimmitjoo/tjo v0.16.0\n\nreplace github.com/jimmitjoo/tjo => "+framework+"\n")
	write("go.sum", string(sum))

	// User-owned types whose method names intentionally collide with tjo legacy names
	// (including an sqlx-shaped GetContext) alongside real tjo receivers in the same package.
	userOnlyGo := `package main

import (
	"context"
	"net/http"
)

type store struct{}

func (store) GetContext(ctx context.Context, key string) string          { return key }
func (store) PutContext(ctx context.Context, key, val string) error      { return nil }
func (store) ListContext(ctx context.Context, prefix string) []string    { return nil }
func (store) DeleteContext(ctx context.Context, key string) error        { return nil }

type sqlxDB struct{}

func (*sqlxDB) GetContext(ctx context.Context, dest any, q string, args ...any) error { return nil }

type enc struct{}

func (enc) ReadJson(v any) error  { return nil }
func (enc) WriteJson(v any) error { return nil }
func (enc) WriteXML(v any) error  { return nil }

type myApp struct{}

func (myApp) NoSurf(next http.Handler) http.Handler         { return next }
func (myApp) BuildDSN() string                              { return "dsn" }
func (myApp) RandomString(n int) string                     { return "abc" }
func (myApp) CreateDirIfNotExists(p string) error           { return nil }
func (myApp) CreateFileIfNotExists(p string) error          { return nil }
func (myApp) SanitizeHTML(s string) string                  { return s }
func (myApp) SanitizeRichText(s string) string              { return s }

type myMigrator struct{}

func (myMigrator) Migrate() error                  { return nil }
func (myMigrator) MigrateUp(dsn string) error      { return nil }
func (myMigrator) Steps(n int, dsn string) error   { return nil }
func (myMigrator) OpenDB(t, dsn string) (any, error) { return nil, nil }

type myRender struct{}

func (myRender) GoPage(w http.ResponseWriter, r *http.Request, v string, d any) error { return nil }
func (myRender) Page(w http.ResponseWriter, r *http.Request, v string, vars, d any) error {
	return nil
}

func useOwnTypes(w http.ResponseWriter, r *http.Request) {
	ctx := context.Background()
	var s store
	_ = s.GetContext(ctx, "k")
	_ = s.PutContext(ctx, "k", "v")
	_ = s.ListContext(ctx, "p")
	_ = s.DeleteContext(ctx, "k")

	var db sqlxDB
	var out string
	_ = db.GetContext(ctx, &out, "SELECT 1", 42)

	var e enc
	_ = e.ReadJson(&out)
	_ = e.WriteJson(1)
	_ = e.WriteXML(1)

	var a myApp
	_ = a.NoSurf(http.NotFoundHandler())
	_ = a.BuildDSN()
	_ = a.RandomString(8)
	_ = a.CreateDirIfNotExists("/tmp/x")
	_ = a.CreateFileIfNotExists("/tmp/y")
	_ = a.SanitizeHTML("<b>x</b>")
	_ = a.SanitizeRichText("<b>x</b>")

	var m myMigrator
	_ = m.Migrate()
	_ = m.MigrateUp("dsn")
	_ = m.Steps(1, "dsn")
	_, _ = m.OpenDB("sqlite", "dsn")

	var render myRender
	_ = render.GoPage(w, r, "home", nil)
	_ = render.Page(w, r, "home", nil, nil)
}

func main() {}
`
	tjoMixedGo := `package main

import (
	"context"
	"net/http"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/filesystems"
)

type embeddedApp struct {
	*tjo.Tjo
}

func useRealTjo(ctx context.Context, app *tjo.Tjo, emb *embeddedApp, fs filesystems.FS, w http.ResponseWriter, r *http.Request) error {
	_ = app.NoSurf(http.NotFoundHandler())
	_ = app.BuildDSN()
	_ = app.RandomString(8)
	_ = app.SanitizeHTML("<b>ok</b>")
	_ = app.WriteJson(w, http.StatusOK, map[string]string{"ok": "1"})
	_ = app.HTTP.Render.GoPage(w, r, "home", nil)
	_ = app.HTTP.Render.Page(w, r, "home", nil, nil)
	_ = emb.BuildDSN()
	_ = emb.Migrate()
	_ = app.Migrate(ctx)
	return fs.GetContext(ctx, "k", "dst")
}
`
	write("user_only.go", userOnlyGo)
	write("tjo_mixed.go", tjoMixedGo)

	var stdout, stderr bytes.Buffer
	if err := doUpgrade(dir, []string{"--to", "v0.24.0"}, &stdout, &stderr); err != nil {
		t.Fatalf("doUpgrade: %v", err)
	}

	gotUser, err := os.ReadFile(filepath.Join(dir, "user_only.go"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotUser) != userOnlyGo {
		t.Fatalf("user_only.go was modified for non-tjo receivers!\n--- got ---\n%s", gotUser)
	}

	// Verify every reported change for tjo_mixed.go includes a line number (>0),
	// and user_only.go produced zero changes and zero warnings.
	out := stdout.String()
	if strings.Contains(out, "user_only.go") {
		t.Fatalf("expected user_only.go to have zero changes or warnings, got:\n%s", out)
	}
	noLineRe := regexp.MustCompile(`(?m)^\s*-\s+tjo_mixed\.go\s+\[`)
	if noLineRe.MatchString(out) {
		t.Fatalf("expected every tjo_mixed.go change to include a line number, got:\n%s", out)
	}
	for _, want := range []string{
		"tjo_mixed.go:16 [shim-csrf]",
		"tjo_mixed.go:17 [shim-dsn]",
		"tjo_mixed.go:18 [shim-core]",
		"tjo_mixed.go:19 [helper-sanitize]",
		"tjo_mixed.go:20 [helper-api]",
		"tjo_mixed.go:21 [render-page]",
		"tjo_mixed.go:22 [render-page]",
		"tjo_mixed.go:23 [shim-dsn]",
		"tjo_mixed.go:24 [migrate-context]",
		"tjo_mixed.go:26 [fs-context]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("upgrade output missing %q:\n%s", want, out)
		}
	}
	// A call that already passes a context is left alone.
	if strings.Contains(out, "tjo_mixed.go:25 ") {
		t.Errorf("app.Migrate(ctx) was rewritten again:\n%s", out)
	}

	// The combined package must compile and vet cleanly.
	for _, args := range [][]string{{"build", "./..."}, {"vet", "./..."}} {
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off")
		if cmdOut, err := cmd.CombinedOutput(); err != nil {
			gotMixed, _ := os.ReadFile(filepath.Join(dir, "tjo_mixed.go"))
			t.Fatalf("go %v failed: %v\n%s\n--- tjo_mixed.go ---\n%s", args, err, cmdOut, gotMixed)
		}
	}
}

func TestUpgradePreservesMultiLineReplaceAndExcludeBlocks(t *testing.T) {
	dir := t.TempDir()
	origMod := `module replaceapp

// keep module comment
go 1.24.0

require (
	// keep require comment
	github.com/jimmitjoo/tjo v0.16.0
	github.com/jimmitjoo/tjo/email v0.14.0
)

replace (
	// keep replace comment
	github.com/jimmitjoo/tjo v0.16.0 => ../tjo
	github.com/jimmitjoo/tjo/email v0.14.0 => ../tjo/email
	example.com/other => ../other
)

exclude (
	github.com/jimmitjoo/tjo v0.13.0
)
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(origMod), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := doUpgrade(dir, []string{"--to", "v0.24.0"}, &stdout, &stderr); err != nil {
		t.Fatalf("doUpgrade: %v", err)
	}

	gotBytes, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)

	for _, mustKeep := range []string{
		"// keep module comment",
		"go 1.26.0",
		"// keep require comment",
		"\tgithub.com/jimmitjoo/tjo v0.24.0",
		"// keep replace comment",
		"\tgithub.com/jimmitjoo/tjo v0.16.0 => ../tjo",
		"\tgithub.com/jimmitjoo/tjo/email v0.14.0 => ../tjo/email",
		"\texample.com/other => ../other",
		"exclude (\n\tgithub.com/jimmitjoo/tjo v0.13.0\n)",
	} {
		if !strings.Contains(got, mustKeep) {
			t.Errorf("go.mod lost expected content %q:\n%s", mustKeep, got)
		}
	}
	if strings.Contains(got, "\tgithub.com/jimmitjoo/tjo/email v0.14.0\n") {
		t.Errorf("go.mod did not drop folded submodule require:\n%s", got)
	}

	// Summary must report removing tjo/email only once (the require line, not the replace line).
	out := stdout.String()
	if gotCount := strings.Count(out, "remove folded submodule require github.com/jimmitjoo/tjo/email"); gotCount != 1 {
		t.Errorf("expected folded submodule removal once, got %d:\n%s", gotCount, out)
	}
	if gotCount := strings.Count(out, "bump github.com/jimmitjoo/tjo v0.16.0 -> v0.24.0"); gotCount != 1 {
		t.Errorf("expected tjo version bump once, got %d:\n%s", gotCount, out)
	}
}
