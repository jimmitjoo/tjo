package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// sandbox runs evals/sandbox/agent.sh against a docker on PATH that records
// what it was asked to do, with a home that holds a Claude login and a
// TMPDIR of its own, so the test sees every file the wrapper leaves behind.
type sandbox struct {
	t       *testing.T
	log     string // the stub's records
	tmp     string // the wrapper's TMPDIR
	app     string // the arm's app, the wrapper's working directory
	env     []string
	wrapper string
}

// stubDocker is a docker CLI that records each call. "run" writes its
// arguments one a line to run.args, its stdin to run.stdin and the mode of
// the login it was given to login.mode, then does what STUB_MODE says: ok
// exits 0, fail exits 3, and hang marks itself ready and sleeps. "rm" is
// recorded in rm.args.
const stubDocker = `#!/bin/sh
cmd=$1; shift
case $cmd in
rm) printf '%s\n' "$@" > "$STUB_LOG/rm.args"; exit 0 ;;
run) ;;
*) exit 9 ;;
esac
printf '%s\n' "$@" > "$STUB_LOG/run.args"
cat > "$STUB_LOG/run.stdin"
for a in "$@"; do
  case $a in
  *:/home/agent/.claude) stat -c %a "${a%%:*}/.credentials.json" > "$STUB_LOG/login.mode" ;;
  esac
done
case $STUB_MODE in
ok) exit 0 ;;
fail) exit 3 ;;
hang) trap 'kill $!; exit 143' TERM; : > "$STUB_LOG/ready"; sleep 30 & wait ;;
esac
`

