package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The pinned checksums are the release's (#398): checked against its
// sha256sums.txt and GitHub's asset digests when the pin was set.
func TestTailwindPinCoversThePlatforms(t *testing.T) {
	if !strings.HasPrefix(tailwindVersion, "v3.") {
		t.Errorf("pinned %s: the skeleton is Tailwind 3", tailwindVersion)
	}
	for _, p := range [][2]string{
		{"linux", "amd64"}, {"linux", "arm64"}, {"linux", "arm"},
		{"darwin", "amd64"}, {"darwin", "arm64"},
		{"windows", "amd64"}, {"windows", "arm64"},
	} {
		asset, err := tailwindAsset(p[0], p[1])
		if err != nil {
			t.Errorf("%s/%s: %v", p[0], p[1], err)
			continue
		}
		sum := tailwindChecksums[asset]
		if b, err := hex.DecodeString(sum); err != nil || len(b) != sha256.Size {
			t.Errorf("%s: checksum %q", asset, sum)
		}
	}
	if got := tailwindChecksums["tailwindcss-linux-x64"]; got != "4af3198c015616ea7d6617974ec3d70d987ecc00c1ca8463b0a30fd65cc7c06e" {
		t.Errorf("linux-x64 %s", got)
	}
	if _, err := tailwindAsset("plan9", "386"); !errors.Is(err, errTailwindPlatform) {
		t.Errorf("plan9: %v", err)
	}
}

// release serves body as the asset for the running platform, and pins its
// checksum to want.
func release(t *testing.T, body []byte, want string, status int) (asset string) {
	t.Helper()
	asset, err := tailwindAsset(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip(err)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+tailwindVersion+"/"+asset {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	oldURL, oldSums, oldClient := tailwindReleaseURL, tailwindChecksums, tailwindBaseClient
	tailwindReleaseURL = srv.URL
	tailwindChecksums = map[string]string{asset: want}
	tailwindBaseClient = srv.Client()
	t.Cleanup(func() { tailwindReleaseURL, tailwindChecksums, tailwindBaseClient = oldURL, oldSums, oldClient })
	return asset
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func binEntries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(filepath.Join(dir, "bin"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func TestTailwindInstallChecksTheDownload(t *testing.T) {
	body := []byte("#!/bin/sh\necho tailwind\n")
	release(t, body, sum(body), http.StatusOK)
	dir := t.TempDir()
	var out bytes.Buffer
	if err := installTailwind(context.Background(), dir, false, &out); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, tailwindBinPath())
	got, err := os.ReadFile(p)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("installed %q, %v", got, err)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(p); fi.Mode().Perm()&0o100 == 0 {
			t.Errorf("not executable: %v", fi.Mode())
		}
	}
	// A second install finds the pinned binary and leaves it.
	out.Reset()
	if err := installTailwind(context.Background(), dir, false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "already installed") {
		t.Errorf("second install said %q", out.String())
	}
}

func TestTailwindInstallRefusesAWrongChecksum(t *testing.T) {
	body := []byte("not the binary that was pinned")
	release(t, body, sum([]byte("the pinned binary")), http.StatusOK)
	dir := t.TempDir()
	err := installTailwind(context.Background(), dir, false, &bytes.Buffer{})
	if !errors.Is(err, errTailwindChecksum) {
		t.Fatalf("err %v", err)
	}
	if !strings.Contains(err.Error(), sum(body)) || !strings.Contains(err.Error(), sum([]byte("the pinned binary"))) {
		t.Errorf("the error names neither hash: %v", err)
	}
	if es := binEntries(t, dir); len(es) != 0 {
		t.Errorf("left %v", es)
	}
}

func TestTailwindInstallRefusesFailedAndOversizedDownloads(t *testing.T) {
	t.Run("http error", func(t *testing.T) {
		body := []byte("gone")
		release(t, body, sum(body), http.StatusNotFound)
		dir := t.TempDir()
		if err := installTailwind(context.Background(), dir, false, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "404") {
			t.Errorf("err %v", err)
		}
		if es := binEntries(t, dir); len(es) != 0 {
			t.Errorf("left %v", es)
		}
	})
	t.Run("too large", func(t *testing.T) {
		old := tailwindMaxBytes
		tailwindMaxBytes = 16
		t.Cleanup(func() { tailwindMaxBytes = old })
		body := bytes.Repeat([]byte("x"), 17)
		release(t, body, sum(body), http.StatusOK)
		dir := t.TempDir()
		if err := installTailwind(context.Background(), dir, false, &bytes.Buffer{}); !errors.Is(err, errTailwindTooLarge) {
			t.Errorf("err %v", err)
		}
		if es := binEntries(t, dir); len(es) != 0 {
			t.Errorf("left %v", es)
		}
	})
}

// The binary comes over HTTPS only, redirects included: a redirect to plain
// HTTP is refused before anything is read.
func TestTailwindInstallIsHTTPSOnly(t *testing.T) {
	asset, err := tailwindAsset(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip(err)
	}
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("over http"))
	}))
	t.Cleanup(plain.Close)
	tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/"+asset, http.StatusFound)
	}))
	t.Cleanup(tls.Close)
	oldURL, oldSums, oldClient := tailwindReleaseURL, tailwindChecksums, tailwindBaseClient
	t.Cleanup(func() { tailwindReleaseURL, tailwindChecksums, tailwindBaseClient = oldURL, oldSums, oldClient })
	tailwindChecksums = map[string]string{asset: sum([]byte("over http"))}
	tailwindBaseClient = tls.Client()

	for name, base := range map[string]string{"redirect to http": tls.URL, "http": plain.URL} {
		tailwindReleaseURL = base
		dir := t.TempDir()
		if err := installTailwind(context.Background(), dir, false, &bytes.Buffer{}); !errors.Is(err, errTailwindNotHTTPS) {
			t.Errorf("%s: %v", name, err)
		}
		if es := binEntries(t, dir); len(es) != 0 {
			t.Errorf("%s: left %v", name, es)
		}
	}
}

