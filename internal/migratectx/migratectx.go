// Package migratectx runs golang-migrate under a context, which golang-migrate
// itself does not take (#178).
//
// It applies one migration at a time, with m.Steps(1) or m.Steps(-1), and
// looks at the context between them. golang-migrate's own way to stop,
// m.GracefulStop, cannot be used: its reader and its runner both read and
// write the flag it sets, unsynchronized, and the race detector reports it.
package migratectx

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/golang-migrate/migrate/v4"
)

// Up applies every pending migration, as m.Up does, and returns what m.Up
// returns: migrate.ErrNoChange when nothing is pending.
//
// A ctx that is already done applies nothing and returns its error. One that
// becomes done stops before the next migration and returns its error, with
// the version reached: the migration that is running finishes, since
// golang-migrate's drivers do not take a context either.
func Up(ctx context.Context, m *migrate.Migrate) error {
	return run(ctx, m, 1, -1, m.Up)
}

// Down rolls every migration back, as m.Down does, under ctx as Up is.
func Down(ctx context.Context, m *migrate.Migrate) error {
	return run(ctx, m, -1, -1, m.Down)
}

// Steps applies n migrations, or rolls -n back, as m.Steps does, under ctx
// as Up is.
func Steps(ctx context.Context, m *migrate.Migrate, n int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch {
	case n > 0:
		return run(ctx, m, 1, n, nil)
	case n < 0:
		return run(ctx, m, -1, -n, nil)
	}
	return migrate.ErrNoChange
}

// run takes up to limit steps of dir (1 or -1), or every step when limit is
// negative. golang-migrate reports the end of the migrations to a single step
// as os.ErrNotExist. On the first step it means there was nothing to do, or
// something wrong, and whole, the operation run in one go, gives the error it
// would have given. After the first it means the end was reached.
func run(ctx context.Context, m *migrate.Migrate, dir, limit int, whole func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for i := 0; limit < 0 || i < limit; i++ {
		if i > 0 {
			if err := ctx.Err(); err != nil {
				return stopped(m, err)
			}
		}
		err := m.Steps(dir)
		if err == nil {
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		switch {
		case i == 0 && whole != nil:
			return whole()
		case i == 0:
			return err
		case limit < 0:
			return nil
		default:
			return migrate.ErrShortLimit{Short: uint(limit - i)}
		}
	}
	return nil
}

func stopped(m *migrate.Migrate, cause error) error {
	v, _, err := m.Version()
	switch {
	case errors.Is(err, migrate.ErrNilVersion):
		return fmt.Errorf("migrate: stopped with no migration applied: %w", cause)
	case err != nil:
		return fmt.Errorf("migrate: stopped: %w", cause)
	}
	return fmt.Errorf("migrate: stopped at version %d: %w", v, cause)
}
