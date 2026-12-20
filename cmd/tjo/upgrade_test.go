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
		{"test", "-race", "./..."},
	} {
		if out, err := runGo(args...); err != nil {
			gotSrc, _ := os.ReadFile(filepath.Join(dir, "legacy", "legacy.go"))
			t.Fatalf("go %v failed after upgrade: %v\n%s\n--- legacy.go ---\n%s", args, err, out, gotSrc)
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

	for _, args := range [][]string{{"build", "./..."}, {"vet", "./..."}, {"test", "-race", "./..."}} {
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