// A ./bin/tailwindcss that is not the pinned one may be the developer's own
// build: it is not replaced without --force.
func TestTailwindInstallKeepsAnotherBinaryWithoutForce(t *testing.T) {
	body := []byte("pinned")
	release(t, body, sum(body), http.StatusOK)
	dir := t.TempDir()
	p := filepath.Join(dir, tailwindBinPath())
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("my own build"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := installTailwind(context.Background(), dir, false, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Errorf("err %v", err)
	}
	if got, _ := os.ReadFile(p); string(got) != "my own build" {
		t.Errorf("replaced with %q", got)
	}
	if err := installTailwind(context.Background(), dir, true, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); string(got) != "pinned" {
		t.Errorf("--force left %q", got)
	}
}

// app is a generated app's CSS layout, with a fake tailwindcss in ./bin that
// writes the output file it is given (and loops with --watch).
func app(t *testing.T, withBin bool) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake tailwindcss is a shell script")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "resources", "css"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, tailwindInput), []byte("@tailwind base;"), 0o644); err != nil {
		t.Fatal(err)
	}
	if withBin {
		fake := `#!/bin/sh
out=""; watch=""
while [ $# -gt 0 ]; do
  case "$1" in -o) out="$2"; shift;; --watch) watch=1;; esac
  shift
done
mkdir -p "$(dirname "$out")"
echo "/* built by ./bin */" > "$out"
if [ -n "$watch" ]; then
  trap 'echo stopped > "$out.stopped"; exit 0' TERM
  while :; do sleep 0.05; done
fi
`
		if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "bin", "tailwindcss"), []byte(fake), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func noLook(string) (string, error) { return "", errors.New("not found") }

