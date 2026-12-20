package tjo

import (
	"context"
	"database/sql"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/database"
)

// openSQLiteTokens is a SQLite database opened the way an application opens
// it, with a tokens table whose expiry the generated auth code filters on.
func openSQLiteTokens(t *testing.T) *sql.DB {
	t.Helper()
	db, err := (&Tjo{}).OpenDB(context.Background(), "sqlite", filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE tokens (id INTEGER PRIMARY KEY, expiry DATETIME)`); err != nil {
		t.Fatal(err)
	}
	return db
}

// stillValid counts the tokens a query for "expiry > now" finds.
func stillValid(t *testing.T, db *sql.DB, now time.Time) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM tokens WHERE expiry > ?`, now).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// SQLite has no time type, so every comparison on a time column compares
// text. The text OpenDB stores must therefore sort as the instants do: UTC,
// one format, no zone name and no monotonic reading (#389).
func TestOpenDBStoresSQLiteTimesAsSortableUTCText(t *testing.T) {
	db := openSQLiteTokens(t)
	cet := time.FixedZone("CET", 3600)
	for _, at := range []time.Time{
		time.Now(),
		time.Date(2026, 12, 19, 20, 0, 0, 0, cet),
		time.Date(2026, 12, 19, 20, 0, 0, 120_000_000, cet),
	} {
		if _, err := db.Exec(`INSERT INTO tokens (expiry) VALUES (?)`, at); err != nil {
			t.Fatal(err)
		}
	}

	rows, err := db.Query(`SELECT CAST(expiry AS TEXT), expiry FROM tokens ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	format := regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(\.\d*[1-9])?\+00:00$`)
	for rows.Next() {
		var raw string
		var back time.Time
		if err := rows.Scan(&raw, &back); err != nil {
			t.Fatal(err)
		}
		if !format.MatchString(raw) {
			t.Errorf("stored %q, want UTC text like 2026-12-19 19:00:00.12+00:00", raw)
		}
		if back.Location() != time.UTC {
			t.Errorf("%q read back in %v, want UTC", raw, back.Location())
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// A token that expired at 00:30 UTC on the night the clocks go back, checked
// at 01:15 UTC: as zone text, "02:30 +0200" sorts after "02:15 +0100".
func TestOpenDBSQLiteExpiryAcrossDST(t *testing.T) {
	stockholm, err := time.LoadLocation("Europe/Stockholm")
	if err != nil {
		t.Skip(err)
	}
	db := openSQLiteTokens(t)
	expiry := time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC).In(stockholm) // 02:30 CEST
	now := time.Date(2026, 10, 25, 1, 15, 0, 0, time.UTC).In(stockholm)    // 02:15 CET
	if _, err := db.Exec(`INSERT INTO tokens (expiry) VALUES (?)`, expiry); err != nil {
		t.Fatal(err)
	}
	if n := stillValid(t, db, now); n != 0 {
		t.Errorf("a token that expired 45 minutes ago is still valid (count=%d)", n)
	}
}

// A token written by a process in one zone and checked by a process in
// another: a container with TZ=UTC checks what a developer's machine wrote.
func TestOpenDBSQLiteExpiryAcrossZones(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Skip(err)
	}
	db := openSQLiteTokens(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	expiry := now.Add(-time.Hour).In(tokyo) // an hour ago, as 20:00 +0900
	if _, err := db.Exec(`INSERT INTO tokens (expiry) VALUES (?)`, expiry); err != nil {
		t.Fatal(err)
	}
	if n := stillValid(t, db, now); n != 0 {
		t.Errorf("a token that expired an hour ago is still valid in another zone (count=%d)", n)
	}
}

// A DSN that names its own time format or zone keeps it; the other of the
// two is still added.
func TestWithTimeFormatKeepsTheDSNsOwnSetting(t *testing.T) {
	for _, tc := range []struct{ dsn, want string }{
		{"app.db", "app.db?_time_format=sqlite&_timezone=UTC"},
		{"app.db?_pragma=busy_timeout(5000)", "app.db?_pragma=busy_timeout(5000)&_time_format=sqlite&_timezone=UTC"},
		{"app.db?_time_format=datetime", "app.db?_time_format=datetime&_timezone=UTC"},
		{"app.db?_timezone=Europe/Stockholm", "app.db?_timezone=Europe/Stockholm&_time_format=sqlite"},
		{"app.db?_timezone=UTC&_time_format=sqlite", "app.db?_timezone=UTC&_time_format=sqlite"},
	} {
		if got := withTimeFormat(tc.dsn); got != tc.want {
			t.Errorf("withTimeFormat(%q) = %q, want %q", tc.dsn, got, tc.want)
		}
	}
}

// A row the application writes in its own zone a second ago, then a row the
// column default writes now: Recent puts the later one first. The default is the
// one the SQLite migration templates use.
func TestOpenDBSQLiteRecentOrdersAppAndDefaultTimes(t *testing.T) {
	stockholm, err := time.LoadLocation("Europe/Stockholm")
	if err != nil {
		t.Skip(err)
	}
	db, err := (&Tjo{}).OpenDB(context.Background(), "sqlite", filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE posts (id INTEGER PRIMARY KEY, name TEXT,
		created_at DATETIME NOT NULL DEFAULT (rtrim(rtrim(strftime('%Y-%m-%d %H:%M:%f', 'now'), '0'), '.') || '+00:00'))`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// A second before the default's "now", in the application's zone.
	if _, err := database.NewQueryBuilder(db).Table("posts").
		Insert(ctx, map[string]any{"name": "app", "created_at": time.Now().Add(-time.Second).In(stockholm)}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO posts (name) VALUES ('default')`); err != nil {
		t.Fatal(err)
	}

	type post struct {
		Name string `db:"name"`
	}
	got, err := database.All[post](ctx, database.NewQueryBuilder(db).Table("posts").Select("name").Scope(database.Recent))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "default" {
		t.Errorf("Recent = %v, want the default's later row first", got)
	}
}
