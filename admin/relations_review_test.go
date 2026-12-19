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

// A has-many block says which rows point at this record, which is its
// foreign key column: shown only to someone who may read that column.
func TestHasManyNeedsTheForeignKeyToBeReadable(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		p := New(Config{DB: db, Driver: driver, Authorizer: denyWhen(func(q Query) bool {
			return q.Resource == "articles" && q.Field == "author_id"
		})})
		p.Register(
			Resource{Model: Article{}, Table: "articles"},
			Resource{Model: Author{}, Table: "authors", HasMany: []HasMany{{
				Table: "articles", Resource: "articles", ForeignKey: "author_id", Columns: []string{"id", "title"},
			}}},
		)
		h := p.Handler("/admin")
		if strings.Contains(get(t, h, "/r/articles/1").Body.String(), `id="author_id"`) {
			t.Fatal("setup: author_id should be refused on the article")
		}
		if body := get(t, h, "/r/authors/1").Body.String(); strings.Contains(body, "First post") {
			t.Error("the block shows the articles although articles.author_id may not be read")
		}
	})
}

// A has-many is not ordered by a column it may not show: a hidden one or
// one refused for any record falls back to the key, and a credential-named
// OrderBy is refused at registration (for a table the panel does not know,
// it would be ordered by and never shown).
func TestHasManyIsNeverOrderedByAColumnItCannotShow(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		mustExec(t, db, `UPDATE articles SET secret = 'b' WHERE id = 1`)
		mustExec(t, db, `UPDATE articles SET secret = 'c' WHERE id = 2`)
		mustExec(t, db, `UPDATE articles SET secret = 'a' WHERE id = 3`)

		order := func(body string) string {
			var out []string
			for _, m := range regexp.MustCompile(`(First|Second|Third) post`).FindAllStringSubmatch(body, -1) {
				out = append(out, m[1])
			}
			return strings.Join(out, ",")
		}
		build := func(h HasMany, a Authorizer) http.Handler {
			p := New(Config{DB: db, Driver: driver, Authorizer: a})
			p.Register(Resource{Model: Article{}, Table: "articles"}, Resource{Model: Author{}, Table: "authors", HasMany: []HasMany{h}})
			if err := p.Err(); err != nil {
				t.Fatal(err)
			}
			return p.Handler("/admin")
		}

		bodyRefusedOnNil := denyWhen(func(q Query) bool { return q.Resource == "articles" && q.Field == "body" && q.Record == nil })
		if got := order(get(t, build(HasMany{Table: "articles", Resource: "articles", ForeignKey: "author_id", Columns: []string{"title"}, OrderBy: "body"}, bodyRefusedOnNil), "/r/authors/1").Body.String()); got != "Third,Second,First" {
			t.Errorf("OrderBy a column refused for any record: order %s", got)
		}

		for _, registered := range []bool{true, false} {
			p := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
			if registered {
				p.Register(Resource{Model: Article{}, Table: "articles"})
			}
			p.Register(Resource{Model: Author{}, Table: "authors", HasMany: []HasMany{{Table: "articles", ForeignKey: "author_id", Columns: []string{"title"}, OrderBy: "secret"}}})
			if p.Err() == nil {
				t.Errorf("registered %v: OrderBy secret is accepted", registered)
			}
		}
	})
}

// The id in return is path-escaped: a ? or # in it is part of the id, not
// a query or fragment of the redirect. A control character, or a return
// longer than the cap, is no return at all.
func TestReturnEscapesTheIDAndRefusesTheOdd(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		h := testPanel(db, driver, AllowAll).Handler("/admin")
		for raw, want := range map[string]string{
			"authors/1?x=y":                         "/admin/r/authors/1%3Fx=y",
			"authors/1#top":                         "/admin/r/authors/1%23top",
			"authors/a b":                           "/admin/r/authors/a%20b",
			"authors/1\t":                           "/admin/r/articles",
			"authors/1\r\nSet-Cookie: x=1":          "/admin/r/articles",
			"authors/1\x7f":                         "/admin/r/articles",
			"authors/" + strings.Repeat("9", 600):   "/admin/r/articles",
			"authors/" + strings.Repeat("9", 70000): "/admin/r/articles",
		} {
			out := post(t, h, "/r/articles?return="+url.QueryEscape(raw), url.Values{"title": {"R"}, "author_id": {"1"}})
			if loc := out.Header().Get("Location"); loc != want {
				t.Errorf("return=%.20q (%d bytes) went to %q, want %q", raw, len(raw), loc, want)
			}
		}
		// Just under the cap is a return.
		ok := "authors/" + strings.Repeat("9", maxReturnLength-len("authors/"))
		if loc := post(t, h, "/r/articles?return="+url.QueryEscape(ok), url.Values{"title": {"R"}, "author_id": {"1"}}).Header().Get("Location"); loc != "/admin/r/"+ok {
			t.Errorf("a return of exactly maxReturnLength bytes went to %.40q", loc)
		}
	})
}
