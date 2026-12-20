package main

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// Issue #391: `tjo new` writes AGENTS.md (and a one-line CLAUDE.md pointing to
// it) naming the tjo version, the layout for the chosen starter template,
// valid `tjo make` commands, key rules (CSP, CSRF, validate, api.Handle, SQL
// transactions), testing with tjotest, and how to register `tjo mcp`.
func TestDoNewWritesAgentsAndClaudeMDForEveryTemplate(t *testing.T) {
	pinned, err := pinnedFrameworkVersion()
	if err != nil {
		t.Fatalf("pinnedFrameworkVersion: %v", err)
	}

	// Parse every `make <subcommand>` listed by `tjo help` (`helpText()`).
	helpMakeRe := regexp.MustCompile(`(?m)^\tmake ([a-z][a-z0-9-]*)\b`)
	helpOut := helpText()
	allowedMake := make(map[string]bool)
	for _, m := range helpMakeRe.FindAllStringSubmatch(helpOut, -1) {
		allowedMake[m[1]] = true
	}
	if len(allowedMake) == 0 {
		t.Fatal("failed to parse any make subcommands from helpText()")
	}

	mentionedMakeRe := regexp.MustCompile(`\btjo make ([a-z][a-z0-9-]*)\b`)

	// Per-template directories that must both be named in AGENTS.md and exist
	// in the scaffolded project, plus directories unique to other starters that
	// must NOT appear in this template's AGENTS.md.
	templateChecks := map[string]struct {
		wantPaths   []string
		forbidPaths []string
	}{
		"default": {
			wantPaths:   []string{"routes.go", "handlers/", "data/", "views/", "migrations/"},
			forbidPaths: []string{"routes-blog.go", "routes-api.go", "routes-saas.go", "routes-shop.go", "routes-inertia.go", "handlers/billing/", "handlers/storefront/"},
		},
		"blog": {
			wantPaths:   []string{"routes.go", "routes-blog.go", "handlers/", "data/", "views/posts/", "migrations/"},
			forbidPaths: []string{"routes-api.go", "routes-saas.go", "routes-shop.go", "routes-inertia.go", "handlers/billing/", "handlers/storefront/"},
		},
		"api": {
			wantPaths:   []string{"routes.go", "routes-api.go", "handlers/api/", "middleware/jwt.go", "data/", "migrations/"},
			forbidPaths: []string{"routes-blog.go", "routes-saas.go", "routes-shop.go", "routes-inertia.go", "views/posts/", "handlers/billing/"},
		},
		"saas": {
			wantPaths:   []string{"routes.go", "routes-saas.go", "handlers/billing/", "handlers/dashboard/", "views/billing/", "views/dashboard/", "data/", "migrations/"},
			forbidPaths: []string{"routes-blog.go", "routes-api.go", "routes-shop.go", "routes-inertia.go", "handlers/storefront/"},
		},
		"shop": {
			wantPaths:   []string{"routes.go", "routes-shop.go", "shop/", "handlers/storefront/", "handlers/backoffice/", "policies/", "views/shop/", "views/mail/", "migrations/"},
			forbidPaths: []string{"routes-blog.go", "routes-api.go", "routes-saas.go", "routes-inertia.go", "handlers/billing/"},
		},
		"inertia": {
			wantPaths:   []string{"routes.go", "routes-inertia.go", "handlers/tasks/", "data/task.go", "views/app.html", "resources/js/", "vite.config.ts", "package.json", "migrations/"},
			forbidPaths: []string{"routes-blog.go", "routes-api.go", "routes-saas.go", "routes-shop.go", "handlers/billing/", "handlers/storefront/"},
		},
	}

	// Ensure our test covers every template accepted by doNew.
	if len(templateChecks) != len(validTemplates) {
		t.Fatalf("templateChecks covers %d templates, validTemplates has %d", len(templateChecks), len(validTemplates))
	}
	names := make([]string, 0, len(validTemplates))
	for name := range validTemplates {
		if _, ok := templateChecks[name]; !ok {
			t.Fatalf("missing templateChecks entry for %q", name)
		}
		names = append(names, name)
	}
	sort.Strings(names)

	origTidy := runGoModTidy
	runGoModTidy = func(string) error { return nil }
	t.Cleanup(func() { runGoModTidy = origTidy })

	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	for _, tmpl := range names {
		tc := templateChecks[tmpl]
		t.Run(tmpl, func(t *testing.T) {
			workDir := t.TempDir()
			if err := os.Chdir(workDir); err != nil {
				t.Fatal(err)
			}
			t.Setenv("DATABASE_TYPE", "")

			if err := doNew("demo", tmpl, "sqlite"); err != nil {
				t.Fatalf("doNew(demo, %s, sqlite): %v", tmpl, err)
			}

			appDir := filepath.Join(workDir, "demo")

			// agents.inject.txt must never leak into the generated app.
			if _, err := os.Stat(filepath.Join(appDir, "agents.inject.txt")); !os.IsNotExist(err) {
				t.Fatalf("agents.inject.txt leaked into generated %s project", tmpl)
			}

			// Verify CLAUDE.md is a single non-empty line pointing to AGENTS.md.
			claudeBytes, err := os.ReadFile(filepath.Join(appDir, "CLAUDE.md"))
			if err != nil {
				t.Fatalf("CLAUDE.md missing for template %s: %v", tmpl, err)
			}
			claudeText := strings.TrimSpace(string(claudeBytes))
			if claudeText == "" || strings.Contains(claudeText, "\n") {
				t.Errorf("CLAUDE.md must be a single line, got: %q", string(claudeBytes))
			}
			if !strings.Contains(claudeText, "AGENTS.md") {
				t.Errorf("CLAUDE.md must point to AGENTS.md, got: %q", claudeText)
			}

			// Verify AGENTS.md exists and has no unresolved placeholders or long dashes.
			agentsBytes, err := os.ReadFile(filepath.Join(appDir, "AGENTS.md"))
			if err != nil {
				t.Fatalf("AGENTS.md missing for template %s: %v", tmpl, err)
			}
			agents := string(agentsBytes)
			if strings.Contains(agents, "${") {
				t.Errorf("AGENTS.md contains unresolved placeholder: %s", agents)
			}
			if strings.ContainsAny(agents, "\u2014\u2013") || strings.ContainsAny(claudeText, "\u2014\u2013") {
				t.Errorf("AGENTS.md or CLAUDE.md contains a long dash")
			}

			// Must name the app and the pinned framework version for tjo upgrade (#183).
			if !strings.Contains(agents, "demo") {
				t.Errorf("AGENTS.md does not name the generated app %q", "demo")
			}
			if !strings.Contains(agents, pinned) {
				t.Errorf("AGENTS.md does not mention pinned tjo version %q", pinned)
			}

			// Must name the required layout paths and each must exist in the scaffold.
			for _, rel := range tc.wantPaths {
				if !strings.Contains(agents, rel) {
					t.Errorf("AGENTS.md for %s does not mention %q", tmpl, rel)
				}
				full := filepath.Join(appDir, filepath.FromSlash(strings.TrimSuffix(rel, "/")))
				if _, err := os.Stat(full); err != nil {
					t.Errorf("AGENTS.md for %s mentions %q, but %s does not exist: %v", tmpl, rel, full, err)
				}
			}
			for _, forbid := range tc.forbidPaths {
				if strings.Contains(agents, forbid) {
					t.Errorf("AGENTS.md for %s unexpectedly mentions another starter's path %q", tmpl, forbid)
				}
			}

			// Every `tjo make <subcommand>` mentioned must be listed by `tjo help`.
			matches := mentionedMakeRe.FindAllStringSubmatch(agents, -1)
			if len(matches) < 5 {
				t.Errorf("AGENTS.md mentions only %d `tjo make` commands, want full reference", len(matches))
			}
			for _, m := range matches {
				sub := m[1]
				if !allowedMake[sub] {
					t.Errorf("AGENTS.md mentions `tjo make %s`, which is not listed by `tjo help`", sub)
				}
			}

			// Required guidance sections from #391.
			for _, needle := range []string{
				"routes-*.go",
				"CSP",
				"csrf_token",
				"{{.CSRFToken}}",
				"validate",
				"api.Handle",
				"defer tx.Rollback()",
				"tjotest.New(t)",
				"go test -race ./...",
				"tjo mcp",
			} {
				if !strings.Contains(agents, needle) {
					t.Errorf("AGENTS.md for %s missing required guidance %q", tmpl, needle)
				}
			}
		})
	}
}
