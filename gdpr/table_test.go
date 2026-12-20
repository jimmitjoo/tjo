package gdpr_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/gdpr"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
)

var dialects = map[testdb.Kind]jobs.Dialect{
	testdb.KindPostgres: jobs.DialectPostgres,
	testdb.KindMySQL:    jobs.DialectMySQL,
	testdb.KindSQLite:   jobs.DialectSQLite,
}

var migrationNames = map[testdb.Kind]string{
	testdb.KindPostgres: "postgres",
	testdb.KindMySQL:    "mysql",
	testdb.KindSQLite:   "sqlite",
}

// withAuthTables runs fn over a database holding the tables `tjo make auth`
// creates, from its own migration, with two users and a token each.
// The users' IDs are read back: a server may not number them 1 and 2.
func withAuthTables(t *testing.T, fn func(t *testing.T, db *sql.DB, dialect jobs.Dialect, ada, grace string)) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		ddl, err := os.ReadFile("../cmd/tjo/templates/migrations/auth_tables." + migrationNames[e.Kind] + ".up.sql")
		if err != nil {
			t.Fatal(err)
		}
		statements := []string{string(ddl)}
		if e.Kind == testdb.KindMySQL {
			statements = strings.Split(string(ddl), ";\n") // no multiStatements on the DSN
		}
		for _, stmt := range statements {
			if strings.TrimSpace(stripComments(stmt)) == "" {
				continue
			}
			if _, err := db.Exec(stmt); err != nil {
				t.Fatalf("auth migration: %v\n%s", err, stmt)
			}
		}
		q := func(s string) string {
			if e.Kind == testdb.KindPostgres {
				n := 0
				var b strings.Builder
				for _, c := range s {
					if c == '?' {
						n++
						fmt.Fprintf(&b, "$%d", n)
						continue
					}
					b.WriteRune(c)
				}
				return b.String()
			}
			return s
		}
		var ids []string
		for _, who := range []string{"ada", "grace"} {
			if _, err := db.Exec(q(`INSERT INTO users (first_name, last_name, user_active, email, password, totp_secret) VALUES (?, ?, 1, ?, ?, ?)`),
				who, "Lastname", who+"@example.com", "$2a$12$hash-of-"+who, "TOTP-"+who); err != nil {
				t.Fatal(err)
			}
			var id string
			if err := db.QueryRow(q(`SELECT id FROM users WHERE email = ?`), who+"@example.com").Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
			if _, err := db.Exec(q(`INSERT INTO tokens (user_id, first_name, email, token_hash, expiry) VALUES (?, ?, ?, ?, ?)`),
				id, who, who+"@example.com", []byte("hash-"+who), "2030-01-01 00:00:00"); err != nil {
				t.Fatal(err)
			}
		}
		fn(t, db, dialects[e.Kind], ids[0], ids[1])
	})
}

