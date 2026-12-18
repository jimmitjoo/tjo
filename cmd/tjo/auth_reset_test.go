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

	// Reuse the root go.mod's resolved dependency versions (swapping only the
	// module path and replacing github.com/jimmitjoo/tjo with the local checkout)
	// so every transitive requirement matches CI's module cache under GOPROXY=off.
	gomod := strings.Replace(string(rootGoMod), "module github.com/jimmitjoo/tjo", "module authdemo", 1) +
		"\nrequire github.com/jimmitjoo/tjo v0.0.0\n" +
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
	// Run with -count=2 so multiple test apps in one process verify ResetTokens,
	// Identities, and rememberStore do not cache a closed *sql.DB across apps (#262).
	cmd := exec.Command("go", "test", "-race", "-count=2", "-v", "./handlers", "./middleware")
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
