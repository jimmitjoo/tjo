package main

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/database"
	_ "modernc.org/sqlite"
)

// sqliteNow is what a SQLite template writes for "now": the text OpenDB has
// the driver write for a time.Time (database.SQLiteTimeFormat), so that a row
// the column default wrote and a row the application wrote compare as the
// instants they are (#389). CURRENT_TIMESTAMP is UTC too, but whole seconds
// and without the offset, so it neither equals the driver's text for the same
// instant nor orders within a second.
const sqliteNow = `rtrim(rtrim(strftime('%Y-%m-%d %H:%M:%f', 'now'), '0'), '.') || '+00:00'`

func sqliteTemplates(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := fs.WalkDir(templateFS, "templates", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".sqlite.up.sql") {
			return err
		}
		b, err := templateFS.ReadFile(path)
		files[path] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 7 {
		t.Fatalf("found %d SQLite migration templates, want at least 7", len(files))
	}
	return files
}

// Every time a SQLite template has the database write, as a column default or
// in the commented updated_at trigger, is sqliteNow.
func TestSQLiteTemplatesWriteTheDriversTimeFormat(t *testing.T) {
	timeDefault := regexp.MustCompile(`(?m)\b(created_at|updated_at)\s+DATETIME[^,\n]*DEFAULT\s+(.*?),?\s*$`)
	for path, sql := range sqliteTemplates(t) {
		if strings.Contains(sql, "CURRENT_TIMESTAMP") {
			t.Errorf("%s writes CURRENT_TIMESTAMP; use %s", path, sqliteNow)
		}
		for _, m := range timeDefault.FindAllStringSubmatch(sql, -1) {
			if m[2] != "("+sqliteNow+")" {
				t.Errorf("%s: %s defaults to %s, want (%s)", path, m[1], m[2], sqliteNow)
			}
		}
	}
	if trigger := sqliteTemplates(t)["templates/migrations/migration.sqlite.up.sql"]; !strings.Contains(trigger, "SET updated_at = "+sqliteNow+" WHERE") {
		t.Errorf("the updated_at trigger in migration.sqlite.up.sql does not write %s", sqliteNow)
	}
}

// sqliteNow, given an instant instead of 'now', is that instant in
// database.SQLiteTimeFormat, at SQLite's millisecond precision.
func TestSQLiteNowIsTheDriversFormat(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	at := strings.Replace(sqliteNow, "'now'", "?", 1)
	for _, want := range []time.Time{
		time.Date(2026, 12, 19, 19, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 19, 19, 0, 0, 100_000_000, time.UTC),
		time.Date(2026, 12, 19, 19, 0, 0, 120_000_000, time.UTC),
		time.Date(2026, 12, 19, 19, 0, 10, 123_000_000, time.UTC),
	} {
		var got string
		if err := db.QueryRow("SELECT "+at, want.Format("2006-01-02 15:04:05.000")).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if w := want.Format(database.SQLiteTimeFormat); got != w {
			t.Errorf("the default writes %q for %v, the driver %q", got, want, w)
		}
	}
}
