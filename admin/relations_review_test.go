package admin

import (
	"context"
	"database/sql"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// The review of #293 (#172, part two): a delete form that posted to the
// update route, a has-many block that showed a refused foreign key, an
// order by a credential, and the mutants the first tests let through.
// Several are the reviewer's repros, kept as they were written.

// denyWhen refuses every query a rule matches.
func denyWhen(rules ...func(q Query) bool) Authorizer {
	return AuthorizerFunc(func(ctx Context, q Query) error {
		for _, r := range rules {
			if r(q) {
				return ErrForbidden
			}
		}
		return nil
	})
}

func countRows(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// An edit screen opened from a has-many row link carries ?return=, and its
// delete form was built as the form's action plus "/delete": the browser
// posted to /r/articles/2?return=authors%2F1/delete, the update route, with
// only the CSRF token, which set every writable column it had not posted to
// NULL or false and deleted nothing. The delete form has an action of its
// own now, and goes back to the return target too.
func TestTheDeleteFormAfterAReturnDeletes(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		p := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		p.Register(
			// title (NOT NULL) read only, so an update without it goes
			// through, as it did in the review.
			Resource{Model: Article{}, Table: "articles", FieldOverrides: map[string]Field{
				"title": {Label: "Title", ReadOnly: true},
			}},
			Resource{Model: Author{}, Table: "authors", HasMany: []HasMany{{
				Table: "articles", Resource: "articles", ForeignKey: "author_id", Columns: []string{"id", "title"},
			}}},
		)
		if err := p.audit.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		h := p.Handler("/admin")

		author := get(t, h, "/r/authors/1").Body.String()
		link := regexp.MustCompile(`href="(/admin/r/articles/2\?[^"]*)"`).FindStringSubmatch(author)
		if link == nil {
			t.Fatal("the block has no link to article 2")
		}
		edit := get(t, h, strings.TrimPrefix(html.UnescapeString(link[1]), "/admin")).Body.String()
		m := regexp.MustCompile(`<form method="POST" action="([^"]*)" data-confirm`).FindStringSubmatch(edit)
		if m == nil {
			t.Fatal("the edit screen has no delete form")
		}
		action := html.UnescapeString(m[1])
		if want := "/admin/r/articles/2/delete?return=authors%2F1"; action != want {
			t.Errorf("the delete form posts to %q, want %q", action, want)
		}

		out := post(t, h, strings.TrimPrefix(action, "/admin"), url.Values{})
		if out.Code != http.StatusSeeOther || out.Header().Get("Location") != "/admin/r/authors/1" {
			t.Errorf("the delete = %d to %q, want 303 to /admin/r/authors/1", out.Code, out.Header().Get("Location"))
		}
		if n := countRows(t, db, `SELECT COUNT(*) FROM articles WHERE id = 2`); n != 0 {
			t.Error("the delete form did not delete the row")
		}
		// A return to the record deleted goes to the list.
		if out := post(t, h, "/r/articles/3/delete?return=articles%2F3", url.Values{}); out.Header().Get("Location") != "/admin/r/articles" {
			t.Errorf("a delete returning to itself went to %q", out.Header().Get("Location"))
		}

		entries, err := p.audit.For(context.Background(), "articles", "2", 10)
		if err != nil {
			t.Fatal(err)
		}
		var actions []string
		for _, e := range entries {
			actions = append(actions, string(e.Action))
		}
		if len(actions) != 1 || actions[0] != string(ActionDelete) {
			t.Errorf("the audit trail of the deleted row is %v, want one delete", actions)
		}
	})
}
