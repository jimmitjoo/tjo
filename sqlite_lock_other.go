//go:build !unix

package tjo

import (
	"path/filepath"
	"strings"
	"sync"
)

var sqliteMigrateLocks sync.Map

func lockSQLiteMigrate(dsn string, _ func(lockPath string)) (func(), error) {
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
	mu.Lock()
	return mu.Unlock, nil
}
