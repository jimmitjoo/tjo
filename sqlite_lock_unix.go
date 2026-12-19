//go:build unix

package tjo

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
)

// lockSQLiteMigrate serializes concurrent Migrate() calls targeting the same
// SQLite file across both goroutines and OS processes. golang-migrate's sqlite
// driver uses an in-process atomic.Bool per instance, so two concurrent Migrate
// calls (two instances starting together, or `tjo migrate` during a deploy)
// can both read "version nil", race on CREATE TABLE, and leave
// schema_migrations marked dirty (#340).
//
// Each call opens a distinct file description on <dbPath>.migrate.lock and
// acquires an exclusive flock(2). Because flock binds to the open file
// description, it serializes concurrent goroutines in one process as well as
// separate processes, and the kernel releases it automatically if the process
// crashes. The lock file is left in place rather than unlinked so waiters
// never lock a deleted inode.
func lockSQLiteMigrate(dsn string) (func(), error) {
	dbPath, ok := sqliteFilePath(dsn)
	if !ok {
		return func() {}, nil
	}

	lockPath := dbPath + ".migrate.lock"
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("migrate: open sqlite lock %s: %w", lockPath, err)
	}

	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("migrate: lock sqlite %s: %w", lockPath, err)
	}

	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

func sqliteFilePath(dsn string) (string, bool) {
	path := strings.TrimSpace(dsn)
	if path == "" || path == ":memory:" {
		return "", false
	}
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		query := path[idx+1:]
		if strings.Contains(query, "mode=memory") {
			return "", false
		}
		path = path[:idx]
	}
	path = strings.TrimPrefix(path, "file:")
	if path == "" || path == ":memory:" {
		return "", false
	}
	return path, true
}
