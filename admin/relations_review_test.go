package admin

import (
	"context"
	"database/sql"
	"fmt"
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

// For a table the panel does not know, OrderBy is the order.
func TestAnUnregisteredHasManyIsOrderedByOrderBy(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		p := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		p.Register(Resource{Model: Author{}, Table: "authors", HasMany: []HasMany{{
			Table: "articles", ForeignKey: "author_id", Columns: []string{"title"}, OrderBy: "title", Desc: true, Limit: 2,
		}}})
		body := get(t, p.Handler("/admin"), "/r/authors/1").Body.String()
		if !strings.Contains(body, "Third post") || strings.Contains(body, "First post") {
			t.Error("OrderBy title, descending, did not order an unregistered table before the limit")
		}
	})
}

// A row of a block says Edit to whoever may update it and View to anyone
// else, as the list does.
func TestHasManyRowsSayEditOnlyWhereTheyMayBeUpdated(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		build := func(a Authorizer) string {
			p := New(Config{DB: db, Driver: driver, Authorizer: a})
			p.Register(Resource{Model: Article{}, Table: "articles"}, Resource{Model: Author{}, Table: "authors", HasMany: []HasMany{{
				Table: "articles", ForeignKey: "author_id", Columns: []string{"title"},
			}}})
			return get(t, p.Handler("/admin"), "/r/authors/1").Body.String()
		}
		row := regexp.MustCompile(`href="/admin/r/articles/3\?[^"]*">([A-Za-z]+)</a>`)
		label := func(body string) string {
			if m := row.FindStringSubmatch(body); m != nil {
				return m[1]
			}
			return ""
		}
		if got := label(build(AllowAll)); got != "Edit" {
			t.Errorf("an updatable row says %q, want Edit", got)
		}
		noThird := denyWhen(func(q Query) bool {
			return q.Resource == "articles" && q.Action == ActionUpdate && q.Record != nil && display(q.Record["title"]) == "Third post"
		})
		if got := label(build(noThird)); got != "View" {
			t.Errorf("a row the person may not update says %q, want View", got)
		}
	})
}

// Add is shown only to someone who may create the related resource as a
// whole (not just write its foreign key), and never into a ReadOnly one.
func TestAddNeedsCreateOnARelatedResourceThatIsNotReadOnly(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		build := func(articles Resource, a Authorizer) http.Handler {
			p := New(Config{DB: db, Driver: driver, Authorizer: a})
			p.Register(articles, Resource{Model: Author{}, Table: "authors", HasMany: []HasMany{{Table: "articles", Resource: "articles", ForeignKey: "author_id", Add: true}}})
			return p.Handler("/admin")
		}
		articles := Resource{Model: Article{}, Table: "articles"}

		noCreate := denyWhen(func(q Query) bool { return q.Resource == "articles" && q.Action == ActionCreate && q.Field == "" })
		h := build(articles, noCreate)
		if strings.Contains(get(t, h, "/r/authors/1").Body.String(), "Add Article") {
			t.Error("Add is shown without ActionCreate")
		}
		if rec := get(t, h, "/r/articles/new?author_id=1"); rec.Code != http.StatusForbidden {
			t.Errorf("the new form without ActionCreate = %d", rec.Code)
		}

		readOnly := articles
		readOnly.ReadOnly = true
		if strings.Contains(get(t, build(readOnly, AllowAll), "/r/authors/1").Body.String(), "Add Article") {
			t.Error("Add is shown into a ReadOnly resource")
		}
		if !strings.Contains(get(t, build(articles, AllowAll), "/r/authors/1").Body.String(), "Add Article") {
			t.Error("precondition: Add is shown when allowed")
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

// A belongs-to into a table the panel does not know is labelled for the
// keys on the page however many rows it has, and past the limit is a key
// input with the current label.
func TestAnUnregisteredRelationIsLabelledPastTheLimit(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		names := make([]string, 500)
		for i := range names {
			names[i] = fmt.Sprintf("Author %03d", i+1)
		}
		addAuthors(t, db, names...)
		addAuthors(t, db, "Zz last")
		last := authorID(t, db, "Zz last")
		mustExec(t, db, fmt.Sprintf(`UPDATE articles SET author_id = %d WHERE title = 'First post'`, last))

		// Only articles: authors is a table the panel knows nothing about.
		p := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		p.Register(Resource{Model: Article{}, Table: "articles"})
		h := p.Handler("/admin")

		if !strings.Contains(get(t, h, "/r/articles").Body.String(), "Zz last") {
			t.Error("the list does not label a key past the first 500 rows of an unregistered table")
		}
		edit := get(t, h, "/r/articles/1").Body.String()
		if strings.Contains(edit, `<select id="author_id"`) || !strings.Contains(edit, fmt.Sprintf(`name="author_id" value="%d"`, last)) {
			t.Error("an unregistered relation past the limit is not a key input")
		}
		if !strings.Contains(edit, "Zz last") {
			t.Error("the key input does not show the current label")
		}
	})
}

