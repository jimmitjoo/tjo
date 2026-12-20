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
	"strings"
)

// Key names one advisory lock. Every lock tjo takes is declared below, with
// newKey, so the test can see that no two collide.
type Key int64

// Each package that creates its own tables on start has a lock of its own. A
// lock shared by all of them would deadlock the first Migrate that ever ran
// another package's Migrate while creating its schema.
var (
	// JobsSchema serializes the schema of package jobs: the queue, batches
	// and workflows.
	JobsSchema = newKey("tjo:schema:jobs")
	// AuthSchema serializes the schema of the SQL stores in package auth.
	AuthSchema = newKey("tjo:schema:auth")
	// Reserved: older releases serialized tjo_admin_audit under this key;
	// keep it registered in declared so no future key can collide with it
	// during rolling deploys.
	_ = newKey("tjo:schema:admin")
	// CacheSchema serializes the SQL cache and its locks.
	CacheSchema = newKey("tjo:schema:cache")
	// FlagsSchema serializes the feature flags' rules.
	FlagsSchema = newKey("tjo:schema:flags")
	// InventorySchema serializes the inventory and its reservations.
	InventorySchema = newKey("tjo:schema:inventory")
	// GDPRSchema serializes tjo_gdpr_requests.
	GDPRSchema = newKey("tjo:schema:gdpr")
	// NotifySchema serializes the database notification channel.
	NotifySchema = newKey("tjo:schema:notify")
	// PaymentsSchema serializes the payment intents, refunds and methods.
	PaymentsSchema = newKey("tjo:schema:payments")
	// SearchSchema serializes the SQL search driver's documents and facets.
	SearchSchema = newKey("tjo:schema:search")
	// StateMachineSchema serializes the state machine's history.
	StateMachineSchema = newKey("tjo:schema:statemachine")
	// ActivitySchema serializes the activity log.
	ActivitySchema = newKey("tjo:schema:activity")
	// WebhookSchema serializes the inbound webhook log.
	WebhookSchema = newKey("tjo:schema:webhook")
)

// declared is every key newKey made, by name.
var declared = map[string]Key{}

// String names what the key guards, as errors say it: "jobs schema".
func (k Key) String() string {
	for name, d := range declared {
		if d == k {
			return strings.TrimPrefix(name, "tjo:schema:") + " schema"
		}
	}
	return fmt.Sprintf("schema of lock %d", int64(k))
}

func newKey(name string) Key {
	k := KeyFor(name)
	declared[name] = k
	return k
}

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
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Ensure creates what is missing of a store's schema on PostgreSQL, one
// instance at a time. missing looks, on q, whether anything needs creating;
// create looks again and creates it, on q. A start on a complete schema finds
// nothing missing and returns without taking the lock, so a role that may
// only read and write rows starts as before and a warm start waits for no
// one. create's own error is returned as it is.
func Ensure(ctx context.Context, db *sql.DB, key Key, missing func(Querier) bool, create func(Querier) error) error {
	if !missing(db) {
		return nil
	}
	var failed error
	err := Do(ctx, db, key, func(q Querier) error {
		failed = create(q)
		return failed
	})
	if failed != nil {
		return failed
	}
	return err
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
			return fmt.Errorf("pglock: waiting for another instance creating the %s: %w", key, errors.Join(ctxErr, err))
		}
		return fmt.Errorf("pglock: taking the lock on the %s: %w", key, err)
	}
	if err := fn(savepoints{tx}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("pglock: committing the %s: %w", key, err)
	}
	return nil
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

func (s savepoints) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return s.tx.QueryContext(ctx, query, args...)
}

func (s savepoints) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return s.tx.QueryRowContext(ctx, query, args...)
}
