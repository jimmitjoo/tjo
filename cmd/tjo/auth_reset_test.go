package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
	appDir := scaffoldAuthAppForTest(t)
	// totp-handlers.go imports github.com/pquerna/otp which is not in the root
	// go.sum; remove it, and the tests of it, so this test compiles completely
	// offline (GOPROXY=off). TestMakeAuthTwoFactorTestsRun runs those.
	_ = os.Remove(filepath.Join(appDir, "handlers/totp-handlers.go"))
	_ = os.Remove(filepath.Join(appDir, "handlers/totp_test.go"))

	env := append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off")
	// Run with -count=2 so multiple test apps in one process verify ResetTokens,
	// Identities, and rememberStore do not cache a closed *sql.DB across apps (#262).
	cmd := exec.Command("go", "test", goTestTimeout(t), "-race", "-count=2", "-v", "./handlers", "./middleware")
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

// TestMakeAuthGeneratedTestsRunOnExternalDatabases verifies that the generated
// handlers/auth_test.go skips with an actionable hint when TJOTEST_DATABASE_URL
// is unset on PostgreSQL/MySQL/MariaDB projects, and passes every generated
// auth test against a real database when TJOTEST_DATABASE_URL is set (#401).
func TestMakeAuthGeneratedTestsRunOnExternalDatabases(t *testing.T) {
	engines := []struct {
		name    string
		dbType  string
		dialect string
		env     string
	}{
		{name: "postgres", dbType: "postgres", dialect: "postgres", env: "TJO_TEST_POSTGRES_DSN"},
		{name: "mysql", dbType: "mysql", dialect: "mysql", env: "TJO_TEST_MYSQL_DSN"},
		{name: "mariadb", dbType: "mariadb", dialect: "mysql", env: "TJO_TEST_MARIADB_DSN"},
	}

	for _, eng := range engines {
		t.Run(eng.name, func(t *testing.T) {
			dsn := os.Getenv(eng.env)
			if dsn == "" {
				t.Skip(eng.env + " is not set")
			}

			appDir := scaffoldAuthAppForTest(t)
			_ = os.Remove(filepath.Join(appDir, "handlers/totp-handlers.go"))
			_ = os.Remove(filepath.Join(appDir, "handlers/totp_test.go"))

			// Point .env and migrations at the target engine, matching a project
			// created with `tjo new -d <engine>` + `tjo make auth`.
			envBytes, err := os.ReadFile(filepath.Join(appDir, ".env"))
			if err != nil {
				t.Fatal(err)
			}
			updatedEnv := strings.Replace(string(envBytes), "DATABASE_TYPE=sqlite", "DATABASE_TYPE="+eng.dbType, 1)
			if err := os.WriteFile(filepath.Join(appDir, ".env"), []byte(updatedEnv), 0o644); err != nil {
				t.Fatal(err)
			}

			migDir := filepath.Join(appDir, "migrations")
			entries, err := os.ReadDir(migDir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".sql") {
					_ = os.Remove(filepath.Join(migDir, e.Name()))
				}
			}
			for _, dir := range []string{"up", "down"} {
				data, err := templateFS.ReadFile("templates/migrations/auth_tables." + eng.dialect + "." + dir + ".sql")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(migDir, "1_auth_tables."+dir+".sql"), data, 0o644); err != nil {
					t.Fatal(err)
				}
			}

			// Without TJOTEST_DATABASE_URL, the generated tests skip cleanly.
			skipCmd := exec.Command("go", "test", goTestTimeout(t), "-count=1", "-v", "./handlers")
			skipCmd.Dir = appDir
			skipCmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off", "TJOTEST_DATABASE_URL=")
			skipOut, err := skipCmd.CombinedOutput()
			if err != nil {
				t.Fatalf("expected skip without TJOTEST_DATABASE_URL, got error: %v\n%s", err, skipOut)
			}
			if !strings.Contains(string(skipOut), "set TJOTEST_DATABASE_URL") {
				t.Fatalf("expected TJOTEST_DATABASE_URL skip hint:\n%s", skipOut)
			}

			// With TJOTEST_DATABASE_URL, every generated auth test runs and passes.
			runCmd := exec.Command("go", "test", goTestTimeout(t), "-race", "-count=1", "-v", "./handlers")
			runCmd.Dir = appDir
			runCmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off", "TJOTEST_DATABASE_URL="+dsn)
			runOut, err := runCmd.CombinedOutput()
			if err != nil {
				t.Fatalf("generated auth handler tests failed on %s: %v\n%s", eng.name, err, runOut)
			}
			for _, name := range []string{
				"TestRegisteringSendsAnActivationLink",
				"TestARegistrationWithErrorsComesBackWithThem",
				"TestLoggingIn",
				"TestResettingPassword",
			} {
				if !strings.Contains(string(runOut), "--- PASS: "+name) {
					t.Errorf("%s did not pass on %s:\n%s", name, eng.name, runOut)
				}
			}
		})
	}
}

// TestMakeAuthTwoFactorTestsRun runs the generated 2FA tests, which follow
// every redirect and link of turning 2FA on and off to a page that answers.
// The handlers sent people to /user/settings, which no generated app has, so
// both ended on a 404 (#254).
//
// The handlers need github.com/pquerna/otp, which the root module does not
// require, so this one fetches it and is skipped under -short. The CI scaffold
// job runs the same generated tests for every starter after make auth.
func TestMakeAuthTwoFactorTestsRun(t *testing.T) {
	if testing.Short() {
		t.Skip("fetches github.com/pquerna/otp; the scaffold job covers it in CI")
	}
	appDir := scaffoldAuthAppForTest(t)

	tpl, err := templateFS.ReadFile("templates/go.mod.txt")
	if err != nil {
		t.Fatal(err)
	}
	otp := regexp.MustCompile(`github\.com/pquerna/otp v\S+`).Find(tpl)
	if otp == nil {
		t.Fatal("templates/go.mod.txt does not require github.com/pquerna/otp")
	}
	gomod, err := os.ReadFile(filepath.Join(appDir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	gomod = append(gomod, "\nrequire "+string(otp)+"\n"...)
	if err := os.WriteFile(filepath.Join(appDir, "go.mod"), gomod, 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("go", "test", goTestTimeout(t), "-race", "-count=1", "-v", "-run", "TestTurningTwoFactor|TestTheSecurityPage", "./handlers")
	cmd.Dir = appDir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("generated 2FA tests failed: %v\n%s", err, out)
	}
	for _, name := range []string{"TestTurningTwoFactorOnAndOff", "TestTheSecurityPageNeedsASignedInUser"} {
		if !strings.Contains(string(out), "--- PASS: "+name) {
			t.Errorf("%s did not run or pass:\n%s", name, out)
		}
	}
}

// scaffoldAuthAppForTest writes the skeleton for SQLite into a temporary
// directory, points it at this checkout of the framework, runs make auth on it
// and returns the directory.
func scaffoldAuthAppForTest(t *testing.T) string {
	t.Helper()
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
	return appDir
}
