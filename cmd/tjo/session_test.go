package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/core"
)

// Sessions can live in Postgres or MySQL/MariaDB, and the framework has no
// SQLite store, so there is no sqlite_session.sql either. doSession used to
// go looking for it and stop with "open templates/migrations/sqlite_session.sql:
// file does not exist" (#390). It now says what to use instead, and it says so
// before it writes anything.
func TestMakeSessionRefusesADatabaseWithoutASessionStore(t *testing.T) {
	for _, dbType := range []string{"sqlite", "sqlite3"} {
		t.Run(dbType, func(t *testing.T) {
			appDir := t.TempDir()
			origCfg := cfg
			cfg = &core.CLIConfig{RootPath: appDir, DBType: dbType}
			t.Cleanup(func() { cfg = origCfg })

			err := doSession()
			if err == nil {
				t.Fatal("doSession succeeded on a database the framework keeps no sessions in")
			}
			for _, want := range []string{dbType, "SESSION_TYPE=cookie", "redis"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
			if _, statErr := os.Stat(filepath.Join(appDir, "migrations")); !os.IsNotExist(statErr) {
				t.Errorf("doSession created migrations/ before refusing (stat: %v)", statErr)
			}
		})
	}
}
