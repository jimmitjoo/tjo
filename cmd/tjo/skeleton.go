package main

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

//go:embed all:skeleton
var skeletonFS embed.FS

// extractSkeleton writes the embedded project skeleton into destDir.
//
// The skeleton used to live in a separate repository (tjo-bare) cloned at
// runtime via go-git. Embedding it in the CLI removes go-git and its
// transitive dependencies, makes `tjo new` work offline, and guarantees that
// a CLI binary always scaffolds a skeleton matching its own framework version
// instead of drifting across two repositories.
//
// Go source files are stored with a .go.txt suffix so `go build ./...` does
// not treat the skeleton as part of this module; extractSkeleton strips .txt
// when writing them out. The `all:` prefix ensures dotfiles (.gitignore,
// .env.example, .air.toml) are included.
func extractSkeleton(destDir string) error {
	if _, err := os.Stat(destDir); err == nil {
		return fmt.Errorf("destination %q already exists", destDir)
	} else if !os.IsNotExist(err) {
		return err
	}

	return fs.WalkDir(skeletonFS, "skeleton", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel := strings.TrimPrefix(p, "skeleton")
		rel = strings.TrimPrefix(rel, "/")
		if rel == "" {
			return os.MkdirAll(destDir, 0755)
		}

		target := filepath.Join(destDir, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}

		if strings.HasSuffix(target, ".go.txt") {
			target = strings.TrimSuffix(target, ".txt")
		}

		data, err := skeletonFS.ReadFile(p)
		if err != nil {
			return err
		}

		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}

		return os.WriteFile(target, data, 0644)
	})
}
