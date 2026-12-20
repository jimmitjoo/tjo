package auth

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

// On MySQL and MariaDB the key columns were utf8mb4_bin, which ignores
// trailing spaces: "sub-1" and "sub-1 " were one person (#444).
func TestSubjectsThatDifferOnlyInATrailingSpaceAreTwoPeople(t *testing.T) {
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		s := d.identities(t)
		ctx := context.Background()
		if err := s.LinkIdentity(ctx, "account-A", &Identity{Provider: "oidc", Subject: "sub-1"}); err != nil {
			t.Fatal(err)
		}
		if got, err := s.IdentityBySubject(ctx, "oidc", "sub-1 "); err != nil || got != "" {
			t.Fatalf("an unlinked subject with a trailing space resolved to %q (%v)", got, err)
		}
		if err := s.LinkIdentity(ctx, "account-B", &Identity{Provider: "oidc", Subject: "sub-1 "}); err != nil {
			t.Fatal(err)
		}
		for subject, want := range map[string]string{"sub-1": "account-A", "sub-1 ": "account-B"} {
			if got, err := s.IdentityBySubject(ctx, "oidc", subject); err != nil || got != want {
				t.Errorf("%q resolved to %q (%v), want %q", subject, got, err, want)
			}
		}
	})
}

// A table an older version made is converted by Migrate and keeps its rows:
// v0.23's utf8mb4_bin, and v0.22's server default, which on MySQL 8 is NO PAD
// and can hold two subjects a trailing space apart. That conversion failed
// with 1062 into utf8mb4_bin; into a NO PAD collation it cannot (#444).
func TestMigrateMakesAnOlderIdentityTableExact(t *testing.T) {
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		if d.dialect != DialectMySQL {
			t.Skip("only MySQL and MariaDB had inexact key columns")
		}
		for _, old := range []struct {
			name, keys string
		}{
			{"v0.23", "CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"},
			{"v0.22", ""},
		} {
			t.Run(old.name, func(t *testing.T) {
				ctx := context.Background()
				dsn := d.DSN(t)
				db, err := sql.Open("mysql", dsn)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				s := NewSQLIdentityStore(db, d.dialect)
				if _, err := db.Exec(`CREATE TABLE ` + s.table + ` (
					provider       VARCHAR(64) ` + old.keys + ` NOT NULL,
					subject        VARCHAR(191) ` + old.keys + ` NOT NULL,
					account_id     VARCHAR(191) ` + old.keys + ` NOT NULL,
					email          VARCHAR(191) NOT NULL DEFAULT '',
					email_verified BOOLEAN NOT NULL DEFAULT FALSE,
					name           VARCHAR(191) NOT NULL DEFAULT '',
					avatar_url     TEXT,
					created_at     DATETIME NOT NULL,
					PRIMARY KEY (provider, subject),
					UNIQUE INDEX ` + s.table + `_account_provider (account_id, provider)
				)`); err != nil {
					t.Fatal(err)
				}
				subjects := map[string]string{"sub-1": "account-old"}
				var collation string
				if err := db.QueryRow(`SELECT LOWER(collation_name) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = 'subject'`, s.table).Scan(&collation); err != nil {
					t.Fatal(err)
				}
				if strings.HasSuffix(collation, "_ai_ci") && !strings.Contains(collation, "uca1400") {
					// MySQL 8's NO PAD default holds both.
					subjects["sub-1 "] = "account-other"
				}
				for sub, acc := range subjects {
					if _, err := db.Exec(`INSERT INTO `+s.table+` (provider, subject, account_id, created_at) VALUES ('oidc', ?, ?, NOW())`, sub, acc); err != nil {
						t.Fatal(err)
					}
				}
				if err := s.Migrate(ctx); err != nil {
					t.Fatalf("Migrate: %v", err)
				}
				if bad, err := sqlkeys.Inexact(ctx, db, s.table, "provider", "subject", "account_id"); err != nil || len(bad) != 0 {
					t.Fatalf("after Migrate: %v, %v", bad, err)
				}
				for sub, want := range subjects {
					if got, err := s.IdentityBySubject(ctx, "oidc", sub); err != nil || got != want {
						t.Errorf("%q resolved to %q (%v), want %q", sub, got, err, want)
					}
				}

				// The next start, as a role with rights to the rows only, finds
				// nothing to do and needs no DDL.
				rows, err := sql.Open("mysql", testdb.MySQLRowsOnly(t, dsn))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = rows.Close() })
				if err := NewSQLIdentityStore(rows, d.dialect).Migrate(ctx); err != nil {
					t.Errorf("Migrate on a converted table, rows only: %v", err)
				}
			})
		}
	})
}
