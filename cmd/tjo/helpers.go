package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fatih/color"
	"github.com/jimmitjoo/tjo/core"
	"github.com/joho/godotenv"
)

func setup(arg1, arg2 string) {
	if arg1 != "new" && arg1 != "version" && arg1 != "help" && arg1 != "run" && arg1 != "doctor" && arg1 != "tailwind" && arg1 != "upgrade" && !(arg1 == "make" && arg2 == "ts") {
		err := godotenv.Load()
		if err != nil {
			exitGracefully(err)
		}

		// Load CLI configuration using the core package
		cfg, err = core.LoadCLIConfig()
		if err != nil {
			exitGracefully(err)
		}

		// Set appUrl from go.mod for template replacement
		appUrl = getModuleName()
	}
}

func getModuleName() string {
	data, err := os.ReadFile("go.mod")
	if err != nil {
		return ""
	}
	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "module ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "module "))
		}
	}
	return ""
}

func getDSN() string {
	dbType := cfg.DBType
	if dbType == "pgx" {
		dbType = "postgres"
	}

	if dbType == "postgres" || dbType == "postgresql" {
		var dsn string
		if os.Getenv("DATABASE_PASS") != "" {
			dsn = fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=%s&timezone=UTC&connect_timeout=5",
				os.Getenv("DATABASE_USER"),
				os.Getenv("DATABASE_PASS"),
				os.Getenv("DATABASE_HOST"),
				os.Getenv("DATABASE_PORT"),
				os.Getenv("DATABASE_NAME"),
				os.Getenv("DATABASE_SSL_MODE"))
		} else {
			dsn = fmt.Sprintf("postgres://%s@%s:%s/%s?sslmode=%s&timezone=UTC&connect_timeout=5",
				os.Getenv("DATABASE_USER"),
				os.Getenv("DATABASE_HOST"),
				os.Getenv("DATABASE_PORT"),
				os.Getenv("DATABASE_NAME"),
				os.Getenv("DATABASE_SSL_MODE"))
		}

		return dsn
	}

	if dbType == "sqlite" || dbType == "sqlite3" {
		// golang-migrate needs a scheme. Without one this fell through to the
		// MySQL branch below and failed with "default addr for network ...
		// unknown", so `tjo make auth` and `tjo migrate` were unusable on a
		// database `tjo new -d sqlite` sets up for you.
		//
		// The scheme is sqlite:// rather than sqlite3://, because the migrate
		// driver moved with the SQL driver: database/sqlite3 is mattn and drags
		// cgo back in through the side door, database/sqlite is modernc. Both
		// spellings are still accepted as a configured DB type.
		// Keep in step with driver.go's withBusyTimeout (cmd/tjo cannot import
		// the unexported helper). Leave foreign_keys OFF on migration
		// connections so SQLite table rebuilds (DROP TABLE + RENAME) do not
		// cascade-delete child rows; OpenDB enforces foreign_keys(1) for the app.
		dsn := cfg.Config.Database.DSN(cfg.RootPath)
		if !strings.Contains(dsn, "busy_timeout") {
			sep := "?"
			if strings.Contains(dsn, "?") {
				sep = "&"
			}
			dsn += sep + "_pragma=busy_timeout(5000)"
		}
		return "sqlite://" + dsn
	}

	// Build MySQL DSN from config
	return "mysql://" + cfg.Config.Database.DSN(cfg.RootPath)
}

func helpText() string {
	var b strings.Builder
	b.WriteString(`Available commands:

	help                         - show this help
	version                      - show Tjo version
	new <name>                   - create a new Tjo project
	  -t, --template <name>      - use starter template (default, blog, api, saas, shop, inertia)
	  -d, --db <type>            - configure database (postgres, mysql, mariadb, sqlite)
	run                          - run the application
	run --watch (-w)             - run with built-in hot-reload watcher
	tailwind install [--force]   - download the pinned Tailwind binary to ./bin, checksum verified
	tailwind build [--watch]     - build public/css/styles.css (./bin, PATH, then npm)
	mcp                          - start MCP server for AI assistants
	doctor                       - check the application for common mistakes
	upgrade [--to <ver>] [--dry-run] - guided upgrade of framework, CLI and mechanical rewrites
	migrate, migrate up [n|all]  - runs all migrations up (or n steps)
	migrate down [n]             - runs the last migration down (or n steps)
	migrate down all             - rolls back all migrations
	migrate reset                - drops all tables and migrates them back up
	migrate status               - the database's version, and every migration applied or pending
	migrate up|down|reset --dry-run - prints the migrations that would run, with their SQL, and
	                               changes nothing: exit 0 nothing to run, 3 something would, 4 dirty
`)
	for _, cmd := range makeCommands() {
		usage := "make " + cmd.name
		if cmd.args != "" {
			usage += " " + cmd.args
		}
		fmt.Fprintf(&b, "\t%-28s - %s\n", usage, cmd.help)
	}
	b.WriteString(`	deploy init                  - write deploy.conf
	deploy                       - build, ship and restart over SSH (no Docker)

Examples:
	tjo new myapp
	tjo new myapp -d postgres
	tjo new myapp -t blog -d mysql
	tjo new myapp --template=saas --db=postgres

	tjo deploy init
	tjo deploy
	`)
	return b.String()
}

func showHelp() {
	color.Yellow("%s", helpText())
}

func isBinaryAsset(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".webp", ".ico", ".jpg", ".jpeg", ".gif", ".woff", ".woff2":
		return true
	default:
		return false
	}
}

func updateSourceFiles(path string, fi os.FileInfo, err error) error {
	if err != nil {
		return err
	}

	if fi.IsDir() || isBinaryAsset(path) {
		return nil
	}

	if filepath.Ext(path) == ".go" {
		color.Yellow("Updating %s", path)
	}

	read, err := os.ReadFile(path)
	if err != nil {
		exitGracefully(err)
	}

	newContents := string(read)
	if !strings.Contains(newContents, "myapp") {
		return nil
	}
	newContents = strings.ReplaceAll(newContents, "myapp", appUrl)

	err = os.WriteFile(path, []byte(newContents), 0644)
	if err != nil {
		exitGracefully(err)
	}

	return nil
}

func updateSource() {
	err := filepath.Walk(".", updateSourceFiles)
	if err != nil {
		exitGracefully(err)
	}

	color.Green("Source updated successfully!")
}
