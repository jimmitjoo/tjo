// Package core provides minimal utilities for CLI tools and code generation.
package core

import (
	"context"
	"log/slog"
	"strings"

	_ "github.com/go-sql-driver/mysql"
	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/mysql"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/database/sqlite"
	_ "github.com/golang-migrate/migrate/v4/source/file"

	"github.com/jimmitjoo/tjo/internal/migratectx"
)

// newMigrate reads rootPath/migrations for the database at dsn, a
// golang-migrate URL.
func newMigrate(ctx context.Context, rootPath, dsn string) (*migrate.Migrate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var pathBuilder strings.Builder
	pathBuilder.WriteString("file://")
	pathBuilder.WriteString(rootPath)
	pathBuilder.WriteString("/migrations")
	return migrate.New(pathBuilder.String(), dsn)
}

// MigrateUp runs all pending migrations, and returns migrate.ErrNoChange when
// there is none. A ctx that is already done runs nothing, and one that ends
// stops before the next migration with the context's error: the migration
// that is running finishes.
func MigrateUp(ctx context.Context, rootPath, dsn string) error {
	m, err := newMigrate(ctx, rootPath, dsn)
	if err != nil {
		return err
	}
	defer m.Close()

	if err = migratectx.Up(ctx, m); err != nil {
		slog.Error("migrate: could not migrate up", "error", err)
		return err
	}

	return nil
}

// MigrateDownAll rolls back all migrations, under ctx as MigrateUp is.
func MigrateDownAll(ctx context.Context, rootPath, dsn string) error {
	m, err := newMigrate(ctx, rootPath, dsn)
	if err != nil {
		return err
	}
	defer m.Close()

	return migratectx.Down(ctx, m)
}

// MigrateSteps runs n migrations (positive = up, negative = down), under ctx
// as MigrateUp is.
func MigrateSteps(ctx context.Context, steps int, rootPath, dsn string) error {
	m, err := newMigrate(ctx, rootPath, dsn)
	if err != nil {
		return err
	}
	defer m.Close()

	return migratectx.Steps(ctx, m, steps)
}

// MigrateForce forces the migration version without running migrations. A
// ctx that is already done does nothing.
func MigrateForce(ctx context.Context, rootPath, dsn string) error {
	m, err := newMigrate(ctx, rootPath, dsn)
	if err != nil {
		return err
	}
	defer m.Close()

	return m.Force(-1)
}
