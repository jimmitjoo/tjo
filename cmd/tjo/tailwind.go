package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

// Tailwind's standalone binary builds an app's CSS with no Node (#398). The
// release is pinned, never "latest": a new pin is a reviewed change here.
// v3, because the skeleton is Tailwind 3 (tailwind.config.js with
// @tailwindcss/forms, which the v3 binary bundles).
const tailwindVersion = "v3.4.19"

// tailwindChecksums are the SHA-256 of each asset of tailwindVersion, from
// the release's sha256sums.txt, which agreed with GitHub's asset digests when
// the pin was set.
var tailwindChecksums = map[string]string{
	"tailwindcss-linux-arm64":       "e5b2d27694daa80cc52ec29553ba2c6bd43d86bd51a9d633ed24058b9c05a676",
	"tailwindcss-linux-armv7":       "e3610b109a64720295e1c00a18dd2d6d79d3cddc618219aa0830de97a55429a4",
	"tailwindcss-linux-x64":         "4af3198c015616ea7d6617974ec3d70d987ecc00c1ca8463b0a30fd65cc7c06e",
	"tailwindcss-macos-arm64":       "7fdeb00818b6214a337383063282b2361ecb08bbc08f8c8a7ba97ee1e2eaa4fe",
	"tailwindcss-macos-x64":         "a597f407e0f1f03535731f5b42f1576a8152cb5fffc2f38e754722bc0c280045",
	"tailwindcss-windows-arm64.exe": "f2b6b999747aa0ae31999d59db117b1ba1e4e15e17675d7108e30aac4b680686",
	"tailwindcss-windows-x64.exe":   "a15158c4c5e0e7a75f7229bfe4986fe7710d2edc468b6f96c8981f78ab211347",
}

var (
	// tailwindReleaseURL is where the assets are, by version. A variable for
	// the tests.
	tailwindReleaseURL = "https://github.com/tailwindlabs/tailwindcss/releases/download"
	// tailwindMaxBytes caps a download: the assets are 30 to 55 MB.
	tailwindMaxBytes int64 = 128 << 20
	// tailwindBaseClient is the transport the download uses, with
	// tailwindClient's rules on top. A variable for the tests' TLS server.
	tailwindBaseClient = http.DefaultClient
)

var (
	errTailwindPlatform = errors.New("no pinned Tailwind binary for this platform")
	errTailwindChecksum = errors.New("the downloaded Tailwind binary does not match the pinned checksum")
	errTailwindTooLarge = errors.New("the Tailwind download is larger than any release asset")
	errTailwindNotHTTPS = errors.New("the Tailwind binary is downloaded over HTTPS only")
)

// tailwindClient is base, refusing any URL that is not HTTPS: the first and
// every redirect (GitHub sends the download on to its asset host).
func tailwindClient(base *http.Client) *http.Client {
	c := *base
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return fmt.Errorf("%w: redirected to %s", errTailwindNotHTTPS, req.URL.Redacted())
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &c
}

// The paths the skeleton's package.json builds with.
const (
	tailwindInput  = "resources/css/styles.css"
	tailwindOutput = "public/css/styles.css"
)

func tailwindAsset(goos, goarch string) (string, error) {
	osName := map[string]string{"linux": "linux", "darwin": "macos", "windows": "windows"}[goos]
	arch := map[string]string{"amd64": "x64", "arm64": "arm64", "arm": "armv7"}[goarch]
	asset := "tailwindcss-" + osName + "-" + arch
	if goos == "windows" {
		asset += ".exe"
	}
	if osName == "" || arch == "" || tailwindChecksums[asset] == "" {
		return "", fmt.Errorf("%w (%s/%s): install tailwindcss yourself, or use npm", errTailwindPlatform, goos, goarch)
	}
	return asset, nil
}

// tailwindBinPath is the project's own copy, relative to its root.
func tailwindBinPath() string {
	if runtime.GOOS == "windows" {
		return filepath.Join("bin", "tailwindcss.exe")
	}
	return filepath.Join("bin", "tailwindcss")
}

