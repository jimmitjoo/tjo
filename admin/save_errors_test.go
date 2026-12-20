package admin

import (
	"bytes"
	"database/sql"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/i18n"
	"golang.org/x/text/language"
)

// The text of a database error names tables, columns and constraints, and
// the panel showed it on the form when an insert or update failed, and on
// the page when anything else did (#300). It is logged instead, and the page
// says the record was not saved.
func TestASaveThatFailsShowsNoDatabaseText(t *testing.T) {
	const marker = "tjo_secret_constraint_on_authors_name"

	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "admin.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`)
	mustExec(t, db, `CREATE TABLE articles (id INTEGER PRIMARY KEY AUTOINCREMENT, title TEXT NOT NULL, body TEXT, author_id INTEGER, views INTEGER DEFAULT 0, rating REAL DEFAULT 0, published INTEGER DEFAULT 0, secret TEXT, published_at DATETIME, created_at DATETIME)`)
	mustExec(t, db, `INSERT INTO authors (name) VALUES ('Ada')`)
	mustExec(t, db, `CREATE TRIGGER no_insert BEFORE INSERT ON authors BEGIN SELECT RAISE(ABORT, '`+marker+`'); END`)
	mustExec(t, db, `CREATE TRIGGER no_update BEFORE UPDATE ON authors BEGIN SELECT RAISE(ABORT, '`+marker+`'); END`)

	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	h := testPanel(db, "sqlite", AllowAll).Handler("/admin")

	for name, path := range map[string]string{"create": "/r/authors", "update": "/r/authors/1"} {
		t.Run(name, func(t *testing.T) {
			logged.Reset()
			rec := post(t, h, path, url.Values{"name": {"Grace"}})
			body := rec.Body.String()
			if strings.Contains(body, marker) {
				t.Errorf("the database's error text reached the page (%d):\n%s", rec.Code, body)
			}
			if !strings.Contains(body, "was not saved") {
				t.Errorf("the page does not say the record was not saved (%d):\n%s", rec.Code, body)
			}
			if !strings.Contains(logged.String(), marker) {
				t.Errorf("the error is not in the server's log:\n%s", logged.String())
			}
		})
	}

	t.Run("anything else", func(t *testing.T) {
		logged.Reset()
		db.Close()
		// The new article's form reads the authors to choose from, and
		// that went through Panel.fail, which wrote the error as the page.
		rec := get(t, h, "/r/articles/new")
		if body := rec.Body.String(); strings.Contains(body, "sql:") || strings.Contains(body, "closed") {
			t.Errorf("the error's text reached the page (%d): %s", rec.Code, body)
		}
		if !strings.Contains(logged.String(), "database is closed") {
			t.Errorf("the error is not in the server's log:\n%s", logged.String())
		}
	})
}

// The checkbox on each row of the list said "Select 3" in every language.
func TestTheRowCheckboxIsLabelledInTheReadersLanguage(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		catalogue := i18n.NewWithFramework(language.English)
		catalogue.SetString(language.Swedish, "admin.select_row", "Välj {id}")
		h := catalogue.Middleware(testPanel(db, driver, AllowAll).Handler("/admin"))

		r := httptest.NewRequest("GET", "/r/articles", nil)
		r.Header.Set("Accept-Language", "sv")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		body := rec.Body.String()

		if !strings.Contains(body, `name="ids"`) {
			t.Fatalf("the list has no row checkboxes:\n%s", body)
		}
		if regexp.MustCompile(`aria-label="Select \d`).MatchString(body) {
			t.Error("a row checkbox is still labelled in English")
		}
		if !strings.Contains(body, `aria-label="Välj `) {
			t.Error("a row checkbox is not labelled from the catalogue")
		}
	})
}
