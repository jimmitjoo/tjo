package tjo

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jimmitjoo/tjo/config"

	_ "github.com/go-sql-driver/mysql"
	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/mysql"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/database/sqlite"
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

// migrator reads migrations from g.Migrations, which New defaults to
// RootPath/migrations on disk and an application may point at files compiled
// into the binary.
func (g *Tjo) migrator(dsn string) (*migrate.Migrate, error) {
	fsys := g.Migrations
	if fsys == nil {
		fsys = os.DirFS(filepath.Join(g.RootPath, "migrations"))
	}

	source, err := iofs.New(fsys, ".")
	if err != nil {
		return nil, err
	}

	return migrate.NewWithSourceInstance("iofs", source, dsn)
}

// Migrate applies the migrations in g.Migrations that the configured database
// has not run yet. Call it after New. It is how an application migrates from
// its own binary, on a server that has the binary and nothing else:
//
//	if len(os.Args) > 1 && os.Args[1] == "migrate" {
//		if err := app.Migrate(); err != nil {
//			log.Fatal(err)
//		}
//		return
//	}
//
// MigrateUp could not be that call. It takes a golang-migrate URL, which the
// application has no way to build from its configuration; it returns
// migrate.ErrNoChange when there is nothing to do, which fails every deploy
// that adds no migration; and it fails on a directory with no migrations in
// it, which is every new project. Migrate returns nil for the last two.
//
// It opens a connection of its own and leaves the application's pool alone:
// golang-migrate closes the handle it is given when it is done.
//
// With no database configured it returns an error rather than nil, so that a
// deploy step which migrated nothing does not report success.
func (g *Tjo) Migrate() error {
	if g.Config == nil {
		return errors.New("migrate: New has not run, so there is no database configuration")
	}

	dsn, err := migrateURL(g.Config.Database, g.RootPath)
	if err != nil {
		return err
	}

	fsys := g.Migrations
	if fsys == nil {
		fsys = os.DirFS(filepath.Join(g.RootPath, "migrations"))
	}

	// A directory that does not exist fails here, and is an error: the
	// application was pointed at the wrong place.
	source, err := iofs.New(fsys, ".")
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	// A directory with no migrations in it is not. Asked here, and not read
	// off the error from Up, because Up reports a version the database is at
	// and the source no longer has with the same fs.ErrNotExist.
	if _, err := source.First(); errors.Is(err, fs.ErrNotExist) {
		return source.Close()
	}

	// Serialize concurrent SQLite migrations across processes and goroutines:
	// golang-migrate's sqlite driver only guards a single instance with an
	// atomic.Bool (#340).
	if dbType := strings.ToLower(g.Config.Database.Type); dbType == "sqlite" || dbType == "sqlite3" {
		onWait := func(lockPath string) {
			if g.Logging != nil && g.Logging.Logger != nil {
				g.Logging.Logger.Info("waiting for sqlite migrate lock held by another process", map[string]interface{}{
					"lock": lockPath,
				})
			}
		}
		unlock, err := lockSQLiteMigrate(g.Config.Database.DSN(g.RootPath), onWait)
		if err != nil {
			source.Close()
			return err
		}
		defer unlock()
	}

	m, err := migrate.NewWithSourceInstance("iofs", source, dsn)
	if err != nil {
		source.Close()
		return fmt.Errorf("migrate: %w", err)
	}
	defer m.Close()

	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("migrate: %w", err)
	}

	return nil
}

// migrateURL turns the database configuration into the URL golang-migrate
// wants, where DatabaseConfig.DSN is what database/sql wants.
func migrateURL(c config.DatabaseConfig, rootPath string) (string, error) {
	switch strings.ToLower(c.Type) {
	case "sqlite", "sqlite3":
		// sqlite, not sqlite3: that migrate driver is the cgo one.
		// Leave foreign_keys OFF on the migration connection (SQLite's default):
		// schema migrations that rebuild a table via CREATE/INSERT/DROP/RENAME
		// trigger ON DELETE CASCADE on DROP TABLE when foreign_keys=ON, wiping
		// child tables, and SQLite forbids changing foreign_keys inside a
		// transaction. OpenDB enforces foreign_keys=ON for the application pool.
		return "sqlite://" + withBusyTimeout(c.DSN(rootPath)), nil

	case "mysql", "mariadb":
		if c.TestDSN != "" {
			if strings.HasPrefix(c.TestDSN, "mysql://") {
				return c.TestDSN, nil
			}
			return "mysql://" + c.TestDSN, nil
		}
		return "mysql://" + c.DSN(rootPath), nil

	case "postgres", "postgresql", "pgx":
		if c.TestDSN != "" {
			return c.TestDSN, nil
		}
		u := url.URL{
			Scheme: "postgres",
			User:   url.User(c.User),
			Host:   net.JoinHostPort(c.Host, strconv.Itoa(c.Port)),
			Path:   "/" + c.Name,
			RawQuery: url.Values{
				"sslmode":         {c.SSLMode},
				"timezone":        {"UTC"},
				"connect_timeout": {"5"},
			}.Encode(),
		}
		if c.Password != "" {
			u.User = url.UserPassword(c.User, c.Password)
		}
		return u.String(), nil

	case "":
		return "", errors.New("migrate: no database is configured (DATABASE_TYPE is empty)")

	default:
		return "", fmt.Errorf("migrate: no migration driver for database type %q", c.Type)
	}
}

func (g *Tjo) MigrateUp(dsn string) error {
	m, err := g.migrator(dsn)
	if err != nil {
		return err
	}
	defer m.Close()

	if err = m.Up(); err != nil {
		if g.Logging != nil && g.Logging.Logger != nil {
			g.Logging.Logger.Error("Error while migrating up", map[string]interface{}{
				"error": err.Error(),
			})
		}
		return err
	}

	return nil
}

func (g *Tjo) MigrateDownAll(dsn string) error {
	m, err := g.migrator(dsn)
	if err != nil {
		return err
	}
	defer m.Close()

	return m.Down()
}

func (g *Tjo) Steps(steps int, dsn string) error {
	m, err := g.migrator(dsn)
	if err != nil {
		return err
	}
	defer m.Close()

	return m.Steps(steps)
}

func (g *Tjo) MigrateForce(dsn string) error {
	m, err := g.migrator(dsn)
	if err != nil {
		return err
	}
	defer m.Close()

	return m.Force(-1)
}
