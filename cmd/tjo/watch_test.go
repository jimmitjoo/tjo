//go:build !windows

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Issue #397: `tjo run --watch` must rebuild and restart a generated app with
// a built-in watcher (no `air` on PATH, no `go install ...@latest`), keep the
// previous server answering when a change does not compile, and exit cleanly
// on SIGINT with no orphan child process.
func TestRunWatchRebuildsKeepsOldOnErrorAndExitsCleanlyOnSIGINT(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	// Build the tjo CLI binary under test.
	binDir := t.TempDir()
	tjoBin := filepath.Join(binDir, "tjo")
	buildCLI := exec.Command("go", "build", "-o", tjoBin, ".")
	if out, err := buildCLI.CombinedOutput(); err != nil {
		t.Fatalf("build tjo CLI: %v\n%s", err, out)
	}

	// Create a PATH containing only `go` (no `air`) so this test proves
	// `tjo run --watch` never depends on Air.
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("locate go binary: %v", err)
	}
	goOnlyBin := t.TempDir()
	if err := os.Symlink(goPath, filepath.Join(goOnlyBin, "go")); err != nil {
		t.Fatalf("symlink go: %v", err)
	}

	// Scaffold a real generated app from the embedded skeleton.
	appDir := filepath.Join(t.TempDir(), "watchdemo")
	if err := extractSkeleton(appDir); err != nil {
		t.Fatalf("extractSkeleton: %v", err)
	}
	if err := rewriteWatchDemoModule(appDir, repoRoot); err != nil {
		t.Fatalf("rewriteWatchDemoModule: %v", err)
	}

	port := pickFreePort(t)
	envData, err := templateFS.ReadFile("templates/env.txt")
	if err != nil {
		t.Fatal(err)
	}
	envText := strings.ReplaceAll(string(envData), "${APP_NAME}", "watchdemo")
	envText = strings.ReplaceAll(envText, "${KEY}", "12345678901234567890123456789012")
	envText = strings.ReplaceAll(envText, "PORT=4000", fmt.Sprintf("PORT=%d", port))
	if err := os.WriteFile(filepath.Join(appDir, ".env"), []byte(envText), 0o600); err != nil {
		t.Fatal(err)
	}

	// Start with a handler that reports a version tag and the child PID so we
	// can verify rebuilds, preserved PID on build errors, and zero orphans on exit.
	handlerPath := filepath.Join(appDir, "handlers", "handlers.go")
	writeHandler := func(tag string, bump time.Duration) {
		t.Helper()
		src := fmt.Sprintf(`package handlers

import (
	"fmt"
	"net/http"
	"os"
	"watchdemo/data"

	"github.com/jimmitjoo/tjo"
)

type Handlers struct {
	App    *tjo.Tjo
	Models data.Models
}

func (h *Handlers) Home(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "%s:%%d:%%s", os.Getpid(), os.Getenv("WATCH_MARKER"))
}
`, tag)
		if err := os.WriteFile(handlerPath, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		if bump > 0 {
			future := time.Now().Add(bump)
			if err := os.Chtimes(handlerPath, future, future); err != nil {
				t.Fatal(err)
			}
		}
	}
	writeHandler("v1", 0)

	// Start `tjo run --watch` with a clean environment (so earlier tests in
	// cmd/tjo that called godotenv.Load cannot leak PORT or APP_NAME), air
	// absent from PATH, and GOPROXY=off.
	cmd := exec.Command(tjoBin, "run", "--watch")
	cmd.Dir = appDir
	cmd.Env = cleanWatchEnv(goOnlyBin)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}

	var (
		logMu      sync.Mutex
		logBuilder strings.Builder
		buildErrCh = make(chan string, 16)
	)
	drain := func(r io.Reader) {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			line := sc.Text()
			logMu.Lock()
			logBuilder.WriteString(line)
			logBuilder.WriteByte('\n')
			logMu.Unlock()
			if strings.Contains(strings.ToLower(line), "build failed") || strings.Contains(line, "syntax error") {
				select {
				case buildErrCh <- line:
				default:
				}
			}
		}
	}

	if err := cmd.Start(); err != nil {
		t.Fatalf("start tjo run --watch: %v", err)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); drain(stdoutPipe) }()
	go func() { defer wg.Done(); drain(stderrPipe) }()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGKILL)
		}
		select {
		case <-waitCh:
		case <-time.After(3 * time.Second):
		}
		wg.Wait()
	})

	getLogs := func() string {
		logMu.Lock()
		defer logMu.Unlock()
		return logBuilder.String()
	}

	baseURL := fmt.Sprintf("http://127.0.0.1:%d/", port)
	client := &http.Client{Timeout: 2 * time.Second}

	waitForResponse := func(wantTag, wantMarker string, timeout time.Duration) int {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case err := <-waitCh:
				t.Fatalf("tjo run --watch exited early while waiting for %q/%q: %v\nlogs:\n%s", wantTag, wantMarker, err, getLogs())
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %q/%q at %s\nlogs:\n%s", wantTag, wantMarker, baseURL, getLogs())
			case <-ticker.C:
				resp, err := client.Get(baseURL)
				if err != nil {
					continue
				}
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					continue
				}
				parts := strings.SplitN(strings.TrimSpace(string(body)), ":", 3)
				if len(parts) == 3 && parts[0] == wantTag && parts[2] == wantMarker {
					pid, err := strconv.Atoi(parts[1])
					if err == nil && pid > 0 {
						return pid
					}
				}
			}
		}
	}

	// 1. Initial build serves v1.
	pid1 := waitForResponse("v1", "", 30*time.Second)

	// 2. Edit handler to v2 -> rebuilds and restarts within a few seconds.
	writeHandler("v2", 2*time.Second)
	pid2 := waitForResponse("v2", "", 20*time.Second)
	if pid2 == pid1 {
		t.Fatalf("expected new child PID after rebuild, still got %d", pid1)
	}
	waitForProcessGone(t, pid1, 5*time.Second)

	// 3. Introduce a compile error -> build error printed, old v2 server keeps answering.
	if err := os.WriteFile(handlerPath, []byte("package handlers\nfunc broken( {\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(4 * time.Second)
	if err := os.Chtimes(handlerPath, future, future); err != nil {
		t.Fatal(err)
	}

	select {
	case <-buildErrCh:
	case err := <-waitCh:
		t.Fatalf("tjo run --watch exited on compile error: %v\nlogs:\n%s", err, getLogs())
	case <-time.After(15 * time.Second):
		t.Fatalf("timed out waiting for build failure log\nlogs:\n%s", getLogs())
	}

	// Old server must still answer with v2 and pid2.
	resp, err := client.Get(baseURL)
	if err != nil {
		t.Fatalf("old server stopped answering after compile error: %v\nlogs:\n%s", err, getLogs())
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if want := fmt.Sprintf("v2:%d:", pid2); string(body) != want {
		t.Fatalf("after compile error: GET / = %q, want %q", string(body), want)
	}

	// 4. Fix the compile error -> rebuilds and serves v3.
	writeHandler("v3", 6*time.Second)
	pid3 := waitForResponse("v3", "", 20*time.Second)
	if pid3 == pid2 {
		t.Fatalf("expected new child PID after fixing compile error, still got %d", pid2)
	}
	waitForProcessGone(t, pid2, 5*time.Second)

	// 5. Edit .env -> restarts and picks up the updated environment variable.
	envPath := filepath.Join(appDir, ".env")
	if err := os.WriteFile(envPath, []byte(envText+"\nWATCH_MARKER=reloaded\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	envFuture := time.Now().Add(8 * time.Second)
	if err := os.Chtimes(envPath, envFuture, envFuture); err != nil {
		t.Fatal(err)
	}
	pid4 := waitForResponse("v3", "reloaded", 20*time.Second)
	if pid4 == pid3 {
		t.Fatalf("expected new child PID after .env edit, still got %d", pid3)
	}
	waitForProcessGone(t, pid3, 5*time.Second)

	// 6. Send SIGINT -> watcher exits cleanly with no orphan child process.
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("send SIGINT: %v", err)
	}
	select {
	case err := <-waitCh:
		if err != nil {
			t.Fatalf("tjo run --watch exited with error on SIGINT: %v\nlogs:\n%s", err, getLogs())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("tjo run --watch did not exit cleanly on SIGINT\nlogs:\n%s", getLogs())
	}
	waitForProcessGone(t, pid4, 5*time.Second)
}

func waitForProcessGone(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("child process %d is still alive (kill(0) err=%v)", pid, err)
		case <-ticker.C:
		}
	}
}

func pickFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func rewriteWatchDemoModule(appDir, repoRoot string) error {
	rootGoMod, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		return err
	}
	gomod := strings.Replace(string(rootGoMod), "module github.com/jimmitjoo/tjo", "module watchdemo", 1) +
		"\nrequire github.com/jimmitjoo/tjo v0.0.0\n" +
		"replace github.com/jimmitjoo/tjo => " + repoRoot + "\n"
	if err := os.WriteFile(filepath.Join(appDir, "go.mod"), []byte(gomod), 0o644); err != nil {
		return err
	}

	// Copy the repo's go.sum so offline `go build` resolves transitive dependencies.
	if sumData, err := os.ReadFile(filepath.Join(repoRoot, "go.sum")); err == nil {
		if err := os.WriteFile(filepath.Join(appDir, "go.sum"), sumData, 0o644); err != nil {
			return err
		}
	}

	return filepath.WalkDir(appDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".go" {
			return err
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		updated := strings.ReplaceAll(string(raw), "myapp", "watchdemo")
		return os.WriteFile(p, []byte(updated), 0o644)
	})
}

func cleanWatchEnv(goOnlyBin string) []string {
	keep := []string{
		"HOME", "USER", "TMPDIR", "XDG_CACHE_HOME",
		"GOPATH", "GOMODCACHE", "GOCACHE", "GOROOT", "GOTOOLCHAIN",
		"CGO_ENABLED", "CC", "CXX",
	}
	out := []string{
		"PATH=" + goOnlyBin,
		"GOPROXY=off",
	}
	for _, k := range keep {
		if v, ok := os.LookupEnv(k); ok {
			out = append(out, k+"="+v)
		}
	}
	return out
}