func TestTailwindToolIsFoundInOrder(t *testing.T) {
	dir := app(t, true)
	tool, ok := findTailwind(dir, false, noLook)
	if !ok || tool.name != "./bin/tailwindcss" {
		t.Fatalf("with ./bin: %+v %v", tool, ok)
	}
	if want := []string{"-i", "./resources/css/styles.css", "-o", "./public/css/styles.css"}; strings.Join(tool.args, " ") != strings.Join(want, " ") {
		t.Errorf("args %v", tool.args)
	}
	if tool, _ := findTailwind(dir, true, noLook); tool.args[len(tool.args)-1] != "--watch" {
		t.Errorf("watch args %v", tool.args)
	}

	bare := app(t, false)
	onPath := func(name string) (string, error) {
		if name == "tailwindcss" {
			return "/usr/local/bin/tailwindcss", nil
		}
		return "", errors.New("not found")
	}
	if tool, ok := findTailwind(bare, false, onPath); !ok || tool.path != "/usr/local/bin/tailwindcss" {
		t.Errorf("on PATH: %+v %v", tool, ok)
	}

	npm := func(name string) (string, error) {
		if name == "npm" {
			return "/usr/bin/npm", nil
		}
		return "", errors.New("not found")
	}
	if _, ok := findTailwind(bare, false, npm); ok {
		t.Error("npm without package.json")
	}
	if err := os.WriteFile(filepath.Join(bare, "package.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A new app has a package.json but no node_modules: npm run would fail
	// with npm's error instead of the hint.
	if _, ok := findTailwind(bare, false, npm); ok {
		t.Error("npm without node_modules")
	}
	if err := os.Mkdir(filepath.Join(bare, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if tool, ok := findTailwind(bare, true, npm); !ok || tool.path != "/usr/bin/npm" || strings.Join(tool.args, " ") != "run watch" {
		t.Errorf("npm: %+v %v", tool, ok)
	}
	if _, ok := findTailwind(bare, false, noLook); ok {
		t.Error("found a tool with nothing installed")
	}

	// An app without Tailwind's input has no CSS to build.
	plain := t.TempDir()
	if _, ok := findTailwind(plain, false, onPath); ok {
		t.Error("an app without resources/css/styles.css")
	}
}

// tjo run builds the CSS before it starts the app, and starts the app when
// there is no tool to build it with.
func TestRunBuildsTheCSSFirst(t *testing.T) {
	dir := app(t, true)
	var out bytes.Buffer
	started := false
	err := runNormalIn(dir, &out, &out, noLook, func() error {
		started = true
		if _, err := os.Stat(filepath.Join(dir, tailwindOutput)); err != nil {
			t.Errorf("the app started before the CSS was built: %v", err)
		}
		return nil
	})
	if err != nil || !started {
		t.Fatalf("started %v, %v", started, err)
	}

	bare := app(t, false)
	out.Reset()
	started = false
	if err := runNormalIn(bare, &out, &out, noLook, func() error { started = true; return nil }); err != nil || !started {
		t.Fatalf("without a tool: started %v, %v", started, err)
	}
	if !strings.Contains(out.String(), "tjo tailwind install") {
		t.Errorf("no hint: %q", out.String())
	}
}

// tjo run --watch keeps tailwindcss --watch running beside the app and stops
// it with the session.
func TestWatchRunsTailwindBesideTheApp(t *testing.T) {
	dir := app(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	var out bytes.Buffer
	stop := startTailwindWatch(ctx, dir, &out, &out, noLook, time.Second)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, tailwindOutput)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("tailwindcss --watch never wrote its output")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	stop()
	if _, err := os.Stat(filepath.Join(dir, tailwindOutput+".stopped")); err != nil {
		t.Errorf("tailwindcss --watch was not stopped with SIGTERM: %v", err)
	}
}

// The bundled browserslist's "run npx update-browserslist-db" is advice for
// a Node setup the standalone binary does not have: it is silenced.
func TestTailwindCommandSilencesTheNpxAdvice(t *testing.T) {
	cmd := tailwindTool{path: "/bin/true"}.command(context.Background(), t.TempDir(), nil, nil)
	found := false
	for _, kv := range cmd.Env {
		if kv == "BROWSERSLIST_IGNORE_OLD_DATA=1" {
			found = true
		}
	}
	if !found || len(cmd.Env) < 2 {
		t.Errorf("env %v", cmd.Env)
	}
}