func newSandbox(t *testing.T, mode string, tjoArm bool) *sandbox {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("agent.sh is a POSIX shell script")
	}
	root := t.TempDir()
	s := &sandbox{t: t, log: filepath.Join(root, "log"), tmp: filepath.Join(root, "tmp")}
	bin, home, arm := filepath.Join(root, "bin"), filepath.Join(root, "home"), filepath.Join(root, "arm")
	s.app = filepath.Join(arm, "app")
	dirs := []string{s.log, s.tmp, bin, filepath.Join(home, ".claude"), s.app}
	if tjoArm {
		dirs = append(dirs, filepath.Join(arm, "tjo-module"))
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(stubDocker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(`{"secret":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	wrapper, err := filepath.Abs(filepath.Join("sandbox", "agent.sh"))
	if err != nil {
		t.Fatal(err)
	}
	s.wrapper = wrapper
	s.env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HOME="+home, "TMPDIR="+s.tmp, "STUB_LOG="+s.log, "STUB_MODE="+mode)
	return s
}

func (s *sandbox) command() *exec.Cmd {
	cmd := exec.Command("sh", s.wrapper, "--model", "m")
	cmd.Dir = s.app
	cmd.Env = s.env
	cmd.Stdin = strings.NewReader("the prompt")
	return cmd
}

func (s *sandbox) read(name string) string {
	s.t.Helper()
	b, err := os.ReadFile(filepath.Join(s.log, name))
	if err != nil {
		s.t.Fatalf("the stub left no %s: %v", name, err)
	}
	return strings.TrimSpace(string(b))
}

// leftBehind is what the wrapper left in its TMPDIR.
func (s *sandbox) leftBehind() []string {
	s.t.Helper()
	entries, err := os.ReadDir(s.tmp)
	if err != nil {
		s.t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// The copy of the login the container is given is removed when the agent
// is done, whether it succeeded or not, and the agent's exit status is the
// wrapper's.
func TestSandboxRemovesItsLoginCopy(t *testing.T) {
	for mode, want := range map[string]int{"ok": 0, "fail": 3} {
		t.Run(mode, func(t *testing.T) {
			s := newSandbox(t, mode, false)
			out, err := s.command().CombinedOutput()
			code := 0
			if err != nil {
				exit, ok := err.(*exec.ExitError)
				if !ok {
					t.Fatalf("agent.sh: %v\n%s", err, out)
				}
				code = exit.ExitCode()
			}
			if code != want {
				t.Errorf("agent.sh exited %d, want the agent's %d\n%s", code, want, out)
			}
			if left := s.leftBehind(); len(left) > 0 {
				t.Errorf("agent.sh left %v in its TMPDIR, a copy of the login", left)
			}
			if mode := s.read("login.mode"); mode != "600" {
				t.Errorf("the login copy had mode %s, want 600", mode)
			}
			if stdin := s.read("run.stdin"); stdin != "the prompt" {
				t.Errorf("the agent read %q on stdin, want the prompt", stdin)
			}
		})
	}
}

// The container runs with no capabilities, no privilege gain and a bound on
// processes, under a name of its own, and the tjo arm's copy of the
// framework is read-only.
func TestSandboxRunsTheAgentWithoutPrivileges(t *testing.T) {
	s := newSandbox(t, "ok", true)
	// runAgentInDir has already added -modcacherw.
	s.env = append(s.env, "GOFLAGS=-mod=mod -modcacherw")
	if out, err := s.command().CombinedOutput(); err != nil {
		t.Fatalf("agent.sh: %v\n%s", err, out)
	}
	args := strings.Split(s.read("run.args"), "\n")
	module := filepath.Join(filepath.Dir(s.app), "tjo-module")
	for _, want := range [][]string{
		{"--cap-drop=ALL"},
		{"--security-opt=no-new-privileges"},
		{"--pids-limit", "512"},
		{"-v", module + ":" + module + ":ro"},
	} {
		if i := slices.Index(args, want[0]); i < 0 || !slices.Equal(args[i:min(i+len(want), len(args))], want) {
			t.Errorf("docker run %q, missing %q", args, want)
		}
	}
	if i := slices.Index(args, "--name"); i < 0 || i+1 >= len(args) || !strings.HasPrefix(args[i+1], "tjo-eval-") {
		t.Errorf("docker run %q, want --name tjo-eval-...", args)
	}
	for _, a := range args {
		if strings.HasPrefix(a, "GOFLAGS=") && strings.Count(a, "-modcacherw") != 1 {
			t.Errorf("docker run passes %q, want -modcacherw once", a)
		}
	}
}

// When the wrapper is stopped, as runAgentInDir does at its timeout, the
// container is removed by its name and so is the copy of the login.
func TestSandboxStopsTheContainerWhenStopped(t *testing.T) {
	s := newSandbox(t, "hang", false)
	cmd := s.command()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(s.log, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatal("the stub agent never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Error("agent.sh exited 0 when it was stopped")
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("agent.sh did not stop on SIGTERM")
	}
	args := strings.Split(s.read("run.args"), "\n")
	i := slices.Index(args, "--name")
	if i < 0 || i+1 >= len(args) {
		t.Fatalf("docker run %q, no --name", args)
	}
	if rm := s.read("rm.args"); rm != "-f\n"+args[i+1] {
		t.Errorf("docker rm %q, want -f %s", rm, args[i+1])
	}
	if left := s.leftBehind(); len(left) > 0 {
		t.Errorf("agent.sh left %v in its TMPDIR, a copy of the login", left)
	}
}

// At its timeout, runAgentInDir asks the agent to stop with SIGTERM, which
// the sandbox traps to remove its container, rather than killing it.
func TestRunAgentInDirStopsTheAgentWithSIGTERM(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGTERM on Windows")
	}
	root := t.TempDir()
	app := filepath.Join(root, "app")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "stopped")
	script := filepath.Join(root, "agent.sh")
	body := "#!/bin/sh\ntrap ': > \"" + marker + "\"; kill $!; exit 1' TERM\nsleep 30 & wait\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := runAgentInDir("sh "+script, app, "", 300*time.Millisecond); err == nil {
		t.Fatal("an agent stopped at its timeout returned no error")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the agent was not sent SIGTERM at its timeout: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("runAgentInDir took %v to return after its timeout", d)
	}
}
