//go:build !unix

package tjo

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var sqliteMigrateLocks sync.Map

func lockSQLiteMigrate(ctx context.Context, dsn string, _ func(lockPath string)) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := strings.TrimSpace(dsn)
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		if strings.Contains(path[idx+1:], "mode=memory") {
			return func() {}, nil
		}
		path = path[:idx]
	}
	path = strings.TrimPrefix(path, "file:")
	if path == "" || path == ":memory:" {
		return func() {}, nil
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	muAny, _ := sqliteMigrateLocks.LoadOrStore(path, &sync.Mutex{})
	mu := muAny.(*sync.Mutex)
	if mu.TryLock() {
		return mu.Unlock, nil
	}
	// Polled, so that ctx can end the wait.
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
		if mu.TryLock() {
			return mu.Unlock, nil
		}
	}
}
