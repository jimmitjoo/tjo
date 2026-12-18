package notify_test

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"testing"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/config"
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
			db, err := sql.Open(tc.driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.Exec("DROP TABLE IF EXISTS tjo_notifications")
			defer db.Exec("DROP TABLE IF EXISTS tjo_notifications")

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
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	ctx := context.Background()
	admin.Exec("DROP TABLE IF EXISTS tjo_notifications")
	defer admin.Exec("DROP TABLE IF EXISTS tjo_notifications")

	app := &tjo.Tjo{Data: &tjo.DataService{}, Config: &config.Config{}}
	app.Data.DB.Pool, app.Config.Database.Type = admin, "postgres"
	if err := notify.New(app).Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	admin.Exec("DROP ROLE IF EXISTS tjo_rows_only")
	if _, err := admin.Exec("CREATE ROLE tjo_rows_only LOGIN PASSWORD 'rows'"); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec("DROP ROLE IF EXISTS tjo_rows_only")
	defer admin.Exec("REVOKE ALL ON tjo_notifications FROM tjo_rows_only")
	admin.Exec("REVOKE CREATE ON SCHEMA public FROM PUBLIC")
	if _, err := admin.Exec("GRANT SELECT, INSERT, UPDATE ON tjo_notifications TO tjo_rows_only"); err != nil {
		t.Fatal(err)
	}

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("tjo_rows_only", "rows")
	rowsOnly, err := sql.Open("pgx", u.String())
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
