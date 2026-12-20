package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

const (
	defaultWatchPollInterval = 150 * time.Millisecond
	defaultWatchDebounce     = 150 * time.Millisecond
	defaultWatchGracePeriod  = 5 * time.Second
)

// watchIgnoredDirs lists directory names skipped completely when scanning for
// source changes.
var watchIgnoredDirs = map[string]bool{
	".git":         true,
	"db-data":      true,
	"logs":         true,
	"node_modules": true,
	"tmp":          true,
	"vendor":       true,
}

type watchConfig struct {
	root         string
	outDir       string
	pollInterval time.Duration
	debounce     time.Duration
	gracePeriod  time.Duration
	stdout       io.Writer
	stderr       io.Writer
	stdin        io.Reader
}

type fileStamp struct {
	modTime time.Time
	size    int64
}

type runningChild struct {
	cmd     *exec.Cmd
	binPath string
	done    chan error
}

// watchRun builds the application in cfg.root to a temporary binary, runs it,
// and rebuilds/restarts whenever watched files change. A failed build prints
// the error and leaves the currently running server untouched. When ctx is
// cancelled (e.g. on SIGINT/SIGTERM), the child process is stopped cleanly
// with SIGTERM followed by SIGKILL after the grace period, and the temp
// directory is removed (#397).
func watchRun(ctx context.Context, cfg watchConfig) error {
	if cfg.root == "" {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		cfg.root = wd
	}
	if cfg.pollInterval <= 0 {
		cfg.pollInterval = defaultWatchPollInterval
	}
	if cfg.debounce <= 0 {
		cfg.debounce = defaultWatchDebounce
	}
	if cfg.gracePeriod <= 0 {
		cfg.gracePeriod = defaultWatchGracePeriod
	}
	if cfg.stdout == nil {
		cfg.stdout = os.Stdout
	}
	if cfg.stderr == nil {
		cfg.stderr = os.Stderr
	}

	tmpDir, err := os.MkdirTemp("", "tjo-watch-*")
	if err != nil {
		return fmt.Errorf("create watch temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	var (
		current *runningChild
		gen     int
	)
	defer func() {
		stopRunningChild(current, cfg.gracePeriod)
	}()

	buildAndRestart := func() {
		gen++
		binName := fmt.Sprintf("app-%d", gen)
		if runtime.GOOS == "windows" {
			binName += ".exe"
		}
		binPath := filepath.Join(tmpDir, binName)

		buildCmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, ".")
		buildCmd.Dir = cfg.root
		buildCmd.Stdout = cfg.stdout
		buildCmd.Stderr = cfg.stderr
		if err := buildCmd.Run(); err != nil {
			_ = os.Remove(binPath)
			if ctx.Err() != nil {
				return
			}
			fmt.Fprintf(cfg.stderr, "Build failed: %v (keeping previous server running)\n", err)
			return
		}

		stopRunningChild(current, cfg.gracePeriod)
		current = nil
		if ctx.Err() != nil {
			_ = os.Remove(binPath)
			return
		}

		childCmd := exec.Command(binPath)
		childCmd.Dir = cfg.root
		childCmd.Stdout = cfg.stdout
		childCmd.Stderr = cfg.stderr
		childCmd.Stdin = cfg.stdin
		prepareChildCmd(childCmd)

		if err := childCmd.Start(); err != nil {
			_ = os.Remove(binPath)
			fmt.Fprintf(cfg.stderr, "Failed to start server: %v\n", err)
			return
		}
		done := make(chan error, 1)
		go func() {
			done <- childCmd.Wait()
		}()
		current = &runningChild{
			cmd:     childCmd,
			binPath: binPath,
			done:    done,
		}
	}

	outDir := cfg.outDir
	if outDir == "" {
		outDir = tmpDir
	}

	// Capture initial snapshot before the first build so edits made during the
	// initial compile trigger a follow-up rebuild.
	watchViews := appCachesTemplates(cfg.root)
	snapshot, err := scanWatchedFiles(cfg.root, outDir, watchViews)
	if err != nil {
		return err
	}

	buildAndRestart()

	ticker := time.NewTicker(cfg.pollInterval)
	defer ticker.Stop()

	var (
		dirty   bool
		lastMod time.Time
	)

	for {
		var childDone <-chan error
		if current != nil {
			childDone = current.done
		}
		select {
		case <-ctx.Done():
			return nil
		case exitErr := <-childDone:
			_ = os.Remove(current.binPath)
			current = nil
			if exitErr != nil {
				fmt.Fprintf(cfg.stderr, "Server exited (%v), waiting for a change...\n", exitErr)
			} else {
				fmt.Fprintf(cfg.stderr, "Server exited, waiting for a change...\n")
			}
		case <-ticker.C:
			next, err := scanWatchedFiles(cfg.root, outDir, watchViews)
			if err != nil {
				fmt.Fprintf(cfg.stderr, "Watch scan error: %v\n", err)
				continue
			}
			if !stampsEqual(snapshot, next) {
				snapshot = next
				dirty = true
				lastMod = time.Now()
				continue
			}
			if dirty && time.Since(lastMod) >= cfg.debounce {
				dirty = false
				fmt.Fprintf(cfg.stdout, "Change detected, rebuilding...\n")
				// Re-check template caching and refresh snapshot right before
				// compiling so .env/embed.go edits and edits arriving while
				// `go build` runs are picked up on the next poll.
				watchViews = appCachesTemplates(cfg.root)
				if pre, err := scanWatchedFiles(cfg.root, outDir, watchViews); err == nil {
					snapshot = pre
				}
				buildAndRestart()
			}
		}
	}
}

