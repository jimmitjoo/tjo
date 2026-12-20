package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/core"
)

func TestLoadDeployConfig(t *testing.T) {
	t.Run("reads settings and applies defaults", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, `HOST=deploy@app.example
APP_NAME=myapp
DOMAIN=app.example
# a comment

PORT=9000
`)

		cfg, err := loadDeployConfig(dir)
		if err != nil {
			t.Fatal(err)
		}

		if cfg.Host != "deploy@app.example" || cfg.AppName != "myapp" || cfg.Domain != "app.example" {
			t.Errorf("got %+v", cfg)
		}
		if cfg.Port != 9000 {
			t.Errorf("Port = %d, want 9000", cfg.Port)
		}
		if cfg.Path != "/opt" || cfg.GOARCH != "amd64" {
			t.Errorf("defaults not applied: %+v", cfg)
		}
	})

	t.Run("missing file names the fix", func(t *testing.T) {
		_, err := loadDeployConfig(t.TempDir())
		if err == nil {
			t.Fatal("expected an error")
		}
		// An error that only says something is wrong makes the reader guess.
		if !strings.Contains(err.Error(), "tjo deploy init") {
			t.Errorf("error does not say what to do: %v", err)
		}
	})

	t.Run("required settings are required", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, "APP_NAME=myapp\n")

		if _, err := loadDeployConfig(dir); err == nil || !strings.Contains(err.Error(), "HOST") {
			t.Errorf("err = %v, want one naming HOST", err)
		}
	})

	// An empty or absent PORT must not become 0, which would bind the socket
	// unit to a random port and make the health check fail for a reason that
	// has nothing to do with the app.
	t.Run("empty port falls back rather than becoming zero", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, "HOST=h\nAPP_NAME=a\nPORT=\n")

		cfg, err := loadDeployConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Port != 8080 {
			t.Errorf("Port = %d, want 8080", cfg.Port)
		}
	})
}

func TestDeployInitWritesAUsableConfig(t *testing.T) {
	dir := t.TempDir()

	if err := doDeployInit(dir); err != nil {
		t.Fatal(err)
	}

	// What init writes must be what load accepts; those drifting apart is the
	// obvious way for a generated config file to be wrong.
	cfg, err := loadDeployConfig(dir)
	if err != nil {
		t.Fatalf("the generated deploy.conf does not load: %v", err)
	}
	if cfg.AppName != filepath.Base(dir) {
		t.Errorf("APP_NAME = %q, want the directory name %q", cfg.AppName, filepath.Base(dir))
	}
	if cfg.Port != 8080 || cfg.GOARCH != "amd64" {
		t.Errorf("got %+v", cfg)
	}

	if err := doDeployInit(dir); err == nil {
		t.Error("init overwrote an existing deploy.conf")
	}
}

// The systemd units are what make restarts drop no connections, so the
// properties that matter are asserted rather than eyeballed.
func TestSystemdUnitsUseSocketActivation(t *testing.T) {
	unit := strings.ReplaceAll(systemdUnit, "%[1]s", "myapp")
	unit = strings.ReplaceAll(unit, "%[2]s", "/opt")

	for _, want := range []string{
		// Without Requires the socket unit is not started with the service and
		// the whole mechanism silently does not apply.
		"Requires=myapp.socket",
		"Type=notify",
		"ExecStart=/opt/myapp/current/myapp",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("service unit is missing %q", want)
		}
	}

	socket := strings.ReplaceAll(systemdSocket, "%[1]s", "myapp")
	socket = strings.ReplaceAll(socket, "%[3]d", "8080")
	if !strings.Contains(socket, "ListenStream=8080") {
		t.Errorf("socket unit does not listen on the configured port:\n%s", socket)
	}
}