func stripComments(s string) string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func authSources(t *testing.T, db *sql.DB, dialect jobs.Dialect) (users, tokens *gdpr.Table) {
	t.Helper()
	users, err := gdpr.NewTable(db, dialect, gdpr.TableConfig{
		Name: "users", Table: "users", Key: "id",
		Erasure: gdpr.Anonymize(func(s gdpr.Subject) map[string]any {
			return map[string]any{
				"first_name": "", "last_name": "", "email": "erased-" + s.ID + "@invalid",
				"password": "!", "totp_secret": "", "user_active": 0,
			}
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	tokens, err = gdpr.NewTable(db, dialect, gdpr.TableConfig{Name: "tokens", Table: "tokens", Key: "user_id", Erasure: gdpr.Delete})
	if err != nil {
		t.Fatal(err)
	}
	return users, tokens
}

// Over the tables `tjo make auth` creates, on every database: the export
// holds the subject's own rows, and never a password, a TOTP secret or a
// token hash.
func TestATableExportsTheSubjectsRowsWithoutSecrets(t *testing.T) {
	withAuthTables(t, func(t *testing.T, db *sql.DB, dialect jobs.Dialect, ada, grace string) {
		users, tokens := authSources(t, db, dialect)
		ctx := context.Background()

		got, err := users.Export(ctx, gdpr.Subject{ID: ada})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(got)
		for _, want := range []string{`"email":"ada@example.com"`, `"first_name":"ada"`} {
			if !strings.Contains(string(b), want) {
				t.Errorf("users export lacks %s: %s", want, b)
			}
		}
		for _, secret := range []string{"hash-of-ada", "TOTP-ada", `"password"`, `"totp_secret"`, "grace"} {
			if strings.Contains(string(b), secret) {
				t.Errorf("users export holds %s: %s", secret, b)
			}
		}

		got, err = tokens.Export(ctx, gdpr.Subject{ID: ada})
		if err != nil {
			t.Fatal(err)
		}
		b, _ = json.Marshal(got)
		if !strings.Contains(string(b), `"email":"ada@example.com"`) || strings.Contains(string(b), "token_hash") || strings.Contains(string(b), "hash-ada") {
			t.Errorf("tokens export: %s", b)
		}
	})
}

// Erasing through the registry anonymizes the user row and deletes the
// tokens, leaves the other user alone, and a second erase changes nothing.
func TestATableErasesTheSubjectOnly(t *testing.T) {
	withAuthTables(t, func(t *testing.T, db *sql.DB, dialect jobs.Dialect, ada, grace string) {
		users, tokens := authSources(t, db, dialect)
		r := gdpr.NewRegistry()
		if err := r.Register(users, tokens); err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		for range 2 {
			if err := r.Erase(ctx, gdpr.Subject{ID: ada}); err != nil {
				t.Fatal(err)
			}
		}
		var email, first, password string
		if err := db.QueryRow(ph(dialect, `SELECT email, first_name, password FROM users WHERE id = ?`), ada).Scan(&email, &first, &password); err != nil {
			t.Fatal(err)
		}
		if email != "erased-"+ada+"@invalid" || first != "" || password != "!" {
			t.Errorf("user 1 after erasure: %q %q %q", email, first, password)
		}
		var n int
		if err := db.QueryRow(ph(dialect, `SELECT COUNT(*) FROM tokens WHERE user_id = ?`), ada).Scan(&n); err != nil || n != 0 {
			t.Errorf("user 1 has %d tokens left (%v)", n, err)
		}
		if err := db.QueryRow(ph(dialect, `SELECT email FROM users WHERE id = ?`), grace).Scan(&email); err != nil || email != "grace@example.com" {
			t.Errorf("user 2 after erasing user 1: %q %v", email, err)
		}
		if err := db.QueryRow(ph(dialect, `SELECT COUNT(*) FROM tokens WHERE user_id = ?`), grace).Scan(&n); err != nil || n != 1 {
			t.Errorf("user 2 has %d tokens (%v)", n, err)
		}
	})
}

// Every identifier a Table puts in SQL is checked when it is made, and an
// anonymized column when it is erased.
func TestATableRefusesIdentifiersItCannotQuote(t *testing.T) {
	ok := gdpr.TableConfig{Name: "users", Table: "users", Key: "id"}
	for name, cfg := range map[string]gdpr.TableConfig{
		"table":  {Name: "users", Table: "users; DROP TABLE users", Key: "id"},
		"key":    {Name: "users", Table: "users", Key: "id = id OR 1"},
		"column": {Name: "users", Table: "users", Key: "id", Columns: []string{"email, password"}},
		"name":   {Name: "../users", Table: "users", Key: "id"},
	} {
		if _, err := gdpr.NewTable(&sql.DB{}, jobs.DialectSQLite, cfg); err == nil {
			t.Errorf("NewTable accepted a bad %s", name)
		}
	}
	if _, err := gdpr.NewTable(nil, jobs.DialectSQLite, ok); err == nil {
		t.Error("NewTable accepted a nil database")
	}

	withAuthTables(t, func(t *testing.T, db *sql.DB, dialect jobs.Dialect, ada, grace string) {
		bad, err := gdpr.NewTable(db, dialect, gdpr.TableConfig{Name: "users", Table: "users", Key: "id",
			Erasure: gdpr.Anonymize(func(gdpr.Subject) map[string]any { return map[string]any{"email = 'x', password": "y"} })})
		if err != nil {
			t.Fatal(err)
		}
		if err := bad.Erase(context.Background(), gdpr.Subject{ID: ada}); err == nil {
			t.Error("Erase anonymized a column that is not an identifier")
		}
	})
}

// ph writes the one placeholder of q for dialect.
func ph(dialect jobs.Dialect, q string) string {
	if dialect == jobs.DialectPostgres {
		return strings.Replace(q, "?", "$1", 1)
	}
	return q
}
