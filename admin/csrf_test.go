package admin

import (
	"database/sql"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

var postForm = regexp.MustCompile(`(?is)<form[^>]*method="POST".*?</form>`)

// Every POST form the panel renders carries the application's CSRF token.
// Without it, a panel mounted behind tjo's CSRF middleware refuses every
// write (#242).
func TestEveryPostFormCarriesTheCSRFToken(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		panel := New(Config{
			DB: db, Driver: driver, Authorizer: AllowAll, Title: "Test Admin",
			CSRFToken: func(*http.Request) string { return "tok-<123>" },
		})
		panel.Register(Resource{Model: Article{}, Table: "articles", RowActions: []RowAction{{
			Name: "feature", Bulk: true, Run: func(Context, string, map[string]any) error { return nil },
		}}}, Resource{Model: Author{}, Table: "authors"})
		h := panel.Handler("/admin")

		const field = `<input type="hidden" name="csrf_token" value="tok-&lt;123&gt;">`
		for _, path := range []string{"/r/articles", "/r/articles/new", "/r/articles/1"} {
			rec := get(t, h, path)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: %d", path, rec.Code)
			}
			forms := postForm.FindAllString(rec.Body.String(), -1)
			if len(forms) == 0 {
				t.Fatalf("%s rendered no POST form", path)
			}
			if path == "/r/articles/1" && !strings.Contains(rec.Body.String(), "/run/feature") {
				t.Fatalf("%s renders no action form", path)
			}
			for _, f := range forms {
				if !strings.Contains(f, field) {
					t.Errorf("%s: a POST form has no (escaped) CSRF token:\n%s", path, f[:min(len(f), 200)])
				}
			}
		}
	})
}

// Without a CSRFToken function nothing is rendered: a standalone panel relies
// on its cross-origin protection.
func TestNoCSRFFieldWithoutATokenFunction(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		h := testPanel(db, driver, AllowAll).Handler("/admin")
		if body := get(t, h, "/r/articles/1").Body.String(); strings.Contains(body, "csrf_token") {
			t.Error("a csrf_token field was rendered without a CSRFToken function")
		}
	})
}

// A custom page's own forms get the token through CSRFField.
func TestCustomPagesCanRenderTheCSRFField(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		panel := New(Config{
			DB: db, Driver: driver, Authorizer: AllowAll,
			CSRFToken: func(*http.Request) string { return "tok-page" },
		})
		panel.AddPage(Page{
			Path: "tools", Title: "Tools",
			Body: func(ctx Context) (Content, error) {
				return Content(`<form method="POST">`) + CSRFField(ctx) + Content(`</form>`), nil
			},
		})
		body := get(t, panel.Handler("/admin"), "/p/tools").Body.String()
		if !strings.Contains(body, `<input type="hidden" name="csrf_token" value="tok-page">`) {
			t.Errorf("CSRFField did not render the token:\n%s", body)
		}
		if got := CSRFField(Context{Context: t.Context(), Request: nil}); got != "" {
			t.Errorf("CSRFField outside a panel request = %q, want empty", got)
		}
	})
}
