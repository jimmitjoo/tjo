package main

import (
	"bufio"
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

	"github.com/fatih/color"
	"github.com/jimmitjoo/tjo/core"
	"github.com/mattn/go-isatty"
)

var appUrl string

// Available templates
var validTemplates = map[string]bool{
	"default": true,
	"blog":    true,
	"api":     true,
	"saas":    true,
	"shop":    true,
	"inertia": true,
}

// Available databases
var validDatabases = map[string]struct {
	dbType  string
	host    string
	port    string
	sslMode string
}{
	"postgres": {"postgres", "localhost", "5432", "disable"},
	"mysql":    {"mysql", "localhost", "3306", ""},
	"mariadb":  {"mariadb", "localhost", "3306", ""},
	"sqlite":   {"sqlite", "", "", ""},
}

// isTerminalFile reports whether f is connected to an interactive terminal.
// Pipes, redirected files, and /dev/null all return false so CI, scripts, and
// AI agents never block on interactive prompts.
func isTerminalFile(f *os.File) bool {
	if f == nil {
		return false
	}
	fd := f.Fd()
	return isatty.IsTerminal(fd) || isatty.IsCygwinTerminal(fd)
}

// promptForFrontend asks which frontend starter to scaffold when `tjo new` is
// run interactively without an explicit -t/--template flag (#600).
func promptForFrontend(in io.Reader, out io.Writer) (string, error) {
	fmt.Fprintln(out, "Frontend:")
	fmt.Fprintln(out, "  1) Server-rendered templates + htmx (default, no Node)")
	fmt.Fprintln(out, "  2) Inertia + React + Vite (needs Node)")
	fmt.Fprint(out, "\nEnter choice [1-2] (default 1): ")

	reader := bufio.NewReader(in)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	input := strings.TrimSpace(line)
	if errors.Is(err, io.EOF) && input == "" {
		return "", io.EOF
	}
	switch strings.ToLower(input) {
	case "", "1":
		return "default", nil
	case "2", "inertia":
		return "inertia", nil
	default:
		return "", fmt.Errorf("invalid frontend choice %q: enter 1 or 2", input)
	}
}

func runNewCommand(args []string, isTTY bool, in io.Reader, out io.Writer) error {
	name := projectNameFrom(args)
	if name == "" {
		return errors.New("new requires a project name, e.g. tjo new myapp -d sqlite")
	}
	template, explicit := parseTemplateFlagFrom(args)
	if !explicit && isTTY {
		var err error
		template, err = promptForFrontend(in, out)
		if err != nil {
			return err
		}
	}
	dbType := parseDBFlagFrom(args)
	return doNew(name, template, dbType)
}

