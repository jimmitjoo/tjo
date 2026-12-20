package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"sort"
	"strings"

	"github.com/golang-migrate/migrate/v4/source"
)

// Migration is one migration file pair, as golang-migrate numbers it.
type Migration struct {
	Version uint
	Name    string // the part of the file name after the version
	Up      string // the .up.sql file's SQL
	Down    string // the .down.sql file's SQL, "" when there is none
	Applied bool
}

// UpFile and DownFile are the migration's file names.
func (m Migration) UpFile() string   { return fmt.Sprintf("%d_%s.up.sql", m.Version, m.Name) }
func (m Migration) DownFile() string { return fmt.Sprintf("%d_%s.down.sql", m.Version, m.Name) }

// MigrationState is where a database is in its migrations, and every
// migration file, oldest first.
type MigrationState struct {
	Version    uint
	HasVersion bool // false: no migration has been applied
	Dirty      bool // a migration at Version failed part way; it needs force
	Files      []Migration
}

// ReadMigrationState reads the migration files under rootPath/migrations and
// the database's version, and writes nothing (#402). It does not open the
// database through golang-migrate, whose driver creates schema_migrations
// when it is missing and takes the migration lock to change it; it reads the
// table with one plain SELECT, and a missing table is no version.
func ReadMigrationState(ctx context.Context, rootPath, dsn string) (MigrationState, error) {
	files, err := readMigrationFiles(rootPath)
	if err != nil {
		return MigrationState{}, err
	}
	state := MigrationState{Files: files}

	driver, conn, dialect, err := sqlDSN(dsn)
	if err != nil {
		return MigrationState{}, err
	}
	if dialect == "sqlite" {
		// Opening a SQLite file that is not there creates it: a database
		// that does not exist yet has no version, and stays not there.
		path, _, _ := strings.Cut(strings.TrimPrefix(conn, "file:"), "?")
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return state, nil
		}
	}
	db, err := sql.Open(driver, conn)
	if err != nil {
		return MigrationState{}, err
	}
	defer db.Close()

	exists, err := migrationsTableExists(ctx, db, dialect)
	if err != nil {
		return MigrationState{}, fmt.Errorf("migrate: looking for schema_migrations: %w", err)
	}
	if exists {
		var version int64
		var dirty bool
		err := db.QueryRowContext(ctx, `SELECT version, dirty FROM schema_migrations ORDER BY version DESC LIMIT 1`).Scan(&version, &dirty)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return MigrationState{}, fmt.Errorf("migrate: reading schema_migrations: %w", err)
		case version >= 0:
			state.Version, state.HasVersion, state.Dirty = uint(version), true, dirty
		}
	}

	if state.HasVersion {
		found := false
		for i := range state.Files {
			if state.Files[i].Version <= state.Version {
				state.Files[i].Applied = true
			}
			found = found || state.Files[i].Version == state.Version
		}
		if !found {
			return MigrationState{}, fmt.Errorf("migrate: the database is at version %d, which has no file in %s", state.Version, filepathJoin(rootPath, "migrations"))
		}
	}
	return state, nil
}

// Plan is the migrations a run would apply, in the order it would apply
// them: for "up" the pending ones, oldest first, and for "down" the applied
// ones, newest first. steps limits it to that many; 0 is all of them. A
// down without a .down.sql is an error, as a real run would fail on it.
func (s MigrationState) Plan(direction string, steps int) ([]Migration, error) {
	var out []Migration
	switch direction {
	case "up":
		for _, m := range s.Files {
			if !m.Applied {
				out = append(out, m)
			}
		}
	case "down":
		for i := len(s.Files) - 1; i >= 0; i-- {
			if s.Files[i].Applied {
				out = append(out, s.Files[i])
			}
		}
	}
	if steps > 0 && len(out) > steps {
		out = out[:steps]
	}
	if direction == "down" {
		for _, m := range out {
			if m.Down == "" {
				return nil, fmt.Errorf("migrate: %s has no down migration (%s)", m.UpFile(), m.DownFile())
			}
		}
	}
	return out, nil
}

// readMigrationFiles reads the migrations through golang-migrate's file
// source, so they are numbered and ordered as a real run numbers them.
func readMigrationFiles(rootPath string) ([]Migration, error) {
	dir := filepathJoin(rootPath, "migrations")
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	src, err := source.Open("file://" + dir)
	if err != nil {
		return nil, err
	}
	defer src.Close()

	var out []Migration
	version, err := src.First()
	for err == nil {
		m := Migration{Version: version}
		if m.Up, m.Name, err = readSQL(src.ReadUp(version)); err != nil {
			return nil, err
		}
		var downName string
		if m.Down, downName, err = readSQL(src.ReadDown(version)); err != nil {
			return nil, err
		}
		if m.Name == "" {
			m.Name = downName
		}
		out = append(out, m)
		version, err = src.Next(version)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

func readSQL(r io.ReadCloser, name string, err error) (string, string, error) {
	if errors.Is(err, fs.ErrNotExist) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	return string(b), name, err
}

// sqlDSN turns a golang-migrate URL, as the CLI builds it, into a
// database/sql driver and DSN: the same database, without the parameters
// only golang-migrate reads (x-...).
func sqlDSN(dsn string) (driver, conn, dialect string, err error) {
	scheme, rest, ok := strings.Cut(dsn, "://")
	if !ok {
		return "", "", "", fmt.Errorf("migrate: %q is not a migration URL", redact(dsn))
	}
	switch scheme {
	case "postgres", "postgresql", "pgx", "pgx5":
		u, err := url.Parse("postgres://" + rest)
		if err != nil {
			return "", "", "", fmt.Errorf("migrate: parsing the database URL: %v", err)
		}
		u.RawQuery = withoutCustomParams(u.RawQuery)
		return "postgres", u.String(), "postgres", nil
	case "mysql":
		base, query, _ := strings.Cut(rest, "?")
		if q := withoutCustomParams(query); q != "" {
			base += "?" + q
		}
		return "mysql", base, "mysql", nil
	case "sqlite", "sqlite3":
		base, query, _ := strings.Cut(rest, "?")
		if q := withoutCustomParams(query); q != "" {
			base += "?" + q
		}
		return "sqlite", base, "sqlite", nil
	}
	return "", "", "", fmt.Errorf("migrate: unsupported database scheme %q", scheme)
}

func withoutCustomParams(raw string) string {
	if raw == "" {
		return ""
	}
	var keep []string
	for _, kv := range strings.Split(raw, "&") {
		if !strings.HasPrefix(kv, "x-") {
			keep = append(keep, kv)
		}
	}
	return strings.Join(keep, "&")
}

func migrationsTableExists(ctx context.Context, db *sql.DB, dialect string) (bool, error) {
	var q string
	switch dialect {
	case "postgres":
		q = `SELECT COUNT(*) FROM pg_catalog.pg_tables WHERE schemaname = current_schema() AND tablename = 'schema_migrations'`
	case "mysql":
		q = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = 'schema_migrations'`
	default:
		q = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`
	}
	var n int
	err := db.QueryRowContext(ctx, q).Scan(&n)
	return n > 0, err
}

func filepathJoin(root, dir string) string {
	return strings.TrimRight(root, "/") + "/" + dir
}

// redact keeps a password out of an error message.
func redact(dsn string) string {
	if u, err := url.Parse(dsn); err == nil && u.User != nil {
		return u.Redacted()
	}
	return "the database URL"
}
