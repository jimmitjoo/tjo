package auth

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/jimmitjoo/tjo/internal/pglock"
)

// schemaObject is a table, or with indexOn set an index on that table, and
// the statement that creates it.
type schemaObject struct {
	name, indexOn, ddl string
}

// migrateAttempts bounds how often ensureSchema looks and creates again when
// a look or a create fails for a passing reason: another instance's DDL
// holding a lock (MySQL's 1213 deadlock or metadata lock wait, SQLite's busy
// database). The waits add up to well under two seconds.
const migrateAttempts = 5

// ensureSchema makes every object exist, in order, on every dialect: it
// looks for each, creates what is missing with a plain CREATE, and when the
// look or the create fails, looks and tries again a few times.
//
// Plain, because MySQL has no CREATE INDEX IF NOT EXISTS (MariaDB and the
// others do): the stores used it and failed every Migrate on MySQL, after the
// table had been made, so the identity store's unique index was never there
// (#317). Looking again after a failed create is what makes a concurrent start
// safe: the instance that loses the race to create an index gets a duplicate
// index error (MySQL's 1061, PostgreSQL's 42P07), finds the winner's index,
// and carries on. PostgreSQL can lose that race even on CREATE TABLE IF NOT
// EXISTS (a duplicate pg_type row), so tables go through it too. The same
// approach as admin's audit trail (#256, #268).
//
// On PostgreSQL, what is missing is created under pglock, one instance at a
// time, so the race does not happen there at all: a loser of CREATE TABLE IF
// NOT EXISTS failed with 42710 and did not find the winner's table (#486). A
// start on a complete schema finds nothing missing and takes no lock.
func ensureSchema(ctx context.Context, db *sql.DB, dialect Dialect, objects ...schemaObject) error {
	if dialect != DialectPostgres || !anyMissing(ctx, db, dialect, objects) {
		return ensureObjects(ctx, db, dialect, objects)
	}
	var failed error
	err := pglock.Do(ctx, db, pglock.AuthSchema, func(q pglock.Querier) error {
		failed = ensureObjects(ctx, q, dialect, objects)
		return failed
	})
	if failed != nil {
		return failed
	}
	if err != nil {
		return fmt.Errorf("auth: migrate: %w", err)
	}
	return nil
}

// anyMissing reports whether an object is missing, or could not be looked
// for: either way ensureObjects has work to do.
func anyMissing(ctx context.Context, db pglock.Querier, dialect Dialect, objects []schemaObject) bool {
	for _, o := range objects {
		if exists, err := schemaHas(ctx, db, dialect, o); err != nil || !exists {
			return true
		}
	}
	return false
}

func ensureObjects(ctx context.Context, db pglock.Querier, dialect Dialect, objects []schemaObject) error {
	for _, o := range objects {
		if err := ensureObject(ctx, db, dialect, o); err != nil {
			return err
		}
	}
	return nil
}

func ensureObject(ctx context.Context, db pglock.Querier, dialect Dialect, o schemaObject) error {
	var last error
	wait := 50 * time.Millisecond
	for attempt := 1; attempt <= migrateAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
			wait *= 2
		}
		exists, err := schemaHas(ctx, db, dialect, o)
		if err != nil {
			last = fmt.Errorf("looking for %s: %w", o.name, err)
			continue
		}
		if exists {
			return nil
		}
		if _, err := db.ExecContext(ctx, o.ddl); err != nil {
			last = err
			continue
		}
		return nil
	}
	// The last create may have lost to another instance that committed the
	// object a moment later: look once more before giving up.
	if exists, err := schemaHas(ctx, db, dialect, o); err == nil && exists {
		return nil
	}
	return last
}

// schemaHas reports whether the table, or the index on its table, exists.
func schemaHas(ctx context.Context, db pglock.Querier, dialect Dialect, o schemaObject) (bool, error) {
	var (
		query string
		args  []any
	)
	switch {
	case dialect == DialectPostgres:
		// to_regclass finds tables and indexes alike, on the search path, and
		// is NULL rather than an error for a name that is not there.
		query, args = `SELECT COUNT(*) FROM (SELECT to_regclass($1) AS rel) found WHERE rel IS NOT NULL`, []any{o.name}
	case dialect == DialectMySQL && o.indexOn != "":
		query = `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`
		args = []any{o.indexOn, o.name}
	case dialect == DialectMySQL:
		query, args = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`, []any{o.name}
	case o.indexOn != "":
		query, args = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, []any{o.name}
	default:
		query, args = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, []any{o.name}
	}
	var n int
	if err := db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}
