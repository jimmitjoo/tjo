package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/jimmitjoo/tjo/core"
)

// migrateOut is where status and dry runs print; tests read it.
var migrateOut io.Writer = os.Stdout

// Exit codes of a dry run, for a pipeline to tell apart (#402): nothing
// would run is 0, and any error is 1.
const (
	exitMigrationsPending = 3 // a migration would run: stop here for approval
	exitMigrationsDirty   = 4 // a migration failed part way: it needs force
)

// exitCodeError ends the CLI with its code and without "Error:": what it
// says has been printed, and stdout stays the plan.
type exitCodeError struct {
	code int
	msg  string
}

func (e exitCodeError) Error() string { return e.msg }

// doMigrate runs tjo migrate's subcommands. rest is the arguments after
// the subcommand: a number of steps or "all", and --dry-run.
//
// Ctrl-C or SIGTERM stops a migration between two migration files rather
// than in the middle of the sequence (#178).
func doMigrate(arg2 string, rest ...string) error {
	dsn := getDSN()
	rootPath := getRootPath()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// "tjo migrate --dry-run" is up's dry run, as "tjo migrate" is up: a
	// flag in the subcommand's place must not fall through to the help and
	// exit 0, which a pipeline reads as nothing to run.
	if strings.HasPrefix(arg2, "-") {
		rest = append([]string{arg2}, rest...)
		arg2 = "up"
	}

	dryRun := false
	arg3 := ""
	for _, a := range rest {
		switch {
		case a == "--dry-run":
			dryRun = true
		case a == "":
		case arg3 == "":
			arg3 = a
		default:
			return fmt.Errorf("migrate %s: unexpected argument %q", arg2, a)
		}
	}

	switch arg2 {
	case "status":
		state, err := core.ReadMigrationState(ctx, rootPath, dsn)
		if err != nil {
			return err
		}
		writeMigrationStatus(migrateOut, state)
		return nil
	case "up":
		steps := 0
		if arg3 != "" && arg3 != "all" {
			n, err := parseMigrationSteps(arg3)
			if err != nil {
				return err
			}
			steps = n
		}
		if dryRun {
			return dryRunMigrations(rootPath, dsn, "up", steps)
		}
		if steps == 0 {
			return core.MigrateUp(ctx, rootPath, dsn)
		}
		return core.MigrateSteps(ctx, steps, rootPath, dsn)
	case "down":
		steps := 1
		if arg3 == "all" {
			steps = 0
		} else if arg3 != "" {
			n, err := parseMigrationSteps(arg3)
			if err != nil {
				return err
			}
			steps = n
		}
		if dryRun {
			return dryRunMigrations(rootPath, dsn, "down", steps)
		}
		if steps == 0 {
			return core.MigrateDownAll(ctx, rootPath, dsn)
		}
		return core.MigrateSteps(ctx, -steps, rootPath, dsn)
	case "reset":
		if dryRun {
			return dryRunMigrations(rootPath, dsn, "reset", 0)
		}
		if err := core.MigrateDownAll(ctx, rootPath, dsn); err != nil {
			return err
		}
		return core.MigrateUp(ctx, rootPath, dsn)
	default:
		showHelp()
		if dryRun {
			// Exit 0 would tell a pipeline nothing is to run.
			return fmt.Errorf("migrate: unknown subcommand %q for --dry-run: use up, down or reset", arg2)
		}
	}
	return nil
}

// dryRunMigrations prints what tjo migrate would run and changes nothing.
func dryRunMigrations(rootPath, dsn, direction string, steps int) error {
	text, code, err := migrationPlanText(rootPath, dsn, direction, steps)
	if err != nil {
		return err
	}
	fmt.Fprint(migrateOut, text)
	switch code {
	case exitMigrationsPending:
		return exitCodeError{code, "migrations would run"}
	case exitMigrationsDirty:
		return exitCodeError{code, "the database is dirty"}
	}
	return nil
}

// migrationPlanText is a dry run's report and exit code: 0 when nothing
// would run, exitMigrationsPending when something would, and
// exitMigrationsDirty when the database is dirty, which no run fixes.
// For "reset" it is every down, newest first, then every up.
func migrationPlanText(rootPath, dsn, direction string, steps int) (string, int, error) {
	state, err := core.ReadMigrationState(context.Background(), rootPath, dsn)
	if err != nil {
		return "", 1, err
	}
	var b strings.Builder
	if state.Dirty {
		fmt.Fprintf(&b, "The database is dirty at version %d: a migration failed part way. Fix the schema by hand, then run tjo migrate with force; nothing is planned.\n", state.Version)
		return b.String(), exitMigrationsDirty, nil
	}

	type step struct {
		down bool
		m    core.Migration
	}
	var plan []step
	if direction == "down" || direction == "reset" {
		downs, err := state.Plan("down", steps)
		if err != nil {
			return "", 1, err
		}
		for _, m := range downs {
			plan = append(plan, step{true, m})
		}
	}
	if direction == "up" || direction == "reset" {
		if direction == "reset" {
			// After every down, every up runs again.
			state = core.MigrationState{Files: state.Files}
			for i := range state.Files {
				state.Files[i].Applied = false
			}
		}
		ups, err := state.Plan("up", steps)
		if err != nil {
			return "", 1, err
		}
		for _, m := range ups {
			plan = append(plan, step{false, m})
		}
	}

	if len(plan) == 0 {
		b.WriteString("Nothing to migrate.\n")
		return b.String(), 0, nil
	}
	fmt.Fprintf(&b, "Dry run: %d migration(s) would run, nothing was changed.\n", len(plan))
	for _, s := range plan {
		file, sql := s.m.UpFile(), s.m.Up
		if s.down {
			file, sql = s.m.DownFile(), s.m.Down
		}
		fmt.Fprintf(&b, "\n-- %s\n%s", file, sql)
		if !strings.HasSuffix(sql, "\n") {
			b.WriteString("\n")
		}
	}
	return b.String(), exitMigrationsPending, nil
}

// writeMigrationStatus prints the database's version and every migration,
// applied or pending.
func writeMigrationStatus(w io.Writer, state core.MigrationState) {
	switch {
	case !state.HasVersion:
		fmt.Fprintln(w, "Version: none (no migration has been applied)")
	case state.Dirty:
		fmt.Fprintf(w, "Version: %d (dirty: a migration failed part way and needs force)\n", state.Version)
	default:
		fmt.Fprintf(w, "Version: %d\n", state.Version)
	}
	if len(state.Files) == 0 {
		fmt.Fprintln(w, "No migrations in migrations/.")
		return
	}
	for _, m := range state.Files {
		mark := "pending"
		if m.Applied {
			mark = "applied"
		}
		fmt.Fprintf(w, "%-8s %d_%s\n", mark, m.Version, m.Name)
	}
}

// migrateReports reports whether tjo migrate with these arguments (those
// after "migrate") only reports, as status and dry runs do, so the CLI does
// not end it with "Migrations completed".
func migrateReports(args []string) bool {
	return (len(args) > 0 && args[0] == "status") || slices.Contains(args, "--dry-run")
}

func parseMigrationSteps(raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid migration steps %q: must be a positive integer", raw)
	}
	return n, nil
}
