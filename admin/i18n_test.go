package admin

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/i18n"
	"golang.org/x/text/language"
)

// The panel in Swedish, from a header, with no application code involved.
func TestTheAdminPanelTranslates(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		catalogue := i18n.NewWithFramework(language.English)
		catalogue.SetString(language.Swedish, "admin.new", "Ny")
		catalogue.SetString(language.Swedish, "admin.search", "Sök")
		catalogue.SetString(language.Swedish, "admin.data", "Data")
		catalogue.Set(language.Swedish, "admin.records", i18n.Message{
			One: "{count} post", Other: "{count} poster",
		})
		catalogue.SetString(language.Swedish, "admin.field.articles.title", "Rubrik")
		catalogue.SetString(language.Swedish, "admin.resource.articles", "Artiklar")

		h := catalogue.Middleware(testPanel(db, driver, AllowAll).Handler("/admin"))

		r := httptest.NewRequest("GET", "/r/articles", nil)
		r.Header.Set("Accept-Language", "sv")

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)

		body := rec.Body.String()

		for _, want := range []string{
			`lang="sv"`,
			">Ny<",     // the New button
			"3 poster", // the plural form, from the Swedish catalogue
			"Rubrik",   // the column label, overriding humanise()
			"Artiklar", // the resource name
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the Swedish panel does not contain %q", want)
			}
		}

		// An untranslated key falls back to English rather than to the key.
		if strings.Contains(body, "admin.") {
			t.Error("a raw message key reached the page")
		}
	})
}

// Right-to-left is not a translation, it is a layout. An Arabic operator gets
// a mirrored panel or an unusable one.
func TestTheAdminPanelMirrorsForRightToLeft(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		catalogue := i18n.NewWithFramework(language.English)
		catalogue.SetString(language.Arabic, "admin.new", "جديد")

		h := catalogue.Middleware(testPanel(db, driver, AllowAll).Handler("/admin"))

		r := httptest.NewRequest("GET", "/r/articles", nil)
		r.Header.Set("Accept-Language", "ar")

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)

		body := rec.Body.String()

		if !strings.Contains(body, `dir="rtl"`) {
			t.Error("the Arabic panel is not marked right-to-left")
		}
		if !strings.Contains(body, "جديد") {
			t.Error("the Arabic label is missing")
		}

		// The stylesheet must use logical properties, or `dir` changes the
		// text direction and leaves the chrome where it was. It is served,
		// not inlined, so it is read from where the page links it.
		css := get(t, h, "/_static/panel.css").Body.String()
		if !strings.Contains(css, "border-inline-start") {
			t.Fatal("the stylesheet was not served")
		}
		physical := regexp.MustCompile(`(?i)(?:^|[^-\w])(?:(?:margin|padding|border)-(?:left|right)(?:-\w+)?\s*:|(?:left|right)\s*:|float\s*:\s*(?:left|right)|text-align\s*:\s*(?:left|right)|clear\s*:\s*(?:left|right))`)
		for name, src := range map[string]string{"page": body, "stylesheet": css} {
			for _, m := range physical.FindAllString(src, -1) {
				t.Errorf("the %s still uses the physical property %q, so it does not mirror", name, strings.TrimSpace(m))
			}
		}
	})
}

// Without a middleware the panel still renders, in the fallback language.
// Translating is never a precondition for serving.
func TestTheAdminPanelRendersWithoutAnyLocaleConfigured(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		rec := get(t, testPanel(db, driver, AllowAll).Handler("/admin"), "/r/articles")

		if rec.Code != http.StatusOK {
			t.Fatalf("%d", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, ">New<") || !strings.Contains(body, "3 records") {
			t.Errorf("the untranslated panel is not in English:\n%s", body[:min(len(body), 600)])
		}
	})
}

// A bulk action's confirmation is the catalogue's admin.bulk_action_confirm,
// with the label, or the action's own Question (#277). It used to be fixed
// English, the one sentence a translated panel could not translate. A row
// action's is admin.action_confirm, and the screens after an action say
// what happened in the catalogue's words too.
func TestActionQuestionsAndResultsTranslate(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		catalogue := i18n.NewWithFramework(language.English)
		catalogue.SetString(language.Swedish, "admin.bulk_action_confirm", "{label} de markerade?")
		catalogue.SetString(language.Swedish, "admin.action_confirm", "{label}: {resource}, säkert?")
		catalogue.SetString(language.Swedish, "admin.action_ran", "{label} är gjort.")
		catalogue.SetString(language.Swedish, "admin.bulk_ran", "{label}: {ok} klara, {failed} misslyckade, {skipped} hoppade över.")

		noop := func(Context, []string) error { return nil }
		panel := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		panel.Register(Resource{Model: Article{}, Table: "articles", Singular: "artikel",
			BulkActions: []BulkAction{
				{Name: "publish", Label: "Publicera", Confirm: true, Run: noop},
				{Name: "archive", Label: "Arkivera", Confirm: true, Question: "Arkivera dem, på riktigt?", Run: noop},
				{Name: "touch", Label: "Rör", Question: "Not asked without Confirm", Run: noop},
			},
			RowActions: []RowAction{{Name: "feature", Label: "Lyft fram", Confirm: true, Bulk: true,
				Run: func(Context, string, map[string]any) error { return nil }}},
		})
		h := catalogue.Middleware(panel.Handler("/admin"))
		swedish := func(path string) string {
			r := httptest.NewRequest("GET", path, nil)
			r.Header.Set("Accept-Language", "sv")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			return rec.Body.String()
		}

		list := swedish("/r/articles")
		for _, want := range []string{
			`data-confirm="Publicera de markerade?"`,
			`data-confirm="Arkivera dem, på riktigt?"`,
			`data-confirm="Lyft fram de markerade?"`,
		} {
			if !strings.Contains(list, want) {
				t.Errorf("the Swedish list does not contain %s", want)
			}
		}
		if strings.Contains(list, `the selected records?"`) || strings.Contains(list, "Not asked") {
			t.Error("the list asks in fixed English, or asks without Confirm")
		}
		if record := swedish("/r/articles/2"); !strings.Contains(record, `data-confirm="Lyft fram: artikel, säkert?"`) {
			t.Error("the record's screen does not ask in Swedish")
		}
		if record := swedish("/r/articles/2?ran=feature"); !strings.Contains(record, "Lyft fram är gjort.") {
			t.Error("the record's screen does not report the action in Swedish")
		}
		if list := swedish("/r/articles?ran=publish&ok=2&failed=1&skipped=0"); !strings.Contains(list, "Publicera: 2 klara, 1 misslyckade, 0 hoppade över.") {
			t.Error("the list does not report the bulk action in Swedish")
		}
	})
}
