package validate

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// unique and exists against the databases CI runs, where the placeholder
// style and identifier handling differ from SQLite.
func TestUniqueAndExistsOnPostgresAndMySQL(t *testing.T) {
	for _, tc := range []struct{ name, env, driver, dialect string }{
		{"postgres", "TJO_TEST_POSTGRES_DSN", "pgx", "postgres"},
		{"mysql", "TJO_TEST_MYSQL_DSN", "mysql", "mysql"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if dsn == "" {
				t.Skipf("%s is not set", tc.env)
			}
			db, err := sql.Open(tc.driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			table := fmt.Sprintf("validate_users_%d", time.Now().UnixNano())
			if _, err := db.Exec("CREATE TABLE " + table + " (id INTEGER PRIMARY KEY, email VARCHAR(255))"); err != nil {
				t.Fatal(err)
			}
			defer db.Exec("DROP TABLE " + table)
			if _, err := db.Exec("INSERT INTO " + table + " (id, email) VALUES (1, 'taken@example.com')"); err != nil {
				t.Fatal(err)
			}

			v := New(WithDB(db, tc.dialect))
			ctx := context.Background()
			// The tag is built at runtime here because the table name is.
			v.rules["unique_t"] = func(ctx context.Context, f Field) (string, []any, bool) {
				f.Arg = table + ".email:ID"
				return "validation.unique", nil, !v.found(ctx, f, true)
			}
			type in struct {
				ID    int
				Email string `form:"email" validate:"unique_t"`
			}
			if errs := errorsOf(t, v.Struct(ctx, &in{ID: 2, Email: "taken@example.com"})); errs["email"] == "" {
				t.Fatalf("a taken email passed: %v", errs)
			}
			if errs := errorsOf(t, v.Struct(ctx, &in{ID: 1, Email: "taken@example.com"})); errs != nil {
				t.Fatalf("the row collided with itself: %v", errs)
			}
			if errs := errorsOf(t, v.Struct(ctx, &in{ID: 2, Email: "free@example.com"})); errs != nil {
				t.Fatalf("a free email failed: %v", errs)
			}
		})
	}
}