func doNew(appName string, template string, dbType string) error {
	appname := strings.ToLower(appName)
	appUrl = appname

	// Validate template
	if !validTemplates[template] {
		return fmt.Errorf("unknown template: %s. Available templates: default, blog, api, saas, shop, inertia", template)
	}

	// Validate database if specified
	if dbType != "" {
		if _, ok := validDatabases[dbType]; !ok {
			return fmt.Errorf("unknown database: %s. Available: postgres, mysql, mariadb, sqlite", dbType)
		}
	}

	// Sanitize the new application name
	if strings.Contains(appname, "/") {
		exploded := strings.SplitAfter(appname, "/")
		appname = exploded[len(exploded)-1]
	}

	// Print creation message
	switch {
	case template != "default" && dbType != "":
		color.Green("Creating new application: %s (template: %s, database: %s)", appname, template, dbType)
	case template != "default":
		color.Green("Creating new application: %s (template: %s)", appname, template)
	case dbType != "":
		color.Green("Creating new application: %s (database: %s)", appname, dbType)
	default:
		color.Green("Creating new application: %s", appname)
	}

	// Write the embedded skeleton application into ./<appname>.
	color.Green("\tExtracting skeleton application...")
	if err := extractSkeleton("./" + appname); err != nil {
		return err
	}

	// Create a ready to go .env file
	color.Green("\tCreating .env file...")
	data, err := templateFS.ReadFile("templates/env.txt")
	if err != nil {
		exitGracefully(err)
	}

	env := string(data)
	env = strings.ReplaceAll(env, "${APP_NAME}", appname)
	env = strings.ReplaceAll(env, "${KEY}", core.RandomString(32))

	// Set database configuration if specified
	if dbType != "" {
		dbConfig := validDatabases[dbType]
		env = strings.ReplaceAll(env, "DATABASE_TYPE=", "DATABASE_TYPE="+dbConfig.dbType)
		env = strings.ReplaceAll(env, "DATABASE_HOST=", "DATABASE_HOST="+dbConfig.host)
		env = strings.ReplaceAll(env, "DATABASE_PORT=", "DATABASE_PORT="+dbConfig.port)
		env = strings.ReplaceAll(env, "DATABASE_NAME=", "DATABASE_NAME="+appname)
		env = strings.ReplaceAll(env, "DATABASE_USER=", "DATABASE_USER="+dbConfig.dbType)
		env = strings.ReplaceAll(env, "DATABASE_SSL_MODE=", "DATABASE_SSL_MODE="+dbConfig.sslMode)
	}

	err = copyDataToFile([]byte(env), "./"+appname+"/.env")
	if err != nil {
		exitGracefully(err)
	}

	// Create a Makefile
	color.Green("\tCreating Makefile...")

	if runtime.GOOS == "windows" {
		source, err := os.Open(fmt.Sprintf("./%s/Makefile.windows", appname))
		if err != nil {
			exitGracefully(err)
		}
		defer source.Close()

		destination, err := os.Create(fmt.Sprintf("./%s/Makefile", appname))
		if err != nil {
			exitGracefully(err)
		}
		defer destination.Close()

		_, err = io.Copy(destination, source)
		if err != nil {
			exitGracefully(err)
		}

	} else {
		source, err := os.Open(fmt.Sprintf("./%s/Makefile.mac", appname))
		if err != nil {
			exitGracefully(err)
		}
		defer source.Close()

		destination, err := os.Create(fmt.Sprintf("./%s/Makefile", appname))
		if err != nil {
			exitGracefully(err)
		}
		defer destination.Close()

		_, err = io.Copy(destination, source)
		if err != nil {
			exitGracefully(err)
		}
	}

	os.Remove(fmt.Sprintf("./%s/Makefile.windows", appname))
	os.Remove(fmt.Sprintf("./%s/Makefile.mac", appname))

	// Update the go.mod file
	color.Green("\tCreating go.mod file...")
	os.Remove(fmt.Sprintf("./%s/go.mod", appname))

	data, err = templateFS.ReadFile("templates/go.mod.txt")
	if err != nil {
		exitGracefully(err)
	}

	gomod := string(data)
	gomod = strings.ReplaceAll(gomod, "${APP_NAME}", appname)

	err = copyDataToFile([]byte(gomod), "./"+appname+"/go.mod")
	if err != nil {
		exitGracefully(err)
	}

	// Update the existing .go files with correct name/imports
	color.Green("\tUpdating source files...")

	// Save current working directory to restore later
	originalWd, err := os.Getwd()
	if err != nil {
		return err
	}

	err = os.Chdir("./" + appname)
	if err != nil {
		return err
	}
	defer os.Chdir(originalWd) // Restore working directory when function returns

	updateSource()

	// Apply starter template if not default
	if template != "default" {
		color.Green("\tApplying %s template...", template)
		// Set DATABASE_TYPE env var for migration file selection
		if dbType != "" {
			os.Setenv("DATABASE_TYPE", validDatabases[dbType].dbType)
		}
		err = applyStarterTemplate(template, appname)
		if err != nil {
			return err
		}
	}

	// Write AGENTS.md and a one-line CLAUDE.md pointing to it (#391).
	color.Green("\tCreating AGENTS.md and CLAUDE.md...")
	if err := writeAgentFiles(appname, template); err != nil {
		return err
	}

	// Run go mod tidy.
	//
	// Run, not Start: Start returns as soon as the process is spawned, so the
	// exit status was discarded and the success banner below printed over a
	// scaffold that had failed. It also meant the CLI could exit before tidy
	// finished writing go.sum, leaving the first build to fail on a truncated
	// file. Its output goes to the terminal so a failure says what went wrong.
	color.Green("\tRunning go mod tidy...")
	if err := runGoModTidy(appname); err != nil {
		return err
	}

	color.Green("\tDone building " + appname + "!")
	color.Green("\tGo build something great!")

	return nil
}

