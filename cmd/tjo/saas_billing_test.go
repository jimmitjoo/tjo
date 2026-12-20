package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

// TestSaaSStarterBuildsAndPassesBillingTests scaffolds a real SaaS starter
// application against this checkout of the framework and runs go build, go vet,
// and go test -race inside it. This verifies that the generated routes, models,
// SQLite migrations, CSRF exemption, Stripe webhook verification, statemachine
// transitions, and billing handlers work together through the real chi router.
func TestSaaSStarterBuildsAndPassesBillingTests(t *testing.T) {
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
	// Extract the framework's go directive so the test module stays in sync.
	goDirective := "go 1.26.0"
	for _, line := range strings.Split(string(rootGoMod), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "go ") {
			goDirective = strings.TrimSpace(line)
			break
		}
	}

	work := t.TempDir()
	appDir := filepath.Join(work, "demo")
	if err := extractSkeleton(appDir); err != nil {
		t.Fatalf("extractSkeleton: %v", err)
	}

	envTpl, err := templateFS.ReadFile("templates/env.txt")
	if err != nil {
		t.Fatalf("read env.txt: %v", err)
	}
	envContent := strings.ReplaceAll(string(envTpl), "${APP_NAME}", "demo")
	envContent = strings.ReplaceAll(envContent, "${KEY}", "0123456789abcdef0123456789abcdef")
	envContent = strings.ReplaceAll(envContent, "DATABASE_TYPE=", "DATABASE_TYPE=sqlite")
	envContent = strings.ReplaceAll(envContent, "DATABASE_NAME=", "DATABASE_NAME=demo")
	if err := os.WriteFile(filepath.Join(appDir, ".env"), []byte(envContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build a go.mod pointing directly at the local checkout (offline, no GOPROXY).
	gomod := "module demo\n\n" + goDirective + "\n\n" +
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
	appUrl = "demo"
	t.Cleanup(func() { appUrl = origAppURL })

	t.Chdir(appDir)
	updateSource()
	if err := applyStarterTemplate("saas", "demo"); err != nil {
		t.Fatalf("applyStarterTemplate(saas): %v", err)
	}

	// Ensure only sqlite migrations landed and no legacy 001_/002_ SQL files remain.
	migEntries, err := os.ReadDir(filepath.Join(appDir, "migrations"))
	if err != nil {
		t.Fatal(err)
	}
	var foundUp bool
	for _, e := range migEntries {
		name := e.Name()
		if strings.HasPrefix(name, "001_") || strings.HasPrefix(name, "002_") {
			t.Fatalf("legacy broken migration file still present: %s", name)
		}
		if strings.Contains(name, "create_saas_tables") && strings.HasSuffix(name, ".up.sql") {
			foundUp = true
		}
	}
	if !foundUp {
		t.Fatalf("expected sqlite create_saas_tables up migration in %v", migEntries)
	}
	if _, err := os.Stat(filepath.Join(appDir, "public", "js", "billing-checkout.js")); err != nil {
		t.Fatalf("expected external Stripe checkout script public/js/billing-checkout.js: %v", err)
	}

	runGo := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("go", args...)
		cmd.Dir = appDir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s failed: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}

	runGo("build", "-o", filepath.Join(work, "demo-bin"), ".")
	runGo("build", "./...")
	runGo("vet", "./...")
	testOut := runGo("test", goTestTimeout(t), "-race", "-count=1", "-v", "./...")

	// The team access and route tests (#240) skip on a project that is not on
	// SQLite; here they must have run.
	for _, want := range []string{
		"--- PASS: TestTeamRoutesLookTheSameToANonMemberWhetherOrNotTheTeamExists",
		"--- PASS: TestMalformedTeamSlugsAnswerTeamNotFoundWithoutQueryingTheDatabase",
		"--- PASS: TestATeamOwnerWithoutAMembershipRowIsRefused",
		"--- PASS: TestSaaSRoutesReachTheirHandlers",
		"--- PASS: TestSaaSRoutesWithoutStripeKeysCloseBillingOnly",
		"--- PASS: TestAnOwnerWhoseRowSaysMemberCannotManageTheTeam",
		"--- PASS: TestInsertLeavesNoTeamWhenTheOwnerCannotBeAdded",
		"--- PASS: TestGetForMemberFindsOnlyAMembersTeam",
		"--- PASS: TestIsValidTeamSlug",
		"--- PASS: TestGetBySlugAndGetForMemberSkipDatabaseOnMalformedSlugs",
		"--- PASS: TestCanManageBillingTakesTheRoleOnly",
		"--- PASS: TestDashboardTeamRoutesRequireAuthAndMembership",
		"--- PASS: TestBillingEndToEndThroughRouter",
		"--- PASS: TestOrphanRenewalSweepPagesPastOnePageAndWrapsWithoutStarvation",
		"--- PASS: TestOrphanRenewalSweepStopsImmediatelyOnCancelledContext",
	} {
		if !strings.Contains(testOut, want) {
			t.Errorf("generated saas tests did not report %q", want)
		}
	}

	// Regression (Blocker 3): a freshly scaffolded SaaS binary must run
	// `./demo migrate` cleanly (twice!) without STRIPE_* env vars set, and
	// .env must document STRIPE_SECRET_KEY / STRIPE_WEBHOOK_SECRET.
	if !strings.Contains(envContent, "STRIPE_SECRET_KEY=") || !strings.Contains(envContent, "STRIPE_WEBHOOK_SECRET=") {
		t.Fatal("generated .env is missing STRIPE_SECRET_KEY / STRIPE_WEBHOOK_SECRET entries")
	}
	for attempt := 1; attempt <= 2; attempt++ {
		migCmd := exec.Command(filepath.Join(work, "demo-bin"), "migrate")
		migCmd.Dir = appDir
		migCmd.Env = append(os.Environ(), "STRIPE_SECRET_KEY=", "STRIPE_WEBHOOK_SECRET=")
		if out, err := migCmd.CombinedOutput(); err != nil {
			t.Fatalf("demo-bin migrate (run %d) without Stripe keys failed: %v\n%s", attempt, err, out)
		}
	}
}