func fileSHA256(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// installTailwind downloads the pinned binary for this platform to
// root/bin/tailwindcss. It writes to a temporary file beside it and renames
// that only once its checksum matches, so a failed or tampered download
// leaves nothing behind. A binary already there that is not the pinned one
// is kept unless force is set.
func installTailwind(ctx context.Context, root string, force bool, out io.Writer) error {
	asset, err := tailwindAsset(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return err
	}
	want := tailwindChecksums[asset]
	dst := filepath.Join(root, tailwindBinPath())
	if got, err := fileSHA256(dst); err == nil {
		if got == want {
			fmt.Fprintf(out, "Tailwind %s is already installed at %s\n", tailwindVersion, tailwindBinPath())
			return nil
		}
		if !force {
			return fmt.Errorf("%s is not Tailwind %s (sha256 %s): use --force to replace it", tailwindBinPath(), tailwindVersion, got)
		}
	}

	url := tailwindReleaseURL + "/" + tailwindVersion + "/" + asset
	fmt.Fprintf(out, "Downloading %s\n", url)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if req.URL.Scheme != "https" {
		return fmt.Errorf("%w: %s", errTailwindNotHTTPS, url)
	}
	resp, err := tailwindClient(tailwindBaseClient).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: %s", url, resp.Status)
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tailwindcss-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, tailwindMaxBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > tailwindMaxBytes {
		return fmt.Errorf("%w (%d bytes)", errTailwindTooLarge, tailwindMaxBytes)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("%w: got sha256 %s, want %s", errTailwindChecksum, got, want)
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return err
	}
	fmt.Fprintf(out, "Installed Tailwind %s at %s\n", tailwindVersion, tailwindBinPath())
	return nil
}

// tailwindTool is how an app's CSS is built.
type tailwindTool struct {
	name string // as the user would type it, for messages
	path string
	args []string
}

// findTailwind finds the tool for root's CSS: the project's ./bin copy, then
// tailwindcss on PATH, then npm when the app has a package.json. An app
// without Tailwind's input file has no CSS to build.
func findTailwind(root string, watch bool, lookPath func(string) (string, error)) (tailwindTool, bool) {
	if _, err := os.Stat(filepath.Join(root, tailwindInput)); err != nil {
		return tailwindTool{}, false
	}
	args := []string{"-i", "./" + tailwindInput, "-o", "./" + tailwindOutput}
	if watch {
		args = append(args, "--watch")
	}
	local := filepath.Join(root, tailwindBinPath())
	if fi, err := os.Stat(local); err == nil && !fi.IsDir() {
		return tailwindTool{name: "./" + filepath.ToSlash(tailwindBinPath()), path: local, args: args}, true
	}
	if p, err := lookPath("tailwindcss"); err == nil {
		return tailwindTool{name: "tailwindcss", path: p, args: args}, true
	}
	// npm only once its packages are installed: in a new app npm run would
	// fail with npm's own error rather than say how to build without it.
	_, pkgErr := os.Stat(filepath.Join(root, "package.json"))
	_, modErr := os.Stat(filepath.Join(root, "node_modules"))
	if pkgErr == nil && modErr == nil {
		if p, err := lookPath("npm"); err == nil {
			script := "build"
			if watch {
				script = "watch"
			}
			return tailwindTool{name: "npm run " + script, path: p, args: []string{"run", script}}, true
		}
	}
	return tailwindTool{}, false
}

const tailwindHint = "No Tailwind found for resources/css/styles.css: run `tjo tailwind install` to build the CSS without Node."

// errNoTailwind is tjo tailwind build's error for the same case.
var errNoTailwind = errors.New("no Tailwind found for resources/css/styles.css: run `tjo tailwind install` to build the CSS without Node")

func (t tailwindTool) command(ctx context.Context, root string, stdout, stderr io.Writer) *exec.Cmd {
	cmd := exec.CommandContext(ctx, t.path, t.args...)
	cmd.Dir = root
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// The bundled browserslist tells you to run npx when its data is old,
	// which a build without Node cannot do and need not.
	cmd.Env = append(os.Environ(), "BROWSERSLIST_IGNORE_OLD_DATA=1")
	return cmd
}

// buildTailwind builds root's CSS once. ok is false when there is no tool.
func buildTailwind(ctx context.Context, root string, stdout, stderr io.Writer, lookPath func(string) (string, error)) (ok bool, err error) {
	tool, ok := findTailwind(root, false, lookPath)
	if !ok {
		return false, nil
	}
	if err := tool.command(ctx, root, stdout, stderr).Run(); err != nil {
		return true, fmt.Errorf("%s: %w", tool.name, err)
	}
	return true, nil
}

// startTailwindWatch runs the tool with --watch beside the app, in its own
// process group, until the returned stop is called: SIGTERM, then SIGKILL
// after grace. Without a tool it prints the hint and stop does nothing.
func startTailwindWatch(ctx context.Context, root string, stdout, stderr io.Writer, lookPath func(string) (string, error), grace time.Duration) (stop func()) {
	tool, ok := findTailwind(root, true, lookPath)
	if !ok {
		if _, err := os.Stat(filepath.Join(root, tailwindInput)); err == nil {
			fmt.Fprintln(stderr, tailwindHint)
		}
		return func() {}
	}
	// Not CommandContext: stopRunningChild stops the whole process group,
	// which npm's child tailwindcss is in too.
	cmd := tool.command(context.Background(), root, stdout, stderr)
	prepareChildCmd(cmd)
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "Tailwind watch: %s: %v\n", tool.name, err)
		return func() {}
	}
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		if err != nil && ctx.Err() == nil {
			fmt.Fprintf(stderr, "Tailwind watch exited: %v\n", err)
		}
		done <- err
	}()
	child := &runningChild{cmd: cmd, done: done}
	return func() { stopRunningChild(child, grace) }
}

func doTailwind(sub, flag string) error {
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	switch sub {
	case "install":
		return installTailwind(context.Background(), root, flag == "--force", os.Stdout)
	case "build":
		if flag == "--watch" || flag == "-w" {
			tool, ok := findTailwind(root, true, exec.LookPath)
			if !ok {
				return errNoTailwind
			}
			return tool.command(context.Background(), root, os.Stdout, os.Stderr).Run()
		}
		ok, err := buildTailwind(context.Background(), root, os.Stdout, os.Stderr, exec.LookPath)
		if !ok {
			return errNoTailwind
		}
		return err
	default:
		return fmt.Errorf("unknown tailwind subcommand %q: use install or build", sub)
	}
}
