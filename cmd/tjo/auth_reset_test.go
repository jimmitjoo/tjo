package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/core"
)

// TestMakeAuthGeneratedTestsRun scaffolds a real app with `tjo make auth`
// against this checkout of the framework and runs the generated auth handler
// tests (including TestResettingPassword) through the router with real
// migrations and views (#246).
func TestMakeAuthGeneratedTestsRun(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go toolchain")
	}

	framework, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	rootGoSum, err := os.ReadFile(filepath.Join(framework, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	rootGoMod, err := os.ReadFile(filepath.Join(framework, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	goDirective := "go 1.26.0"
	for _, line := range strings.Split(string(rootGoMod), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "go ") {
			goDirective = strings.TrimSpace(line)
			break
		}
	}

	work := t.TempDir()
	appDir := filepath.Join(work, "authdemo")
	if err := extractSkeleton(appDir); err != nil {
		t.Fatalf("extractSkeleton: %v", err)
	}

	envTpl, err := templateFS.ReadFile("templates/env.txt")
	if err != nil {
		t.Fatalf("read env.txt: %v", err)
	}
	envContent := strings.ReplaceAll(string(envTpl), "${APP_NAME}", "authdemo")
	envContent = strings.ReplaceAll(envContent, "${KEY}", "0123456789abcdef0123456789abcdef")
	envContent = strings.ReplaceAll(envContent, "DATABASE_TYPE=", "DATABASE_TYPE=sqlite")
	envContent = strings.ReplaceAll(envContent, "DATABASE_NAME=", "DATABASE_NAME=authdemo")
	if err := os.WriteFile(filepath.Join(appDir, ".env"), []byte(envContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Same minimal dependency set as saas_billing_test.go (already in root go.mod).
	gomod := "module authdemo\n\n" + goDirective + "\n\n" +
		"require (\n" +
		"\tgithub.com/go-chi/chi/v5 v5.3.1\n" +
		"\tgithub.com/jimmitjoo/tjo v0.0.0\n" +
		"\tgithub.com/joho/godotenv v1.5.1\n" +
		")\n\n" +
		"replace github.com/jimmitjoo/tjo => " + framework + "\n"
	if err := os.WriteFile(filepath.Join(appDir, "go.mod"), []byte(gomod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "go.sum"), rootGoSum, 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DATABASE_TYPE", "sqlite")
	origAppURL := appUrl
	appUrl = "authdemo"
	t.Cleanup(func() { appUrl = origAppURL })

	origCfg := cfg
	cfg = &core.CLIConfig{
		RootPath: appDir,
		DBType:   "sqlite",
		Config: &config.Config{
			Database: config.DatabaseConfig{Type: "sqlite", Name: "authdemo"},
		},
	}
	t.Cleanup(func() { cfg = origCfg })

	t.Chdir(appDir)
	updateSource()
	if err := doAuth(); err != nil {
		t.Fatalf("doAuth: %v", err)
	}
	// totp-handlers.go imports github.com/pquerna/otp which is not in the root
	// go.sum; remove it so this test compiles completely offline (GOPROXY=off).
	_ = os.Remove(filepath.Join(appDir, "handlers/totp-handlers.go"))

	env := append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off")
	cmd := exec.Command("go", "test", "-race", "-count=1", "-v", "./handlers")
	cmd.Dir = appDir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("generated auth handler tests failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "--- PASS: TestResettingPassword") {
		t.Fatalf("TestResettingPassword did not run or pass:\n%s", out)
	}
}
