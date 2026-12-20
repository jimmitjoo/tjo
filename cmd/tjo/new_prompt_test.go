package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type failReader struct {
	t *testing.T
}

func (f failReader) Read([]byte) (int, error) {
	f.t.Helper()
	f.t.Fatal("stdin was read when no interactive prompt should have run")
	return 0, nil
}

// Fail-first tests for #600: `tjo new` asks which frontend to use only when
// stdin is a terminal and no -t/--template flag was given.
func TestNewInteractiveFrontendPrompt(t *testing.T) {
	origTidy := runGoModTidy
	runGoModTidy = func(string) error { return nil }
	t.Cleanup(func() { runGoModTidy = origTidy })

	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	t.Run("not a terminal creates default without reading stdin", func(t *testing.T) {
		workDir := t.TempDir()
		if err := os.Chdir(workDir); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DATABASE_TYPE", "")

		var out bytes.Buffer
		if err := runNewCommand([]string{"myapp"}, false, failReader{t: t}, &out); err != nil {
			t.Fatalf("runNewCommand non-TTY: %v", err)
		}
		if strings.Contains(out.String(), "Frontend:") {
			t.Errorf("non-TTY printed prompt: %q", out.String())
		}
		if _, err := os.Stat(filepath.Join(workDir, "myapp", "routes.go")); err != nil {
			t.Fatalf("expected default routes.go: %v", err)
		}
		if _, err := os.Stat(filepath.Join(workDir, "myapp", "routes-inertia.go")); !os.IsNotExist(err) {
			t.Fatalf("non-TTY unexpectedly created inertia starter")
		}
	})

	t.Run("answer 2 creates inertia starter", func(t *testing.T) {
		workDir := t.TempDir()
		if err := os.Chdir(workDir); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DATABASE_TYPE", "")

		var out bytes.Buffer
		if err := runNewCommand([]string{"myapp"}, true, strings.NewReader("2\n"), &out); err != nil {
			t.Fatalf("runNewCommand answer 2: %v", err)
		}
		prompt := out.String()
		for _, want := range []string{
			"Frontend:",
			"1) Server-rendered templates + htmx (default, no Node)",
			"2) Inertia + React + Vite (needs Node)",
		} {
			if !strings.Contains(prompt, want) {
				t.Errorf("prompt missing %q:\n%s", want, prompt)
			}
		}
		for _, rel := range []string{"routes-inertia.go", "package.json", filepath.Join("resources", "js", "app.tsx")} {
			if _, err := os.Stat(filepath.Join(workDir, "myapp", rel)); err != nil {
				t.Errorf("expected inertia file %s: %v", rel, err)
			}
		}
	})

	t.Run("Enter creates default starter", func(t *testing.T) {
		workDir := t.TempDir()
		if err := os.Chdir(workDir); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DATABASE_TYPE", "")

		var out bytes.Buffer
		if err := runNewCommand([]string{"myapp"}, true, strings.NewReader("\n"), &out); err != nil {
			t.Fatalf("runNewCommand Enter: %v", err)
		}
		if !strings.Contains(out.String(), "Frontend:") {
			t.Errorf("expected prompt on TTY, got: %q", out.String())
		}
		if _, err := os.Stat(filepath.Join(workDir, "myapp", "routes.go")); err != nil {
			t.Fatalf("expected default routes.go: %v", err)
		}
		if _, err := os.Stat(filepath.Join(workDir, "myapp", "routes-inertia.go")); !os.IsNotExist(err) {
			t.Fatalf("Enter unexpectedly created inertia starter")
		}
	})

	t.Run("-t blog never prompts", func(t *testing.T) {
		workDir := t.TempDir()
		if err := os.Chdir(workDir); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DATABASE_TYPE", "")

		var out bytes.Buffer
		if err := runNewCommand([]string{"myapp", "-t", "blog"}, true, failReader{t: t}, &out); err != nil {
			t.Fatalf("runNewCommand -t blog: %v", err)
		}
		if strings.Contains(out.String(), "Frontend:") {
			t.Errorf("-t blog printed prompt: %q", out.String())
		}
		if _, err := os.Stat(filepath.Join(workDir, "myapp", "routes-blog.go")); err != nil {
			t.Fatalf("expected blog routes-blog.go: %v", err)
		}
	})

	t.Run("-t default and --template=inertia skip prompt", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{"explicit default", []string{"appdef", "-t", "default"}, "routes.go"},
			{"inline inertia", []string{"appin", "--template=inertia"}, "routes-inertia.go"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				workDir := t.TempDir()
				if err := os.Chdir(workDir); err != nil {
					t.Fatal(err)
				}
				t.Setenv("DATABASE_TYPE", "")

				var out bytes.Buffer
				if err := runNewCommand(tc.args, true, failReader{t: t}, &out); err != nil {
					t.Fatalf("runNewCommand(%v): %v", tc.args, err)
				}
				if strings.Contains(out.String(), "Frontend:") {
					t.Errorf("explicit flag printed prompt: %q", out.String())
				}
				if _, err := os.Stat(filepath.Join(workDir, tc.args[0], tc.want)); err != nil {
					t.Fatalf("expected %s: %v", tc.want, err)
				}
			})
		}
	})

	t.Run("invalid choice returns error without creating directory", func(t *testing.T) {
		workDir := t.TempDir()
		if err := os.Chdir(workDir); err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer
		if err := runNewCommand([]string{"myapp"}, true, strings.NewReader("3\n"), &out); err == nil {
			t.Fatal("expected error on invalid selection, got nil")
		}
		if _, err := os.Stat(filepath.Join(workDir, "myapp")); !os.IsNotExist(err) {
			t.Fatalf("project directory should not be created after invalid choice")
		}
	})

	t.Run("isTerminalFile returns false for pipe and devnull", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		if isTerminalFile(r) {
			t.Error("isTerminalFile(pipe) = true, want false")
		}

		devNull, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		defer devNull.Close()
		if isTerminalFile(devNull) {
			t.Error("isTerminalFile(os.DevNull) = true, want false")
		}
	})
}
