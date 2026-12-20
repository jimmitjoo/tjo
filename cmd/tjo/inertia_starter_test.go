package main

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestInertiaStarterTemplateIsRegistered(t *testing.T) {
	if !validTemplates["inertia"] {
		t.Fatal(`validTemplates has no "inertia"`)
	}
	err := doNew("demo", "no-such-template", "sqlite")
	if err == nil || !strings.Contains(err.Error(), "inertia") {
		t.Fatalf("unknown template error does not list inertia: %v", err)
	}
}

// The inertia starter's root view and React pages must hold under production CSP
// (script-src 'self', style-src 'self'): no inline <script>, on*=, javascript:,
// or inline style= attributes, and Inertia's progress CSS injection disabled.
func TestInertiaStarterTemplatesAreCSPClean(t *testing.T) {
	view, err := templateFS.ReadFile("templates/starters/inertia/views/app.html")
	if err != nil {
		t.Fatalf("read views/app.html: %v", err)
	}
	viewStr := string(view)
	for _, bad := range []string{"<script", "style=", "javascript:", "onclick=", "onsubmit="} {
		if strings.Contains(strings.ToLower(viewStr), bad) {
			t.Errorf("views/app.html contains CSP-violating %q", bad)
		}
	}
	if !strings.Contains(viewStr, `data-page="{{ .Data.PageJSON }}"`) {
		t.Error("views/app.html missing escaped data-page attribute")
	}
	if !strings.Contains(viewStr, `name="csrf_token"`) {
		t.Error("views/app.html missing csrf_token meta tag")
	}

	appTSX, err := templateFS.ReadFile("templates/starters/inertia/resources/js/app.tsx")
	if err != nil {
		t.Fatalf("read resources/js/app.tsx: %v", err)
	}
	if !strings.Contains(string(appTSX), "includeCSS: false") {
		t.Error("resources/js/app.tsx must disable Inertia progress inline CSS (includeCSS: false) for style-src 'self'")
	}
	if !strings.Contains(string(appTSX), "X-CSRF-Token") {
		t.Error("resources/js/app.tsx must attach X-CSRF-Token header")
	}

	var tsxCount int
	err = fs.WalkDir(templateFS, "templates/starters/inertia/resources/js", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".tsx") {
			return err
		}
		tsxCount++
		raw, rErr := templateFS.ReadFile(p)
		if rErr != nil {
			return rErr
		}
		if strings.Contains(string(raw), "style={{") {
			t.Errorf("%s uses inline style={{...}}, which violates style-src 'self'", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if tsxCount < 3 {
		t.Fatalf("expected at least 3 tsx files in inertia starter, found %d", tsxCount)
	}

	// package-lock.json must be committed so CI `npm ci` is reproducible.
	if _, err := templateFS.ReadFile("templates/starters/inertia/package-lock.json"); err != nil {
		t.Fatalf("templates/starters/inertia/package-lock.json missing: %v", err)
	}
}

// TestInertiaStarterBuildsAndPassesTestsOffline scaffolds the inertia starter
// against this checkout of the framework without requiring Node or network
// access (GOPROXY=off), verifies go build, go vet, and go test -race inside it,
// and confirms `./demo migrate` runs cleanly twice even before `npm run build`.
func TestInertiaStarterBuildsAndPassesTestsOffline(t *testing.T) {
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
	appDir := filepath.Join(work, "demo")
	if err := extractSkeleton(appDir); err != nil {
		t.Fatalf("extractSkeleton: %v", err)
	}

	envTpl, err := templateFS.ReadFile("templates/env.txt")
	if err != nil {
		t.Fatal(err)
	}
	envContent := strings.ReplaceAll(string(envTpl), "${APP_NAME}", "demo")
	envContent = strings.ReplaceAll(envContent, "${KEY}", "0123456789abcdef0123456789abcdef")
	envContent = strings.ReplaceAll(envContent, "DATABASE_TYPE=", "DATABASE_TYPE=sqlite")
	envContent = strings.ReplaceAll(envContent, "DATABASE_NAME=", "DATABASE_NAME=demo")
	if err := os.WriteFile(filepath.Join(appDir, ".env"), []byte(envContent), 0o644); err != nil {
		t.Fatal(err)
	}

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
	if err := applyStarterTemplate("inertia", "demo"); err != nil {
		t.Fatalf("applyStarterTemplate(inertia): %v", err)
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
	if !strings.Contains(testOut, "--- PASS: TestInertiaStarterProtocolAndTasksFlowThroughRouter") {
		t.Errorf("generated inertia tests did not pass TestInertiaStarterProtocolAndTasksFlowThroughRouter:\n%s", testOut)
	}

	// `./demo migrate` must succeed twice even before `npm run build` produces public/build/.vite/manifest.json.
	for attempt := 1; attempt <= 2; attempt++ {
		migCmd := exec.Command(filepath.Join(work, "demo-bin"), "migrate")
		migCmd.Dir = appDir
		if out, err := migCmd.CombinedOutput(); err != nil {
			t.Fatalf("demo-bin migrate (run %d) without built Vite manifest failed: %v\n%s", attempt, err, out)
		}
	}
}
