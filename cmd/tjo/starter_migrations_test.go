package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStarterMigrationsRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		starter string
		tables  []string
	}{
		{"blog", []string{"posts"}},
		{"saas", []string{"teams", "team_members", "subscriptions"}},
	} {
		t.Run(tc.starter, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "app")
			require.NoError(t, extractSkeleton(root))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".env"), []byte("DATABASE_TYPE=sqlite\n"), 0o600))
			t.Chdir(root)
			t.Setenv("DATABASE_TYPE", "sqlite")
			require.NoError(t, applyStarterTemplate(tc.starter, "app"))

			ups, err := filepath.Glob(filepath.Join(root, "migrations", "*.up.sql"))
			require.NoError(t, err)
			downs, err := filepath.Glob(filepath.Join(root, "migrations", "*.down.sql"))
			require.NoError(t, err)
			require.Len(t, ups, 1)
			require.Len(t, downs, 1)
			assert.Equal(t, strings.TrimSuffix(ups[0], ".up.sql"), strings.TrimSuffix(downs[0], ".down.sql"),
				"the up and down files must share one migration version")

			databasePath := filepath.Join(root, "starter.sqlite")
			originalCfg := cfg
			t.Cleanup(func() { cfg = originalCfg })
			cfg = &core.CLIConfig{
				RootPath: root,
				DBType:   "sqlite",
				Config:   &config.Config{Database: config.DatabaseConfig{Type: "sqlite", Name: databasePath}},
			}
			db, err := sql.Open("sqlite", databasePath)
			require.NoError(t, err)
			t.Cleanup(func() { db.Close() })

			expectTables := func(want int) {
				t.Helper()
				for _, table := range tc.tables {
					var count int
					require.NoError(t, db.QueryRow(
						"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", table,
					).Scan(&count))
					assert.Equal(t, want, count, "table %s", table)
				}
			}

			require.NoError(t, doMigrate("up", ""))
			expectTables(1)
			require.NoError(t, doMigrate("down", ""))
			expectTables(0)
			require.NoError(t, doMigrate("up", ""))
			expectTables(1)
		})
	}
}