func stopRunningChild(child *runningChild, grace time.Duration) {
	if child == nil {
		return
	}
	defer func() { _ = os.Remove(child.binPath) }()

	// Already exited on its own.
	select {
	case <-child.done:
		return
	default:
	}

	_ = terminateChild(child.cmd)

	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-child.done:
	case <-timer.C:
		_ = killChild(child.cmd)
		<-child.done
	}
}

// appCachesTemplates reports whether changes under views/ require a rebuild
// and restart. Templates are cached when DEBUG is false (render.Render caches
// parsed templates in memory) or when a Go file embeds views via //go:embed
// (as generated Tjo apps do in embed.go). When DEBUG=true and views are read
// from disk without embedding, render.Render re-parses them on every request,
// so no restart is needed (#397).
func appCachesTemplates(root string) bool {
	debugVal := os.Getenv("DEBUG")
	if debugVal == "" {
		if vals, err := godotenv.Read(filepath.Join(root, ".env")); err == nil {
			debugVal = vals["DEBUG"]
		}
	}
	if !strings.EqualFold(strings.TrimSpace(debugVal), "true") {
		return true
	}

	embedsViews := false
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && watchIgnoredDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		for _, line := range strings.Split(string(raw), "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "//go:embed ") {
				continue
			}
			for _, tok := range strings.Fields(strings.TrimPrefix(trimmed, "//go:embed ")) {
				pat := strings.TrimPrefix(tok, "all:")
				if pat == "views" || strings.HasPrefix(pat, "views/") {
					embedsViews = true
					return fs.SkipAll
				}
			}
		}
		return nil
	})
	return embedsViews
}

// scanWatchedFiles walks root and returns modification stamps for every file
// that should trigger a rebuild (.go except *_test.go, go.mod, go.sum, .env,
// and files under views/ when watchViews is true). Directories in
// watchIgnoredDirs and outDir are skipped.
func scanWatchedFiles(root, outDir string, watchViews bool) (map[string]fileStamp, error) {
	outAbs := ""
	if outDir != "" {
		if abs, err := filepath.Abs(outDir); err == nil {
			outAbs = abs
		}
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}

	stamps := make(map[string]fileStamp)
	err = filepath.WalkDir(rootAbs, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if p == rootAbs {
				return walkErr
			}
			// Skip unreadable subdirectories (such as Docker's 0700 Postgres
			// data dir) and transiently removed entries instead of aborting
			// the entire watch scan (#397).
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			if errors.Is(walkErr, fs.ErrPermission) || os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			if p != rootAbs {
				if watchIgnoredDirs[d.Name()] || (outAbs != "" && p == outAbs) {
					return filepath.SkipDir
				}
			}
			return nil
		}

		rel, err := filepath.Rel(rootAbs, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if !isWatchedPath(relSlash, d.Name(), watchViews) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		stamps[relSlash] = fileStamp{
			modTime: info.ModTime(),
			size:    info.Size(),
		}
		return nil
	})
	return stamps, err
}

func isWatchedPath(relSlash, base string, watchViews bool) bool {
	if base == ".env" || base == "go.mod" || base == "go.sum" {
		return true
	}
	if strings.HasSuffix(base, ".go") && !strings.HasSuffix(base, "_test.go") {
		return true
	}
	if watchViews && (strings.HasPrefix(relSlash, "views/") || relSlash == "views") {
		return true
	}
	return false
}

func stampsEqual(a, b map[string]fileStamp) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !va.modTime.Equal(vb.modTime) || va.size != vb.size {
			return false
		}
	}
	return true
}