// TestSaaSMigrationsApplyOnExternalDBs runs the embedded postgres and mysql
// SaaS starter migrations (up and down) against real Postgres, MySQL, and
// MariaDB servers when their TJO_TEST_*_DSN variables are configured.
func TestSaaSMigrationsApplyOnExternalDBs(t *testing.T) {
	cases := []struct {
		name    string
		envKey  string
		driver  string
		dialect string
	}{
		{"postgres", "TJO_TEST_POSTGRES_DSN", "pgx", "postgres"},
		{"mysql", "TJO_TEST_MYSQL_DSN", "mysql", "mysql"},
		{"mariadb", "TJO_TEST_MARIADB_DSN", "mysql", "mysql"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv(tc.envKey))
			if dsn == "" {
				t.Skipf("%s not set", tc.envKey)
			}
			db := testdb.Open(t, tc.driver, dsn)

			upSQL, err := templateFS.ReadFile("templates/starters/saas/migrations/create_saas_tables." + tc.dialect + ".up.sql")
			if err != nil {
				t.Fatalf("read up migration: %v", err)
			}
			downSQL, err := templateFS.ReadFile("templates/starters/saas/migrations/create_saas_tables." + tc.dialect + ".down.sql")
			if err != nil {
				t.Fatalf("read down migration: %v", err)
			}

			execStmts := func(raw string) {
				t.Helper()
				for _, stmt := range strings.Split(raw, ";") {
					stmt = strings.TrimSpace(stmt)
					if stmt == "" {
						continue
					}
					if _, err := db.Exec(stmt); err != nil {
						t.Fatalf("exec %q: %v", stmt, err)
					}
				}
			}

			// Clean first, apply up, verify columns exist, apply down cleanly.
			execStmts(string(downSQL))
			t.Cleanup(func() { execStmts(string(downSQL)) })
			execStmts(string(upSQL))

			var count int
			if err := db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE pending_plan_id = '' AND pending_intent_id = '' AND active_intent_id = ''`).Scan(&count); err != nil {
				t.Fatalf("query new subscriptions columns: %v", err)
			}
			execStmts(string(downSQL))
		})
	}
}
