package session

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"

	"github.com/alexedwards/scs/mysqlstore"
	"github.com/alexedwards/scs/postgresstore"
	"github.com/alexedwards/scs/v2"
)

const defaultSQLCleanupInterval = 5 * time.Minute

// sqlStore wraps an scs SQL store created with its own cleanup disabled
// (cleanupInterval = 0) and runs a stoppable sweep goroutine instead.
//
// scs's mysqlstore and postgresstore allocate their stop channel inside the
// cleanup goroutine, so calling StopCleanup races with goroutine startup under
// -race and Shutdown used to leave one goroutine running per application
// (issue #124). Allocating the cancellation context before launching the sweep
// lets Stop wait for exit cleanly before Shutdown closes the database pool.
type iterableSQLStore interface {
	scs.Store
	scs.IterableStore
}

type sqlStore struct {
	iterableSQLStore
	db        *sql.DB
	deleteSQL string

	cancel   context.CancelFunc
	done     chan struct{}
	stopOnce sync.Once
}

func newMySQLStore(db *sql.DB, interval time.Duration) *sqlStore {
	inner := mysqlstore.NewWithCleanupInterval(db, 0)
	return newSQLStore(inner, db, "DELETE FROM sessions WHERE expiry < UTC_TIMESTAMP(6)", interval)
}

func newPostgresStore(db *sql.DB, interval time.Duration) *sqlStore {
	inner := postgresstore.NewWithCleanupInterval(db, 0)
	return newSQLStore(inner, db, "DELETE FROM sessions WHERE expiry < current_timestamp", interval)
}

func newSQLStore(inner iterableSQLStore, db *sql.DB, deleteSQL string, interval time.Duration) *sqlStore {
	ctx, cancel := context.WithCancel(context.Background())
	s := &sqlStore{
		iterableSQLStore: inner,
		db:               db,
		deleteSQL:        deleteSQL,
		cancel:           cancel,
		done:             make(chan struct{}),
	}

	if interval > 0 {
		go s.sweep(ctx, interval)
	} else {
		close(s.done)
	}

	return s
}

func (s *sqlStore) sweep(ctx context.Context, interval time.Duration) {
	defer close(s.done)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if _, err := s.db.ExecContext(ctx, s.deleteSQL); err != nil && ctx.Err() == nil {
				slog.Warn("session: could not delete expired sessions", "error", err)
			}
		case <-ctx.Done():
			return
		}
	}
}

// StopCleanup cancels the cleanup sweep and waits for its goroutine to exit.
// It is safe to call more than once.
func (s *sqlStore) StopCleanup() {
	s.stopOnce.Do(func() {
		s.cancel()
		<-s.done
	})
}