// runGoModTidy runs `go mod tidy` inside the scaffolded project. Tests may
// replace it to exercise doNew without contacting the Go module proxy (for
// example during `make release` before a new version tag is published).
var runGoModTidy = func(appname string) error {
	cmd := exec.Command("go", "mod", "tidy")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go mod tidy failed in %s: %w", appname, err)
	}
	return nil
}

// writeAgentFiles writes AGENTS.md (with the pinned Tjo version and any
// starter-specific layout section) and a one-line CLAUDE.md pointing to it,
// in the current working directory of the newly created application (#391).
func writeAgentFiles(appname, template string) error {
	tjoVersion, err := pinnedFrameworkVersion()
	if err != nil {
		return err
	}

	agentsData, err := templateFS.ReadFile("templates/AGENTS.md.txt")
	if err != nil {
		return err
	}
	claudeData, err := templateFS.ReadFile("templates/CLAUDE.md.txt")
	if err != nil {
		return err
	}

	starterSection := ""
	if template != "default" {
		if sec, err := templateFS.ReadFile("templates/starters/" + template + "/agents.inject.txt"); err == nil {
			trimmed := strings.TrimSpace(string(sec))
			if trimmed != "" {
				starterSection = "\n" + trimmed + "\n"
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	content := string(agentsData)
	content = strings.ReplaceAll(content, "${APP_NAME}", appname)
	content = strings.ReplaceAll(content, "${TJO_VERSION}", tjoVersion)
	content = strings.ReplaceAll(content, "${TEMPLATE}", template)
	content = strings.ReplaceAll(content, "${STARTER_SECTION}", starterSection)

	if err := os.WriteFile("AGENTS.md", []byte(content), 0o644); err != nil {
		return err
	}
	return os.WriteFile("CLAUDE.md", claudeData, 0o644)
}

// applyStarterTemplate copies starter template files into the project
func applyStarterTemplate(template, appname string) error {
	templateDir := "templates/starters/" + template

	// First, check if there's a models.inject.txt file and inject models
	if err := injectModels(templateDir); err != nil {
		color.Yellow("\t  Warning: Could not inject models: %v", err)
	}
	if err := injectEnv(templateDir, appname); err != nil {
		return err
	}
	if err := injectGitignore(templateDir); err != nil {
		return err
	}

	// WalkDir visits names in lexical order. Give each migration one version
	// in that order so its up and down files are paired by golang-migrate.
	baseVersion := time.Now().UnixMicro()
	versions := make(map[string]int64)

	if err := fs.WalkDir(templateFS, templateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		// Skip the root directory
		if path == templateDir {
			return nil
		}

		// Skip special injection files
		if strings.HasSuffix(path, ".inject.txt") {
			return nil
		}

		// Calculate relative path from template dir
		relPath := strings.TrimPrefix(path, templateDir+"/")
		targetPath := relPath

		// Convert .go.txt back to .go
		if strings.HasSuffix(targetPath, ".go.txt") {
			targetPath = strings.TrimSuffix(targetPath, ".txt")
		}

		// Handle migration files - filter by db type and add timestamp prefix
		if strings.Contains(relPath, "migrations/") && strings.HasSuffix(targetPath, ".sql") {
			migrationName := filepath.Base(targetPath)

			// Check if this migration matches the configured database type
			// Migration files are named like: create_posts_table.postgres.up.sql
			parts := strings.Split(migrationName, ".")
			if len(parts) >= 4 {
				// parts: [create_posts_table, postgres, up, sql]
				dbType := parts[len(parts)-3] // postgres or mysql

				// Get configured database type from .env (if available)
				configuredDBType := os.Getenv("DATABASE_TYPE")
				if configuredDBType == "" {
					configuredDBType = "postgres" // default
				}

				// Skip if database type doesn't match
				isPostgres := (configuredDBType == "postgres" || configuredDBType == "postgresql" || configuredDBType == "pgx")
				isMySQL := (configuredDBType == "mysql" || configuredDBType == "mariadb")
				isSQLite := (configuredDBType == "sqlite" || configuredDBType == "sqlite3")

				if dbType == "postgres" && !isPostgres {
					return nil // skip this file
				}
				if dbType == "mysql" && !isMySQL {
					return nil // skip this file
				}
				if dbType == "sqlite" && !isSQLite {
					return nil // skip this file
				}

				// Remove db type from filename: create_posts_table.postgres.up.sql -> create_posts_table.up.sql
				newParts := append(parts[:len(parts)-3], parts[len(parts)-2:]...)
				migrationName = strings.Join(newParts, ".")
			}

			stem := strings.TrimSuffix(strings.TrimSuffix(migrationName, ".up.sql"), ".down.sql")
			version, ok := versions[stem]
			if !ok {
				version = baseVersion + int64(len(versions))
				versions[stem] = version
			}
			targetPath = fmt.Sprintf("migrations/%d_%s", version, migrationName)
		}

		if d.IsDir() {
			// Create directory
			return os.MkdirAll(targetPath, 0755)
		}

		// Read template file
		data, err := templateFS.ReadFile(path)
		if err != nil {
			return err
		}

		// Replace placeholders
		content := string(data)
		content = strings.ReplaceAll(content, "${APP_NAME}", appname)
		content = strings.ReplaceAll(content, "{{.ProjectName}}", appname)

		// Ensure parent directory exists
		parentDir := filepath.Dir(targetPath)
		if parentDir != "." {
			if err := os.MkdirAll(parentDir, 0755); err != nil {
				return err
			}
		}

		// Write file (overwrite if exists)
		return os.WriteFile(targetPath, []byte(content), 0644)
	}); err != nil {
		return err
	}

	// A starter that sends mail registers the email module, as make auth
	// does: the core sends none without it (#97).
	if startersWithMail[template] {
		raw, err := os.ReadFile("bootstrap.go")
		if errors.Is(err, fs.ErrNotExist) {
			color.Yellow("\t  Warning: no bootstrap.go, so the email module was not registered; pass email.NewModule() to app.New")
			return nil
		}
		if err != nil {
			return err
		}
		out, err := registerEmailModule(raw)
		if err != nil {
			return err
		}
		return os.WriteFile("bootstrap.go", out, 0644)
	}
	return nil
}

// startersWithMail are the starters whose code sends mail: the shop's
// receipts.
var startersWithMail = map[string]bool{"shop": true}

// injectEnv appends the variables in a starter's env.inject.txt to .env,
// each with the comment lines directly above it, unless .env already sets
// the variable, and the same to .env.example when the project has one. A
// variable is never written twice: godotenv keeps the last of two, so a
// second copy appended below would silently undo an edit made to the first.
func injectEnv(templateDir, appname string) error {
	data, err := templateFS.ReadFile(templateDir + "/env.inject.txt")
	if err != nil {
		// No inject file, that's OK
		return nil
	}
	lines := strings.ReplaceAll(string(data), "${APP_NAME}", appname)
	if err := injectEnvFile(".env", lines); err != nil {
		return fmt.Errorf("the %s starter adds variables to .env, which could not be read: %w", filepath.Base(templateDir), err)
	}
	if err := injectEnvFile(".env.example", lines); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// injectEnvFile appends the variables of inject that file does not set.
func injectEnvFile(file, inject string) error {
	existing, err := os.ReadFile(file)
	if err != nil {
		return err
	}

	has := map[string]bool{}
	for _, line := range strings.Split(string(existing), "\n") {
		key, _, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.HasPrefix(key, "#") {
			continue
		}
		// godotenv also reads "export KEY=value".
		if rest, found := strings.CutPrefix(key, "export"); found && strings.TrimLeft(rest, " \t") != rest {
			key = rest
		}
		has[strings.TrimSpace(key)] = true
	}

	var add, comments []string
	for _, line := range strings.Split(inject, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			comments = nil
		case strings.HasPrefix(trimmed, "#"):
			comments = append(comments, line)
		default:
			key, _, _ := strings.Cut(trimmed, "=")
			if key = strings.TrimSpace(key); !has[key] {
				if len(add) > 0 && len(comments) > 0 {
					add = append(add, "")
				}
				add = append(add, comments...)
				add = append(add, line)
				has[key] = true
			}
			comments = nil
		}
	}
	if len(add) == 0 {
		return nil
	}
	return os.WriteFile(file, []byte(appendBlock(string(existing), add)), 0o600)
}

// appendBlock adds lines to the end of a file's text, after a blank line
// unless the file is empty.
func appendBlock(existing string, lines []string) string {
	out := ""
	if strings.TrimSpace(existing) != "" {
		out = existing
		if !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		out += "\n"
	}
	return out + strings.Join(lines, "\n") + "\n"
}

// injectGitignore appends the lines of a starter's gitignore.inject.txt that
// the project's .gitignore does not have yet. A project without a .gitignore
// is left without one.
func injectGitignore(templateDir string) error {
	data, err := templateFS.ReadFile(templateDir + "/gitignore.inject.txt")
	if err != nil {
		return nil
	}
	existing, err := os.ReadFile(".gitignore")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	has := map[string]bool{}
	for _, line := range strings.Split(string(existing), "\n") {
		has[strings.TrimSpace(line)] = true
	}
	var add []string
	patterns := 0
	for _, line := range strings.Split(string(data), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" && !has[trimmed] {
			add = append(add, line)
			has[trimmed] = true
			if !strings.HasPrefix(trimmed, "#") {
				patterns++
			}
		}
	}
	// A comment alone, its pattern already there, is not worth adding.
	if patterns == 0 {
		return nil
	}
	return os.WriteFile(".gitignore", []byte(appendBlock(string(existing), add)), 0o644)
}

// injectModels reads models.inject.txt and adds models to models.go
func injectModels(templateDir string) error {
	injectFile := templateDir + "/models.inject.txt"

	data, err := templateFS.ReadFile(injectFile)
	if err != nil {
		// No inject file, that's OK
		return nil
	}

	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) == 0 {
		return nil
	}

	// Read models.go
	modelsPath := "data/models.go"
	modelsContent, err := os.ReadFile(modelsPath)
	if err != nil {
		return fmt.Errorf("could not read models.go: %w", err)
	}

	// Inject each model
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		parts := strings.Fields(line)
		if len(parts) != 2 {
			continue
		}

		modelPlural := parts[0]   // e.g., "Posts"
		modelSingular := parts[1] // e.g., "Post"

		// Check if already exists
		if strings.Contains(string(modelsContent), modelPlural+" "+modelSingular) {
			continue
		}

		// Add to Models struct
		modelsContent = []byte(strings.Replace(
			string(modelsContent),
			"type Models struct {",
			"type Models struct {\n\t"+modelPlural+" "+modelSingular,
			1,
		))

		// Add to return statement
		modelsContent = []byte(strings.Replace(
			string(modelsContent),
			"return Models{",
			"return Models{\n\t\t"+modelPlural+": "+modelSingular+"{db: db},",
			1,
		))
	}

	// Write back
	return os.WriteFile(modelsPath, modelsContent, 0644)
}