func write(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "deploy.conf"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestDeployLeavesEmbeddedDirectoriesBehind covers issue #95. Deploy copied
// views and migrations beside the binary because the application read them
// from disk. A project that compiles them in does not need them shipped, and
// one that does not still does, so deploy has to tell the two apart.
func TestDeployLeavesEmbeddedDirectoriesBehind(t *testing.T) {
	project := func(t *testing.T, mainGo string) string {
		dir := t.TempDir()
		for _, d := range []string{"views", "migrations", "public"} {
			if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("PORT=4000\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainGo), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	cases := []struct {
		name   string
		mainGo string
		want   string
	}{
		{"reads from disk", "package main\n", ".env views public migrations"},
		{"embeds both", "package main\n\n//go:embed views all:migrations\nvar files embed.FS\n", ".env public"},
		{"embeds views only", "package main\n\n//go:embed \"views\"\nvar views embed.FS\n", ".env public migrations"},
		// A pattern inside the directory may leave templates out, so the
		// directory still ships. Shipping too much costs bytes; shipping too
		// little costs the site.
		{"embeds part of views", "package main\n\n//go:embed views/*.jet\nvar views embed.FS\n", ".env views public migrations"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := strings.Join(deployExtras(project(t, c.mainGo)), " ")
			if got != c.want {
				t.Errorf("ships %q, want %q", got, c.want)
			}
		})
	}

	// A directive in a test file embeds into the test binary. The one that is
	// deployed still reads the directory from disk.
	t.Run("embeds in a test file only", func(t *testing.T) {
		dir := project(t, "package main\n")
		test := "package main\n\n//go:embed views all:migrations\nvar fixtures embed.FS\n"
		if err := os.WriteFile(filepath.Join(dir, "main_test.go"), []byte(test), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(deployExtras(dir), " "); got != ".env views public migrations" {
			t.Errorf("ships %q, want everything", got)
		}
	})
}

// TestMakeMailCreatesItsFolder: tjo make mail writes into views/mail/ (until
// v0.19.0 into email/, which tjo.New used to create on boot and no longer
// does, issue #95). The first
// fix put the MkdirAll in copyDataToFile and tested that helper, while mail
// goes through copyFileFromTemplate, so the command still failed in every
// project. This runs the command.
func TestMakeMailCreatesItsFolder(t *testing.T) {
	previous := cfg
	cfg = &core.CLIConfig{RootPath: t.TempDir()}
	t.Cleanup(func() { cfg = previous })

	if err := doMake("mail", "Welcome"); err != nil {
		t.Fatalf("tjo make mail in a project without views/mail/: %v", err)
	}
	for _, name := range []string{"welcome.html", "welcome.txt", "layout.html"} {
		if _, err := os.Stat(filepath.Join(cfg.RootPath, "views", "mail", name)); err != nil {
			t.Error(err)
		}
	}

	// Creating the folder must not turn the generator into one that
	// overwrites: a second run still refuses.
	if err := doMake("mail", "Welcome"); err == nil {
		t.Error("a second tjo make mail overwrote the existing template")
	}
}

// TestCopyDataToFileCreatesItsFolder: the other helper generators write
// through, for content that does not come from a template file.
func TestCopyDataToFileCreatesItsFolder(t *testing.T) {
	target := filepath.Join(t.TempDir(), "migrations", "1_sessions.down.sql")
	if err := copyDataToFile([]byte("DROP TABLE sessions;"), target); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatal(err)
	}
}

// TestReleasesShareOneDataDirectory covers the SQLite half of issue #95. A
// project from `tjo new -d sqlite` keeps its database in RootPath/data, and
// the unit's working directory is the release. tjo.New used to create data/
// there, so every deploy started on a new, empty database; now that New
// creates nothing, the application refused to start at all, because no step
// of the deploy made the directory either.
//
// The script runs here as it does on the host, for two releases.
func TestReleasesShareOneDataDirectory(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}

	base := t.TempDir()
	release := func(name string) string {
		dir := filepath.Join(base, "releases", name)
		script := "set -e\n" + releaseDirScript(base, dir)
		if out, err := exec.Command("bash", "-c", script).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return dir
	}

	first := release("1")
	// What tjo.New checks before it opens the database.
	if info, err := os.Stat(filepath.Join(first, "data")); err != nil || !info.IsDir() {
		t.Fatalf("the release has no data directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(first, "data", "app.db"), []byte("rows"), 0o600); err != nil {
		t.Fatal(err)
	}

	second := release("2")
	got, err := os.ReadFile(filepath.Join(second, "data", "app.db"))
	if err != nil || string(got) != "rows" {
		t.Fatalf("the second release does not see the first one's database: %q, %v", got, err)
	}

	// Deploying over an existing release directory must not nest a link
	// inside the shared directory.
	release("2")
	if _, err := os.Lstat(filepath.Join(base, "shared", "data", "data")); err == nil {
		t.Error("a repeated deploy linked shared/data into itself")
	}
}

// TestDockerImageHasTheSQLiteDirectory: the image runs the binary in /root,
// so a project from `tjo new -d sqlite` looks for its database in /root/data.
// tjo.New used to create that directory on boot and no longer does (issue
// #95); the Dockerfile created logs/ and tmp/ only, so the container stopped
// on "SQLite database directory /root/data does not exist".
//
// It has to be made before the chown, or the application's user cannot write
// to it, and it needs a volume, or the database goes with the container.
func TestDockerImageHasTheSQLiteDirectory(t *testing.T) {
	read := func(name string) string {
		data, err := templateFS.ReadFile("templates/docker/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	dockerfile := read("Dockerfile.txt")
	mkdir := strings.Index(dockerfile, "/root/data")
	chown := strings.Index(dockerfile, "chown -R appuser")
	if mkdir < 0 || chown < 0 || mkdir > chown {
		t.Errorf("the Dockerfile does not create /root/data before handing /root to the application's user")
	}

	if !strings.Contains(read("docker-compose.yml.txt"), "app_data:/root/data") {
		t.Errorf("docker-compose.yml mounts no volume at /root/data")
	}
}

// A new project's compose files set nothing tjo ignores: JOB_ENABLE_PERSISTENCE
// has done nothing since v0.15.0, and set it made every start log a warning.
func TestComposeFilesSetNoIgnoredSetting(t *testing.T) {
	for _, name := range []string{"docker-compose.yml.txt", "docker-compose.dev.yml.txt"} {
		data, err := templateFS.ReadFile("templates/docker/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "JOB_ENABLE_PERSISTENCE") {
			t.Errorf("%s sets JOB_ENABLE_PERSISTENCE, which tjo ignores", name)
		}
	}
}
