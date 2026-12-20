package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStarterMigrationsRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		starter        string
		wantMigrations int
		tables         []string
		stepDownTable  string    // table dropped by a single `down` step when wantMigrations > 1
		stepDownColumn [2]string // or the table and column it drops
	}{
		{
			starter:        "blog",
			wantMigrations: 1,
			tables:         []string{"posts"},
		},
		{
			starter:        "saas",
			wantMigrations: 1,
			tables:         []string{"teams", "team_members", "subscriptions"},
		},
		{
			starter:        "shop",
			wantMigrations: 4,
			tables:         []string{"products", "product_variants", "orders", "order_lines", "customers"},
			// The last migration adds orders.paid_at (#274): one step down
			// takes the column away and leaves every table.
			stepDownColumn: [2]string{"orders", "paid_at"},
		},
		{
			starter:        "inertia",
			wantMigrations: 1,
			tables:         []string{"tasks"},
		},
	} {
		t.Run(tc.starter, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "app")
			require.NoError(t, extractSkeleton(root))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".env"), []byte("DATABASE_TYPE=sqlite\n"), 0o600))
			t.Chdir(root)
			t.Setenv("DATABASE_TYPE", "sqlite")
			require.NoError(t, applyStarterTemplate(tc.starter, "app"))

			assertMigrationPairs(t, filepath.Join(root, "migrations"), tc.wantMigrations)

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

			tableCount := func(table string) int {
				t.Helper()
				var count int
				require.NoError(t, db.QueryRow(
					"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", table,
				).Scan(&count))
				return count
			}

			expectTables := func(want int) {
				t.Helper()
				for _, table := range tc.tables {
					assert.Equal(t, want, tableCount(table), "table %s", table)
				}
			}

			require.NoError(t, doMigrate("up", ""))
			expectTables(1)

			if tc.wantMigrations > 1 {
				require.NoError(t, doMigrate("down", ""))
				if tc.stepDownColumn[0] != "" {
					var count int
					require.NoError(t, db.QueryRow(
						"SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?", tc.stepDownColumn[0], tc.stepDownColumn[1],
					).Scan(&count))
					assert.Equal(t, 0, count, "single down step should drop %s.%s", tc.stepDownColumn[0], tc.stepDownColumn[1])
				} else {
					assert.Equal(t, 0, tableCount(tc.stepDownTable), "single down step should drop %s", tc.stepDownTable)
				}
				for _, table := range tc.tables {
					if table != tc.stepDownTable {
						assert.Equal(t, 1, tableCount(table), "earlier table %s should remain after one down step", table)
					}
				}
				require.NoError(t, doMigrate("down", "all"))
			} else {
				require.NoError(t, doMigrate("down", ""))
			}
			expectTables(0)

			require.NoError(t, doMigrate("up", ""))
			expectTables(1)
		})
	}
}

func TestStarterMigrationPairingAcrossDialects(t *testing.T) {
	starters := []struct {
		name           string
		wantMigrations int
	}{
		{"blog", 1},
		{"saas", 1},
		{"shop", 4},
	}
	for _, dialect := range []string{"postgres", "mysql", "sqlite"} {
		for _, s := range starters {
			t.Run(s.name+"/"+dialect, func(t *testing.T) {
				root := filepath.Join(t.TempDir(), "app")
				require.NoError(t, extractSkeleton(root))
				require.NoError(t, os.WriteFile(filepath.Join(root, ".env"), []byte("DATABASE_TYPE="+dialect+"\n"), 0o600))
				t.Chdir(root)
				t.Setenv("DATABASE_TYPE", dialect)
				require.NoError(t, applyStarterTemplate(s.name, "app"))

				assertMigrationPairs(t, filepath.Join(root, "migrations"), s.wantMigrations)
			})
		}
	}
}

func assertMigrationPairs(t *testing.T, dir string, wantCount int) {
	t.Helper()

	ups, err := filepath.Glob(filepath.Join(dir, "*.up.sql"))
	require.NoError(t, err)
	downs, err := filepath.Glob(filepath.Join(dir, "*.down.sql"))
	require.NoError(t, err)
	sort.Strings(ups)
	sort.Strings(downs)

	require.Len(t, ups, wantCount)
	require.Len(t, downs, len(ups))

	var prevVersion int64
	for i := range ups {
		upStem := strings.TrimSuffix(filepath.Base(ups[i]), ".up.sql")
		downStem := strings.TrimSuffix(filepath.Base(downs[i]), ".down.sql")
		assert.Equal(t, upStem, downStem,
			"migration %d: up and down files must share one migration version", i)

		versionStr, _, ok := strings.Cut(upStem, "_")
		require.True(t, ok, "migration %q missing numeric version prefix", upStem)
		version, err := strconv.ParseInt(versionStr, 10, 64)
		require.NoError(t, err, "migration %q has non-numeric version prefix", upStem)
		assert.Greater(t, version, prevVersion,
			"migration %d (%q) version must be strictly greater than previous %d", i, upStem, prevVersion)
		prevVersion = version
	}
}
