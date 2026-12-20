package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// Issue #403: `tjo doctor` statically checks validate struct tags without
// building or using reflection, reporting file:line findings for unknown rules
// (with did-you-mean and custom-rule hints), malformed arguments, and missing
// cross-field references, while reporting zero findings on clean generated apps.
func TestDoctorFlagsBadValidateTags(t *testing.T) {
	appDir := t.TempDir()
	if err := extractSkeleton(filepath.Join(appDir, "app")); err != nil {
		t.Fatalf("extractSkeleton: %v", err)
	}
	root := filepath.Join(appDir, "app")

	badFile := filepath.Join(root, "handlers", "bad_forms.go")
	badSrc := `package handlers

// tjo:validate-rules slug

type BadSignup struct {
	ID             int    ` + "`form:\"id\"`" + `
	Email          string ` + "`form:\"email\" validate:\"requird,emial\"`" + `
	Age            int    ` + "`form:\"age\" validate:\"min=notanumber\"`" + `
	Password       string ` + "`form:\"password\" validate:\"required=yes\"`" + `
	VerifyPassword string ` + "`form:\"verify_password\" validate:\"required_with=Pasword,same=missing_field\"`" + `
	Company        string ` + "`form:\"company\" validate:\"required_if=missingcolon\"`" + `
	Role           string ` + "`form:\"role\" validate:\"required_if=Missing:admin\"`" + `
	Handle         string ` + "`form:\"handle\" validate:\"unique=users.handle:id\"`" + `
	Target         string ` + "`form:\"target\" validate:\"unique=badtarget\"`" + `
	Slug           string ` + "`form:\"slug\" validate:\"required,slug\"`" + `
	Phone          string ` + "`form:\"phone\" validate:\"phone\"`" + `
	UnknownCustom  string ` + "`form:\"custom\" validate:\"my_custom_rule\"`" + `
}
`
	if err := os.WriteFile(badFile, []byte(badSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	err := doDoctor(root, []string{"--rules=phone"}, &stdout, &stderr)
	if err == nil {
		t.Fatalf("expected doDoctor to return non-nil error on bad validate tags, stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	out := stderr.String()
	wantSubstrings := []string{
		`handlers/bad_forms.go:7: BadSignup.Email: unknown rule "requird" (did you mean "required"?`,
		`handlers/bad_forms.go:7: BadSignup.Email: unknown rule "emial" (did you mean "email"?`,
		`handlers/bad_forms.go:8: BadSignup.Age: min needs a number`,
		`handlers/bad_forms.go:9: BadSignup.Password: rule "required" does not take an argument`,
		`handlers/bad_forms.go:10: BadSignup.VerifyPassword: required_with names unknown field "Pasword" (did you mean "password"?)`,
		`handlers/bad_forms.go:10: BadSignup.VerifyPassword: same names unknown field "missing_field"`,
		`handlers/bad_forms.go:11: BadSignup.Company: required_if needs field:value`,
		`handlers/bad_forms.go:12: BadSignup.Role: required_if names unknown field "Missing"`,
		`handlers/bad_forms.go:13: BadSignup.Handle: unique names unknown ignore field "id"`,
		`did you mean "ID"?`,
		`handlers/bad_forms.go:14: BadSignup.Target: unique needs table.column`,
		`handlers/bad_forms.go:17: BadSignup.UnknownCustom: unknown rule "my_custom_rule"`,
		`// tjo:validate-rules`,
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output missing %q\nfull output:\n%s", want, out)
		}
	}

	// Declared custom rules (via comment directive `slug` and --rules=phone)
	// must NOT be flagged.
	for _, allowed := range []string{`BadSignup.Slug`, `BadSignup.Phone`} {
		if strings.Contains(out, allowed) {
			t.Errorf("doctor unexpectedly flagged declared custom rule %s\nfull output:\n%s", allowed, out)
		}
	}
}

func TestDoctorCleanOnEveryGeneratedTemplate(t *testing.T) {
	names := make([]string, 0, len(validTemplates))
	for name := range validTemplates {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, tmpl := range names {
		t.Run(tmpl, func(t *testing.T) {
			appDir := filepath.Join(t.TempDir(), "demo")
			if err := extractSkeleton(appDir); err != nil {
				t.Fatalf("extractSkeleton: %v", err)
			}
			t.Chdir(appDir)
			envData, err := templateFS.ReadFile("templates/env.txt")
			if err != nil {
				t.Fatal(err)
			}
			env := strings.ReplaceAll(string(envData), "${APP_NAME}", "demo")
			env = strings.ReplaceAll(env, "${KEY}", "12345678901234567890123456789012")
			if err := os.WriteFile(filepath.Join(appDir, ".env"), []byte(env), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("DATABASE_TYPE", "sqlite")
			origAppURL := appUrl
			appUrl = "demo"
			t.Cleanup(func() { appUrl = origAppURL })
			updateSource()

			if tmpl != "default" {
				if err := applyStarterTemplate(tmpl, "demo"); err != nil {
					t.Fatalf("applyStarterTemplate(%s): %v", tmpl, err)
				}
			}

			// On default template, also generate an api-controller to confirm
			// generated controller templates have valid validate tags.
			if tmpl == "default" {
				if err := copyFileFromTemplate("templates/controllers/api-controller.go.txt", filepath.Join(appDir, "handlers", "widget_api.go")); err != nil {
					t.Fatalf("copy api-controller template: %v", err)
				}
				raw, err := os.ReadFile(filepath.Join(appDir, "handlers", "widget_api.go"))
				if err != nil {
					t.Fatal(err)
				}
				replaced := strings.NewReplacer(
					"$APPURL$", "demo",
					"$CONTROLLERNAME$", "Widget",
					"$CONTROLLERNAME_LOWER$", "widget",
					"$MODEL_NAME$", "Widget",
					"$ROUTE_PREFIX$", "widgets",
				).Replace(string(raw))
				if err := os.WriteFile(filepath.Join(appDir, "handlers", "widget_api.go"), []byte(replaced), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			var stdout, stderr bytes.Buffer
			if err := doDoctor(appDir, nil, &stdout, &stderr); err != nil {
				t.Fatalf("doctor reported issues on clean %s app: %v\nstderr:\n%s", tmpl, err, stderr.String())
			}
		})
	}
}

func TestDoctorInvalidFlagReturnsError(t *testing.T) {
	err := doDoctor(t.TempDir(), []string{"--unknown-flag"}, io.Discard, io.Discard)
	if err == nil {
		t.Fatal("expected error for unknown doctor flag")
	}
}

func TestDoctorInlineStructAndTrailingComma(t *testing.T) {
	root := t.TempDir()
	src := `package demo

func handle() {
	var req struct {
		Email string ` + "`json:\"email\" validate:\"required,\"`" + `
		Site  string ` + "`json:\"site\" validate:\"urll\"`" + `
	}
	_ = req
}
`
	if err := os.WriteFile(filepath.Join(root, "handler.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := doDoctor(root, nil, &stdout, &stderr); err == nil {
		t.Fatal("expected findings for trailing comma and misspelt rule in inline struct")
	}
	out := stderr.String()
	for _, want := range []string{
		`handler.go:5: struct.Email: empty rule in validate tag`,
		`handler.go:6: struct.Site: unknown rule "urll" (did you mean "url"?`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output missing %q\nfull output:\n%s", want, out)
		}
	}
}

func TestDoctorCLIExitsNonZeroOnFindingsAndZeroWhenClean(t *testing.T) {
	tjoBin := filepath.Join(t.TempDir(), "tjo")
	build := exec.Command("go", "build", "-o", tjoBin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build tjo: %v\n%s", err, out)
	}

	appDir := filepath.Join(t.TempDir(), "app")
	if err := extractSkeleton(appDir); err != nil {
		t.Fatalf("extractSkeleton: %v", err)
	}

	// Clean app -> exit 0.
	cleanCmd := exec.Command(tjoBin, "doctor")
	cleanCmd.Dir = appDir
	if out, err := cleanCmd.CombinedOutput(); err != nil {
		t.Fatalf("tjo doctor on clean app failed: %v\n%s", err, out)
	}

	// Bad tag -> non-zero exit code with file:line diagnostic.
	badPath := filepath.Join(appDir, "handlers", "bad.go")
	bad := "package handlers\ntype F struct { Name string `validate:\"requird\"` }\n"
	if err := os.WriteFile(badPath, []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	badCmd := exec.Command(tjoBin, "doctor")
	badCmd.Dir = appDir
	out, err := badCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("tjo doctor exited 0 on bad tag; output:\n%s", out)
	}
	if !strings.Contains(string(out), `handlers/bad.go:2: F.Name: unknown rule "requird" (did you mean "required"?`) {
		t.Errorf("unexpected doctor CLI output:\n%s", out)
	}
}

func TestDoctorSkipsUnreadableAndDBDataDirs(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "form.go"), []byte("package demo\ntype F struct { Email string `validate:\"required,email\"` }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"db-data/postgres/bad.go", "logs/bad.go"} {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("not valid go {"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		locked := filepath.Join(root, "locked-dir")
		if err := os.MkdirAll(locked, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	}

	var stdout, stderr bytes.Buffer
	if err := doDoctor(root, nil, &stdout, &stderr); err != nil {
		t.Fatalf("doctor failed with unreadable/db-data dirs: %v\nstderr:\n%s", err, stderr.String())
	}
}
