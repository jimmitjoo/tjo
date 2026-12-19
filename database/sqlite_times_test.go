package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// oldTimes are the texts a SQLite time column can hold from before #389, one
// per row, and what each must read after the rewrite: what OpenDB writes now.
var oldTimes = []struct{ stored, want string }{
	// time.Now().String() in a named zone, with the monotonic reading.
	{"2026-12-19 20:26:46.019696802 +0100 CET m=+0.002167054", "2026-12-19 19:26:46.019696802+00:00"},
	{"2026-07-01 12:00:00 +0200 CEST", "2026-07-01 10:00:00+00:00"},
	{"2026-12-19 20:00:00.5 +0530 IST", "2026-12-19 14:30:00.5+00:00"},
	{"2026-12-19 19:26:46 +0000 UTC", "2026-12-19 19:26:46+00:00"},
	// A fixed-offset time (time.Parse of RFC 3339, JSON) prints its offset
	// twice, which the driver does not parse.
	{"2026-12-19 20:26:46.019696802 +0100 +0100 m=+0.5", "2026-12-19 19:26:46.019696802+00:00"},
	{"2026-12-19 20:26:46 -0330 -0330", "2026-12-19 23:56:46+00:00"},
	// CURRENT_TIMESTAMP: UTC, whole seconds, no offset.
	{"2026-12-19 19:26:37", "2026-12-19 19:26:37+00:00"},
	// Already rewritten.
	{"2026-12-19 19:26:37.12+00:00", "2026-12-19 19:26:37.12+00:00"},
}

func openRewriteTable(t *testing.T, decl, params string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "x.db")+params)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1) // the rewrite must not hold a read open while it writes
	if _, err := db.Exec(`CREATE TABLE tokens (id INTEGER PRIMARY KEY, expiry ` + decl + `, used_at ` + decl + `)`); err != nil {
		t.Fatal(err)
	}
	for _, o := range oldTimes {
		if _, err := db.Exec(`INSERT INTO tokens (expiry) VALUES (?)`, o.stored); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func storedTimes(t *testing.T, db *sql.DB, column string) []sql.NullString {
	t.Helper()
	rows, err := db.Query(`SELECT CAST(` + column + ` AS TEXT) FROM tokens ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []sql.NullString
	for rows.Next() {
		var s sql.NullString
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// Each old format becomes the one OpenDB writes now, NULLs stay NULL, and a
// second run changes nothing. The driver parses DATETIME columns and not TEXT
// ones, and it parses an offset-less value in the DSN's _timezone, which
// withTimeFormat keeps when the DSN sets one: CURRENT_TIMESTAMP's text is UTC
// whatever the connection says.
func TestRewriteSQLiteTimes(t *testing.T) {
	for _, c := range []struct{ name, decl, params string }{
		{"DATETIME", "DATETIME", ""},
		{"TEXT", "TEXT", ""},
		{"DATETIME in Stockholm", "DATETIME", "?_timezone=Europe/Stockholm"},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := openRewriteTable(t, c.decl, c.params)
			ctx := context.Background()

			n, err := RewriteSQLiteTimes(ctx, db, "tokens", "id", "expiry", "used_at")
			if err != nil {
				t.Fatal(err)
			}
			if n != len(oldTimes) {
				t.Errorf("rewrote %d values, want %d", n, len(oldTimes))
			}
			check := func() {
				for i, got := range storedTimes(t, db, "expiry") {
					if got.String != oldTimes[i].want {
						t.Errorf("%q became %q, want %q", oldTimes[i].stored, got.String, oldTimes[i].want)
					}
				}
				for i, got := range storedTimes(t, db, "used_at") {
					if got.Valid {
						t.Errorf("row %d: NULL used_at became %q", i+1, got.String)
					}
				}
			}
			check()

			if _, err := RewriteSQLiteTimes(ctx, db, "tokens", "id", "expiry", "used_at"); err != nil {
				t.Fatalf("second run: %v", err)
			}
			check()
		})
	}
}

// A value that is not a time stops the rewrite before anything is written,
// and says which row it was.
func TestRewriteSQLiteTimesRefusesWhatIsNotATime(t *testing.T) {
	db := openRewriteTable(t, "TEXT", "")
	if _, err := db.Exec(`INSERT INTO tokens (expiry) VALUES ('next tuesday')`); err != nil {
		t.Fatal(err)
	}
	_, err := RewriteSQLiteTimes(context.Background(), db, "tokens", "id", "expiry")
	if err == nil || !strings.Contains(err.Error(), "next tuesday") {
		t.Fatalf("err = %v, want one naming the value", err)
	}
	if got := storedTimes(t, db, "expiry")[0].String; got != oldTimes[0].stored {
		t.Errorf("a failed rewrite still changed row 1 to %q", got)
	}
}

func TestRewriteSQLiteTimesValidatesNames(t *testing.T) {
	db := openRewriteTable(t, "TEXT", "")
	for _, names := range [][]string{
		{"tokens; DROP TABLE tokens", "id", "expiry"},
		{"tokens", "id--", "expiry"},
		{"tokens", "id", "expiry, id"},
	} {
		if _, err := RewriteSQLiteTimes(context.Background(), db, names[0], names[1], names[2]); err == nil {
			t.Errorf("RewriteSQLiteTimes accepted %q", names)
		}
	}
}