// A belongs-to the form shows read only shows the related row's label, to
// whoever may read it, and the key to anyone else.
func TestAReadOnlyBelongsToShowsItsLabel(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		build := func(a Authorizer) string {
			p := New(Config{DB: db, Driver: driver, Authorizer: a})
			p.Register(
				Resource{Model: Article{}, Table: "articles", FieldOverrides: map[string]Field{
					"author_id": {Kind: KindSelect, Label: "Author", ReadOnly: true, Relation: &BelongsTo{Table: "authors", Key: "id", Label: "name"}},
				}},
				Resource{Model: Author{}, Table: "authors"},
			)
			return get(t, p.Handler("/admin"), "/r/articles/1").Body.String()
		}
		if body := build(AllowAll); !strings.Contains(body, `<div class="ro" id="author_id">Ada</div>`) {
			t.Error("a read-only belongs-to does not show the related row's label")
		}
		noName := denyWhen(func(q Query) bool { return q.Resource == "authors" && q.Field == "name" })
		if body := build(noName); !strings.Contains(body, `<div class="ro" id="author_id">1</div>`) || strings.Contains(body, "Ada") {
			t.Error("a read-only belongs-to shows a label its column refuses")
		}
	})
}

// Two resources on one table are one row: a delete of drafts/3 that
// returns to articles/3 returns to the row it deleted, and goes to the
// list instead.
func TestADeleteNeverReturnsToTheRowItDeleted(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		p := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		p.Register(
			Resource{Model: Article{}, Table: "articles"},
			Resource{Model: Article{}, Table: "articles", Name: "drafts"},
			Resource{Model: Author{}, Table: "authors"},
		)
		h := p.Handler("/admin")
		for path, want := range map[string]string{
			"/r/drafts/3/delete?return=articles%2F3": "/admin/r/drafts",
			"/r/drafts/2/delete?return=authors%2F2":  "/admin/r/authors/2",
			"/r/drafts/1/delete?return=articles%2F2": "/admin/r/articles/2",
		} {
			if loc := post(t, h, path, url.Values{}).Header().Get("Location"); loc != want {
				t.Errorf("%s went to %q, want %q", path, loc, want)
			}
		}
	})
}

// A has-many over a registered resource is shown only to whoever may read
// its foreign key, so a foreign key the resource does not show (Hidden, or
// not one of its fields) would be a block nobody ever sees: an error from
// Err instead of a silent nothing.
func TestAHasManyOnAForeignKeyTheResourceDoesNotShowIsAnError(t *testing.T) {
	for name, articles := range map[string]Resource{
		"hidden":  {Model: Article{}, Table: "articles", FieldOverrides: map[string]Field{"author_id": {Hidden: true}}},
		"missing": {Model: Author{}, Table: "articles"},
	} {
		for _, named := range []string{"", "articles"} {
			p := New(Config{Authorizer: AllowAll})
			p.Register(articles, Resource{Model: Author{}, Table: "authors", HasMany: []HasMany{{
				Table: "articles", Resource: named, ForeignKey: "author_id",
			}}})
			if err := p.Err(); err == nil || !strings.Contains(err.Error(), "author_id") {
				t.Errorf("%s, resource %q: Err = %v, want an error naming author_id", name, named, err)
			}
		}
	}
	// A table the panel does not know has no rule to ask: no error.
	p := New(Config{Authorizer: AllowAll})
	p.Register(Resource{Model: Author{}, Table: "authors", HasMany: []HasMany{{Table: "articles", ForeignKey: "author_id", OrderBy: "id"}}})
	if err := p.Err(); err != nil {
		t.Errorf("an unregistered table: %v", err)
	}
}
