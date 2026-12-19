package notify_test

import (
	"context"
	"database/sql"
	"os"
	"testing"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/notify"
)

// The database channel on the databases CI runs, where the DDL and the
// placeholders differ from SQLite.
func TestDatabaseChannelOnPostgresAndMySQL(t *testing.T) {
	for _, tc := range []struct{ name, env, driver, dialect string }{
		{"postgres", "TJO_TEST_POSTGRES_DSN", "pgx", "postgres"},
		{"mysql", "TJO_TEST_MYSQL_DSN", "mysql", "mysql"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if dsn == "" {
				t.Skipf("%s is not set", tc.env)
			}
			db := testdb.Open(t, tc.driver, dsn)

			app := &tjo.Tjo{Data: &tjo.DataService{}, Config: &config.Config{}}
			app.Data.DB.Pool = db
			app.Config.Database.Type = tc.dialect
			n := notify.New(app)
			ctx := context.Background()
			for i := 0; i < 2; i++ { // Migrate runs on every start
				if err := n.Migrate(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if err := n.Send(ctx, notify.Recipient{ID: "u1"}, onlyDatabase{}); err != nil {
				t.Fatal(err)
			}
			unread, err := n.Unread(ctx, "u1")
			if err != nil || len(unread) != 1 {
				t.Fatalf("unread = %+v, err = %v", unread, err)
			}
			if err := n.MarkRead(ctx, "u1", unread[0].ID); err != nil {
				t.Fatal(err)
			}
			if again, _ := n.Unread(ctx, "u1"); len(again) != 0 {
				t.Fatalf("unread after MarkRead = %+v", again)
			}
		})
	}
}

// In production the application often runs as a role that may read and write
// rows but not create anything. Once the table exists, Migrate must not need
// more than that.
func TestMigrateWithARowsOnlyRoleOnPostgres(t *testing.T) {
	dsn := os.Getenv("TJO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TJO_TEST_POSTGRES_DSN is not set")
	}
	dsn = testdb.Postgres(t, dsn)
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	ctx := context.Background()

	app := &tjo.Tjo{Data: &tjo.DataService{}, Config: &config.Config{}}
	app.Data.DB.Pool, app.Config.Database.Type = admin, "postgres"
	if err := notify.New(app).Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	// The role may read and write rows but not create anything.
	role, roleDSN := testdb.PostgresRole(t, dsn)
	if _, err := admin.Exec("GRANT SELECT, INSERT, UPDATE ON tjo_notifications TO " + role); err != nil {
		t.Fatal(err)
	}
	rowsOnly, err := sql.Open("pgx", roleDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer rowsOnly.Close()

	limited := &tjo.Tjo{Data: &tjo.DataService{}, Config: &config.Config{}}
	limited.Data.DB.Pool, limited.Config.Database.Type = rowsOnly, "postgres"
	if err := notify.New(limited).Migrate(ctx); err != nil {
		t.Fatalf("Migrate as a rows-only role on an existing table: %v", err)
	}
}
