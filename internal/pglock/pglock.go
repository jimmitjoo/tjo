// Package pglock serializes schema creation on PostgreSQL across the
// instances of an application that start together.
//
// CREATE TABLE IF NOT EXISTS is not safe under concurrency on PostgreSQL: two
// sessions that both find the table missing both create it, and the loser
// fails on the unique index of pg_type (42710) or pg_class (23505) instead of
// doing nothing. Looking again after the failure is not enough either (#486).
// So a store that finds part of its schema missing creates it in Do, which
// holds an advisory lock for the length of one transaction: the instances
// take turns, and each finds what the one before it created.
//
// The lock is a transaction lock, not a session lock, so nothing can leave it
// held on a pooled connection: a cancelled wait, a failed statement and a
// lost connection all end the transaction, and the lock with it. It also
// works behind a pooler in transaction mode, which session locks do not.
package pglock

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
)

// Key names one advisory lock. Every lock tjo takes is declared below, so the
// test can see that no two collide.
type Key int64

var (
	// JobsSchema serializes the schema of package jobs: the queue, batches
	// and workflows.
	JobsSchema = KeyFor("tjo:schema:jobs")
	// AuthSchema serializes the schema of the SQL stores in package auth.
	AuthSchema = KeyFor("tjo:schema:auth")
)

// KeyFor derives a key from a name, with 64-bit FNV-1a. The derivation must
// not change between versions: two versions running side by side during a
// deploy have to take the same lock.
func KeyFor(name string) Key {
	h := fnv.New64a()
	h.Write([]byte(name))
	return Key(h.Sum64())
}

// Querier is what schema code runs its statements on: a *sql.DB outside Do,
// and the locked transaction inside it.
type Querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Do runs fn in a transaction that holds the advisory lock key, waiting for
// as long as another session holds it or until ctx ends, and commits what fn
// did when fn returns nil.
//
// Each ExecContext fn makes runs under a savepoint of its own, so a
// statement the database refuses (a CREATE INDEX this role may not run, or an
// object that is there after all) is rolled back alone, and fn can look again
// and go on in the same transaction.
func Do(ctx context.Context, db *sql.DB, key Key, fn func(Querier) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(key)); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("pglock: waiting for another instance creating the schema: %w", errors.Join(ctxErr, err))
		}
		return fmt.Errorf("pglock: taking the schema lock: %w", err)
	}
	if err := fn(savepoints{tx}); err != nil {
		return err
	}
	return tx.Commit()
}

type savepoints struct{ tx *sql.Tx }

func (s savepoints) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if _, err := s.tx.ExecContext(ctx, `SAVEPOINT tjo_pglock`); err != nil {
		return nil, err
	}
	res, err := s.tx.ExecContext(ctx, query, args...)
	if err != nil {
		if _, undo := s.tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT tjo_pglock`); undo != nil {
			return nil, errors.Join(err, undo)
		}
	}
	if _, release := s.tx.ExecContext(ctx, `RELEASE SAVEPOINT tjo_pglock`); release != nil {
		return nil, errors.Join(err, release)
	}
	return res, err
}

func (s savepoints) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return s.tx.QueryRowContext(ctx, query, args...)
}
