package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/core"
)

// sqliteMigrationProject is a project with three migrations on a SQLite
// database, the CLI's config pointing at it, and a reader of its version.
func sqliteMigrationProject(t *testing.T) (dbPath string, version func() string) {
	t.Helper()
	dir := t.TempDir()
	migDir := filepath.Join(dir, "migrations")
	if err := os.MkdirAll(migDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct{ num, table string }{{"000001", "alpha"}, {"000002", "beta"}, {"000003", "gamma"}} {
		if err := os.WriteFile(filepath.Join(migDir, m.num+"_create_"+m.table+".up.sql"), []byte("CREATE TABLE "+m.table+" (id INTEGER PRIMARY KEY);\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(migDir, m.num+"_create_"+m.table+".down.sql"), []byte("DROP TABLE "+m.table+";\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dbPath = filepath.Join(dir, "test.db")
	t.Setenv("DATABASE_TYPE", "sqlite")
	t.Setenv("DATABASE_NAME", dbPath)
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	origCfg := cfg
	t.Cleanup(func() { cfg = origCfg })
	loaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg = &core.CLIConfig{RootPath: dir, DBType: "sqlite", Config: loaded}

	version = func() string {
		t.Helper()
		if _, err := os.Stat(dbPath); err != nil {
			return "no database"
		}
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var v int64
		var dirty bool
		if err := db.QueryRow(`SELECT version, dirty FROM schema_migrations`).Scan(&v, &dirty); err != nil {
			return "none: " + err.Error()
		}
		if dirty {
			return "dirty"
		}
		return string(rune('0' + v))
	}
	return dbPath, version
}

// captureMigrateOut has the dry runs print to a buffer.
func captureMigrateOut(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	orig := migrateOut
	migrateOut = &out
	t.Cleanup(func() { migrateOut = orig })
	return &out
}

func exitCodeOf(err error) int {
	var coded exitCodeError
	if errors.As(err, &coded) {
		return coded.code
	}
	if err != nil {
		return 1
	}
	return 0
}

// tjo migrate up --dry-run lists the two pending migrations with their SQL,
// exits 3, and changes nothing; with nothing pending it exits 0; down and
// reset plan as their runs would; status says what is applied (#402).
func TestMigrateDryRunAndStatus(t *testing.T) {
	_, version := sqliteMigrationProject(t)
	out := captureMigrateOut(t)

	if err := doMigrate("up", "1"); err != nil {
		t.Fatal(err)
	}
	if v := version(); v != "1" {
		t.Fatalf("after up 1 the version is %s", v)
	}

	err := doMigrate("up", "--dry-run")
	if code := exitCodeOf(err); code != exitMigrationsPending {
		t.Fatalf("up --dry-run with two pending: exit %d (%v), want %d", code, err, exitMigrationsPending)
	}
	got := out.String()
	for _, want := range []string{"2 migration(s) would run", "-- 2_create_beta.up.sql\nCREATE TABLE beta", "-- 3_create_gamma.up.sql\nCREATE TABLE gamma"} {
		if !strings.Contains(got, want) {
			t.Errorf("up --dry-run does not say %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "alpha") || strings.Index(got, "beta") > strings.Index(got, "gamma") {
		t.Errorf("up --dry-run lists the applied one, or out of order:\n%s", got)
	}
	if v := version(); v != "1" {
		t.Fatalf("a dry run moved the version to %s", v)
	}

	out.Reset()
	if code := exitCodeOf(doMigrate("up", "1", "--dry-run")); code != exitMigrationsPending || strings.Contains(out.String(), "gamma") {
		t.Errorf("up 1 --dry-run: exit %d, want only beta:\n%s", code, out.String())
	}

	out.Reset()
	if code := exitCodeOf(doMigrate("down", "--dry-run")); code != exitMigrationsPending || !strings.Contains(out.String(), "-- 1_create_alpha.down.sql\nDROP TABLE alpha") {
		t.Errorf("down --dry-run: exit %d, want alpha's down:\n%s", code, out.String())
	}

	out.Reset()
	if code := exitCodeOf(doMigrate("reset", "--dry-run")); code != exitMigrationsPending {
		t.Errorf("reset --dry-run: exit %d", code)
	}
	reset := out.String()
	if !strings.Contains(reset, "4 migration(s) would run") || strings.Index(reset, "alpha.down") > strings.Index(reset, "alpha.up") {
		t.Errorf("reset --dry-run is not alpha's down, then every up:\n%s", reset)
	}

	out.Reset()
	if err := doMigrate("status", ""); err != nil {
		t.Fatal(err)
	}
	status := out.String()
	for _, want := range []string{"Version: 1\n", "applied  1_create_alpha", "pending  2_create_beta", "pending  3_create_gamma"} {
		if !strings.Contains(status, want) {
			t.Errorf("status does not say %q:\n%s", want, status)
		}
	}

	if err := doMigrate("up", ""); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := doMigrate("up", "--dry-run"); err != nil || !strings.Contains(out.String(), "Nothing to migrate.") {
		t.Errorf("up --dry-run with nothing pending: %v, %q; want exit 0", err, out.String())
	}
	if v := version(); v != "3" {
		t.Errorf("version %s, want 3", v)
	}

	// Down without a number is one step, as the run is.
	out.Reset()
	if code := exitCodeOf(doMigrate("down", "--dry-run")); code != exitMigrationsPending || !strings.Contains(out.String(), "1 migration(s) would run") || !strings.Contains(out.String(), "3_create_gamma.down.sql") {
		t.Errorf("down --dry-run at the last version: exit %d, want gamma only:\n%s", code, out.String())
	}
	out.Reset()
	if code := exitCodeOf(doMigrate("down", "all", "--dry-run")); code != exitMigrationsPending || !strings.Contains(out.String(), "3 migration(s) would run") {
		t.Errorf("down all --dry-run: exit %d, want all three:\n%s", code, out.String())
	}
}

// "tjo migrate --dry-run", with no subcommand, is up's dry run, as
// "tjo migrate" is up: not the help and exit 0, which a pipeline reads as
// nothing to run.
func TestMigrateDryRunWithoutASubcommandIsUp(t *testing.T) {
	_, version := sqliteMigrationProject(t)
	out := captureMigrateOut(t)
	if code := exitCodeOf(doMigrate("--dry-run")); code != exitMigrationsPending || !strings.Contains(out.String(), "3 migration(s) would run") {
		t.Errorf("migrate --dry-run: exit %d, want 3 and all three planned:\n%s", code, out.String())
	}
	if v := version(); v != "no database" {
		t.Errorf("a dry run touched the database: %s", v)
	}
	if code := exitCodeOf(doMigrate("upp", "--dry-run")); code != 1 {
		t.Errorf("a misspelt subcommand with --dry-run: exit %d, want 1, not 0 (nothing to run)", code)
	}
	for _, args := range [][]string{{"--dry-run"}, {"up", "--dry-run"}, {"down", "2", "--dry-run"}, {"status"}} {
		if !migrateReports(args) {
			t.Errorf("migrate %v would end with \"Migrations completed\"", args)
		}
	}
	for _, args := range [][]string{{}, {"up"}, {"down", "all"}} {
		if migrateReports(args) {
			t.Errorf("migrate %v would not say it completed", args)
		}
	}
}

// A dirty database is reported as dirty, with exit 4, not as pending.
func TestMigrateDryRunReportsADirtyDatabase(t *testing.T) {
	dbPath, version := sqliteMigrationProject(t)
	out := captureMigrateOut(t)
	if err := doMigrate("up", "1"); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE schema_migrations SET dirty = TRUE`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	err = doMigrate("up", "--dry-run")
	if code := exitCodeOf(err); code != exitMigrationsDirty {
		t.Fatalf("exit %d (%v), want %d", code, err, exitMigrationsDirty)
	}
	if got := out.String(); !strings.Contains(got, "dirty at version 1") || strings.Contains(got, "would run") {
		t.Errorf("a dirty database is not said as dirty, or planned:\n%s", got)
	}
	out.Reset()
	if err := doMigrate("status", ""); err != nil || !strings.Contains(out.String(), "Version: 1 (dirty") {
		t.Errorf("status of a dirty database: %v\n%s", err, out.String())
	}
	if v := version(); v != "dirty" {
		t.Errorf("version %s", v)
	}
}

// The exit codes reach the shell, and without "Error:".
func TestMigrateDryRunExitCodeReachesTheShell(t *testing.T) {
	var got []int
	orig := exitCode
	exitCode = func(code int) { got = append(got, code) }
	t.Cleanup(func() { exitCode = orig })
	exitGracefully(exitCodeError{exitMigrationsPending, "migrations would run"})
	exitGracefully(exitCodeError{exitMigrationsDirty, "the database is dirty"})
	if len(got) != 2 || got[0] != 3 || got[1] != 4 {
		t.Errorf("exit codes %v, want [3 4]", got)
	}
}

// The MCP migration tools take dry_run and change nothing with it, and
// tjo_migrate_status says where the database is.
func TestMCPMigrationDryRunAndStatus(t *testing.T) {
	_, version := sqliteMigrationProject(t)
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	srv := mcp.NewServer(&mcp.Implementation{Name: "tjo", Version: "test"}, nil)
	registerTools(srv)
	ss, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	call := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var b strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				b.WriteString(tc.Text)
			}
		}
		return b.String(), res.IsError
	}

	text, isErr := call("tjo_run_migrations", map[string]any{"steps": 2, "dry_run": true})
	if isErr || !strings.Contains(text, "1_create_alpha.up.sql") || !strings.Contains(text, "2_create_beta.up.sql") || strings.Contains(text, "gamma") {
		t.Errorf("tjo_run_migrations dry_run steps=2: error %v\n%s", isErr, text)
	}
	if v := version(); v != "no database" {
		t.Fatalf("a dry run touched the database: %s", v)
	}
	if _, isErr := call("tjo_run_migrations", map[string]any{"steps": 2}); isErr {
		t.Fatal("tjo_run_migrations steps=2 failed")
	}
	text, isErr = call("tjo_rollback", map[string]any{"dry_run": true})
	if isErr || !strings.Contains(text, "2_create_beta.down.sql") || strings.Contains(text, "alpha") {
		t.Errorf("tjo_rollback dry_run: error %v\n%s", isErr, text)
	}
	text, isErr = call("tjo_migrate_status", map[string]any{})
	if isErr || !strings.Contains(text, "Version: 2") || !strings.Contains(text, "pending  3_create_gamma") {
		t.Errorf("tjo_migrate_status: error %v\n%s", isErr, text)
	}
	if v := version(); v != "2" {
		t.Errorf("version %s, want 2", v)
	}
}
