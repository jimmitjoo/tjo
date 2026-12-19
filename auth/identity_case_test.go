package auth

import (
	"context"
	"testing"
)

// Two Microsoft pairwise subjects (base64url) that differ only in case.
const (
	subjectLower = "AAAAAAAAAAAAAAAAAAAAAIkzqFVrSaSaFHy782bbtaQ"
	subjectUpper = "AAAAAAAAAAAAAAAAAAAAAIKZQFVRSASAFHY782BBTAQ"
)

// An OIDC subject is case sensitive. On MySQL and MariaDB the columns took
// the server's case-insensitive collation, so one person's sign-in resolved
// to the other's account, and linking one deleted the other's identity
// (#353).
func checkSubjectsDifferingInCaseAreTwoPeople(t *testing.T, s *SQLIdentityStore) {
	t.Helper()
	ctx := context.Background()
	if err := s.LinkIdentity(ctx, "account-A", &Identity{Provider: "microsoft", Subject: subjectLower}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.IdentityBySubject(ctx, "microsoft", subjectUpper); err != nil || got != "" {
		t.Fatalf("an unlinked subject that differs only in case resolved to %q (%v)", got, err)
	}
	if err := s.LinkIdentity(ctx, "account-B", &Identity{Provider: "microsoft", Subject: subjectUpper}); err != nil {
		t.Fatal(err)
	}
	for subject, want := range map[string]string{subjectLower: "account-A", subjectUpper: "account-B"} {
		got, err := s.IdentityBySubject(ctx, "microsoft", subject)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("subject %s resolved to %q, want %q", subject, got, want)
		}
	}
}

func TestSubjectsThatDifferOnlyInCaseAreTwoPeople(t *testing.T) {
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		checkSubjectsDifferingInCaseAreTwoPeople(t, d.identities(t))
	})
}

// A table made by an earlier version has the case-insensitive columns;
// Migrate converts it, keeping its rows.
func TestMigrateMakesAnExistingIdentityTableCaseSensitive(t *testing.T) {
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		if d.dialect != DialectMySQL {
			t.Skip("only MySQL and MariaDB had a case-insensitive table")
		}
		ctx := context.Background()
		db := d.open(t, 0)
		s := NewSQLIdentityStore(db, d.dialect)
		fresh(t, db, s.table)
		// The v0.22 table, as Migrate made it.
		if _, err := db.Exec(`CREATE TABLE ` + s.table + ` (
			provider       VARCHAR(64) NOT NULL,
			subject        VARCHAR(191) NOT NULL,
			account_id     VARCHAR(191) NOT NULL,
			email          VARCHAR(191) NOT NULL DEFAULT '',
			email_verified BOOLEAN NOT NULL DEFAULT FALSE,
			name           VARCHAR(191) NOT NULL DEFAULT '',
			avatar_url     TEXT,
			created_at     DATETIME NOT NULL,
			PRIMARY KEY (provider, subject)
		) CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO `+s.table+` (provider, subject, account_id, created_at) VALUES ('google', 'g-1', 'account-old', NOW())`); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ { // twice: the second finds nothing to do
			if err := s.Migrate(ctx); err != nil {
				t.Fatalf("Migrate %d: %v", i+1, err)
			}
		}
		if got, err := s.IdentityBySubject(ctx, "google", "g-1"); err != nil || got != "account-old" {
			t.Fatalf("the existing row is gone: %q (%v)", got, err)
		}
		checkSubjectsDifferingInCaseAreTwoPeople(t, s)
	})
}
