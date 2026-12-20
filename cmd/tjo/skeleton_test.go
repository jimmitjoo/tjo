package main

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
)

func TestSkeletonGoTemplatesParse(t *testing.T) {
	var count int
	err := fs.WalkDir(skeletonFS, "skeleton", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go.txt") {
			return nil
		}
		count++
		data, err := skeletonFS.ReadFile(p)
		if err != nil {
			return err
		}
		if _, err := parser.ParseFile(token.NewFileSet(), p, string(data), parser.AllErrors); err != nil {
			t.Errorf("%s does not parse as Go: %v", p, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if count == 0 {
		t.Fatal("no .go.txt files found in skeletonFS")
	}
}

func TestExtractSkeleton(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "myapp")

	if err := extractSkeleton(dest); err != nil {
		t.Fatalf("extractSkeleton failed: %v", err)
	}

	// Expected files including dotfiles, stripped .go files, templates, Makefiles and assets.
	wantFiles := []string{
		".env.example",
		".gitignore",
		"LICENSE",
		"Makefile.mac",
		"Makefile.windows",
		"bootstrap.go",
		"data/db.go",
		"data/db_test.go",
		"data/models.go",
		"docker-compose.yml",
		"handlers/handlers.go",
		"main.go",
		"middleware/middleware.go",
		"package.json",
		"public/css/styles.css",
		"public/ico/favicon.ico",
		"public/ico/favicon.svg",
		"public/images/tjo-logo.svg",
		"routes.go",
		"views/home.html",
		"views/layouts/base.html",
	}

	for _, rel := range wantFiles {
		full := filepath.Join(dest, filepath.FromSlash(rel))
		info, err := os.Stat(full)
		if err != nil {
			t.Errorf("expected %s to be extracted: %v", rel, err)
			continue
		}
		if info.IsDir() || info.Size() == 0 {
			t.Errorf("expected %s to be a non-empty file", rel)
		}
	}

	// Replaced assets and removed Air config must not linger in the extracted skeleton (#447, #397).
	for _, removed := range []string{".air.toml", "public/images/tjo-logo.webp", "public/ico/favicon.png"} {
		if _, err := os.Stat(filepath.Join(dest, filepath.FromSlash(removed))); err == nil {
			t.Errorf("removed asset %s still present in extracted skeleton", removed)
		}
	}

	// No raw .go.txt or .git / .github / go.mod files should land in the extracted tree.
	err := filepath.WalkDir(dest, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(p, ".go.txt") {
			t.Errorf("unstripped .go.txt file extracted: %s", p)
		}
		base := path.Base(filepath.ToSlash(p))
		if base == ".git" || base == ".github" || base == "go.mod" || base == "go.sum" {
			t.Errorf("unexpected file/dir in extracted skeleton: %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Extracting into an existing directory must fail rather than clobbering it.
	if err := extractSkeleton(dest); err == nil {
		t.Error("expected extractSkeleton to fail when destination already exists")
	}
}

func TestRootGoModHasNoGoGit(t *testing.T) {
	data, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "github.com/go-git/go-git") {
		t.Error("root go.mod still requires go-git after embedding the skeleton")
	}
}

// TestSkeletonShipsEverythingInTheBinary covers what a project needs so that
// its deploy really is the binary (issue #95).
//
// Without all: an embed leaves out every file that starts with "_" or ".", so
// a partial named views/_nav.jet was missing on the server and present on the
// developer's machine. And nothing ran the embedded migrations there: `tjo
// migrate` reads the migrations folder from disk, which a server that has only
// the binary does not have.
func TestSkeletonShipsEverythingInTheBinary(t *testing.T) {
	embed, err := skeletonFS.ReadFile("skeleton/embed.go.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"views", "migrations"} {
		if !strings.Contains(string(embed), "all:"+dir) {
			t.Errorf("embed.go embeds %s without all:, so files starting with _ or . are left out", dir)
		}
	}

	main, err := skeletonFS.ReadFile("skeleton/main.go.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(main), `"migrate"`) || !strings.Contains(string(main), "app.App.Migrate(ctx)") {
		t.Error("main.go has no migrate argument, so a deployed binary cannot run its own migrations")
	}
}

// TestSkeletonLeavesTheSecurityLayerToTheFramework: since issue #93 tjo.New
// mounts the security headers and CORS itself. A skeleton that still mounts
// SecureMiddleware in routes.go runs both on every request, answers CORS
// preflights with the framework's settings whatever the project's own say, and
// logs a warning about it at the first request of every new project.
func TestSkeletonLeavesTheSecurityLayerToTheFramework(t *testing.T) {
	routes, err := skeletonFS.ReadFile("skeleton/routes.go.txt")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(routes), "SecureMiddleware") {
		t.Error("the skeleton's routes.go still mounts security.SecureMiddleware behind the framework's own layer")
	}
}
