package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWatchScanFilesIgnoresDirsAndTestFiles(t *testing.T) {
	root := t.TempDir()
	outDir := filepath.Join(root, "dist")

	write := func(rel string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Watched files
	write("main.go")
	write("handlers/home.go")
	write("go.mod")
	write("go.sum")
	write(".env")
	write("views/home.html")

	// Ignored files and directories
	write("handlers/home_test.go")
	write("tmp/main.go")
	write("node_modules/pkg/index.go")
	write(".git/config")
	write("vendor/dep/dep.go")
	write("dist/app.go")
	write("public/js/app.js")

	// Without watchViews: .go (non-test), go.mod, go.sum, .env only.
	got, err := scanWatchedFiles(root, outDir, false)
	if err != nil {
		t.Fatalf("scanWatchedFiles(watchViews=false): %v", err)
	}
	wantNoViews := []string{"main.go", "handlers/home.go", "go.mod", "go.sum", ".env"}
	if len(got) != len(wantNoViews) {
		t.Fatalf("watchViews=false: got %v, want %v", got, wantNoViews)
	}
	for _, k := range wantNoViews {
		if _, ok := got[k]; !ok {
			t.Errorf("watchViews=false: missing %q", k)
		}
	}

	// With watchViews: views/home.html is also watched.
	gotWithViews, err := scanWatchedFiles(root, outDir, true)
	if err != nil {
		t.Fatalf("scanWatchedFiles(watchViews=true): %v", err)
	}
	if _, ok := gotWithViews["views/home.html"]; !ok {
		t.Errorf("watchViews=true: missing views/home.html in %v", gotWithViews)
	}
	if len(gotWithViews) != len(wantNoViews)+1 {
		t.Fatalf("watchViews=true: got %d files (%v), want %d", len(gotWithViews), gotWithViews, len(wantNoViews)+1)
	}
}

func TestAppCachesTemplates(t *testing.T) {
	t.Setenv("DEBUG", "")

	t.Run("debug true with embedded views caches templates", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte("DEBUG=true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "embed.go"), []byte("package main\n//go:embed all:views all:migrations\nvar files any\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if !appCachesTemplates(root) {
			t.Error("expected appCachesTemplates=true when views are go:embed-ded")
		}
	})

	t.Run("debug true with disk views does not cache templates", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte("DEBUG=true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if appCachesTemplates(root) {
			t.Error("expected appCachesTemplates=false when DEBUG=true and views are read from disk")
		}
	})

	t.Run("debug false with disk views caches templates", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte("DEBUG=false\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if !appCachesTemplates(root) {
			t.Error("expected appCachesTemplates=true when DEBUG=false")
		}
	})
}

func TestRunHasNoAirInstall(t *testing.T) {
	raw, err := os.ReadFile("run.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "air-verse/air") || strings.Contains(string(raw), "@latest") {
		t.Error("run.go must not install air@latest (#397)")
	}
	if _, err := skeletonFS.ReadFile("skeleton/.air.toml"); err == nil {
		t.Error("skeleton/.air.toml must be removed (#397)")
	}
}

// Regression (#518 review): docker-compose mounts ./db-data/postgres owned by
// uid 999 with mode 0700. An unreadable directory anywhere in the tree must be
// skipped rather than stopping `tjo run --watch` from starting or polling.
func TestWatchScanFilesSkipsUnreadableAndDBDataDirs(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"db-data/postgres/data.go", "logs/app.go"} {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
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

	got, err := scanWatchedFiles(root, "", true)
	if err != nil {
		t.Fatalf("scanWatchedFiles returned error with unreadable/db-data dirs: %v", err)
	}
	if len(got) != 1 || got["main.go"].size == 0 {
		t.Fatalf("got stamps = %v, want only main.go", got)
	}
}
