package tjo

import (
	"log"
	"os"
	"path/filepath"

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

func (g *Tjo) MigrateUp(dsn string) error {
	m, err := g.migrator(dsn)
	if err != nil {
		return err
	}
	defer m.Close()

	if err = m.Up(); err != nil {
		log.Println("Error while migrating up:", err)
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
