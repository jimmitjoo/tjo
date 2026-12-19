package admin

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// The tests in this file are relations (#172, part two): belongs-to labels
// and dropdowns past their limit, has-many blocks judged, ordered and
// linked by their resource, the Add button and the return it comes back
// to, and Field.Format.

// addAuthors inserts names into authors in one statement.
func addAuthors(t *testing.T, db *sql.DB, names ...string) {
	t.Helper()
	values := make([]string, len(names))
	for i, name := range names {
		values[i] = "('" + name + "')"
	}
	mustExec(t, db, `INSERT INTO authors (name) VALUES `+strings.Join(values, ", "))
}

func authorID(t *testing.T, db *sql.DB, name string) int {
	t.Helper()
	var id int
	if err := db.QueryRow(`SELECT id FROM authors WHERE name = '` + name + `'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// A list labelled its belongs-to column from the first 500 rows of the
// related table, so a row pointing at the 501st showed a bare id. The
// labels are now read for the keys on the page, however many rows the
// related table has; and the edit screen, which cannot offer 501 rows as a
// dropdown, offers a key input with the current label beside it.
func TestListLabelsBeyondTheOptionLimit(t *testing.T) {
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

		h := testPanel(db, driver, AllowAll).Handler("/admin")

		if list := get(t, h, "/r/articles").Body.String(); !strings.Contains(list, "Zz last") {
			t.Error("the list does not label a key past the first 500 related rows")
		}

		edit := get(t, h, "/r/articles/1").Body.String()
		if strings.Contains(edit, `<select id="author_id"`) {
			t.Error("a relation with more rows than DefaultOptionsLimit is a dropdown")
		}
		if !strings.Contains(edit, fmt.Sprintf(`name="author_id" value="%d"`, last)) {
			t.Error("the key input lacks the current key")
		}
		if !strings.Contains(edit, "Zz last") {
			t.Error("the key input does not show the current row's label")
		}
	})
}

// BelongsTo.Limit is where the dropdown stops: past it, a key input, with
// the current label only for someone who may read it, and a posted key
// checked as before.
func TestBelongsToOverTheLimitRendersAKeyInput(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		addAuthors(t, db, "Bea", "Cy")

		build := func(limit int, a Authorizer) http.Handler {
			p := New(Config{DB: db, Driver: driver, Authorizer: a})
			p.Register(
				Resource{Model: Article{}, Table: "articles", FieldOverrides: map[string]Field{
					"author_id": {Kind: KindSelect, Label: "Author", Relation: &BelongsTo{Table: "authors", Key: "id", Label: "name", Limit: limit}},
				}},
				Resource{Model: Author{}, Table: "authors"},
			)
			return p.Handler("/admin")
		}

		under := get(t, build(3, AllowAll), "/r/articles/1").Body.String()
		if !strings.Contains(under, `<select id="author_id"`) || !strings.Contains(under, ">Cy<") {
			t.Error("three rows under a limit of three are not a dropdown")
		}

		h := build(2, AllowAll)
		over := get(t, h, "/r/articles/1").Body.String()
		if strings.Contains(over, `<select id="author_id"`) {
			t.Error("three rows over a limit of two are a dropdown")
		}
		if !strings.Contains(over, `name="author_id" value="1"`) || !strings.Contains(over, "Ada") {
			t.Error("the key input lacks the current key or its label")
		}
		if strings.Contains(over, ">Cy<") || strings.Contains(over, "Bea") {
			t.Error("the key input lists other rows")
		}

		if out := post(t, h, "/r/articles/1", url.Values{"title": {"Moved"}, "author_id": {fmt.Sprint(authorID(t, db, "Cy"))}}); out.Code != http.StatusSeeOther {
			t.Errorf("a key that exists = %d, want 303", out.Code)
		}
		if out := post(t, h, "/r/articles/1", url.Values{"title": {"Moved"}, "author_id": {"9999"}}); out.Code != http.StatusUnprocessableEntity {
			t.Errorf("a key that does not exist = %d, want 422", out.Code)
		}

		// A key in a create form's URL that the column cannot hold is a form
		// without a label beside it, not an error.
		if res := get(t, h, "/r/articles/new?author_id=abc"); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `name="author_id" value="abc"`) {
			t.Errorf("a prefilled key the column cannot hold = %d", res.Code)
		}

		noLabel := build(2, AuthorizerFunc(func(ctx Context, q Query) error {
			if q.Resource == "authors" && q.Field == "name" {
				return ErrForbidden
			}
			return nil
		}))
		if body := get(t, noLabel, "/r/articles/2").Body.String(); strings.Contains(body, "Ada") {
			t.Error("the key input shows a label its column refuses")
		}
	})
}

// A has-many block with a Resource is that resource's: listed only where it
// may be, its rows only those it lets the person View, ordered before the
// limit cuts them (the key, descending, unless OrderBy says otherwise, and
// never by a column the person may not read), and each row a link to its
// screen there.
func TestHasManyOrdersLinksAndFiltersRows(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		build := func(h HasMany, a Authorizer) http.Handler {
			p := New(Config{DB: db, Driver: driver, Authorizer: a})
			p.Register(
				// Two resources on one table: without Resource, the block
				// would be judged by the first.
				Resource{Model: Article{}, Table: "articles", Name: "drafts"},
				Resource{Model: Article{}, Table: "articles", Name: "posts"},
				Resource{Model: Author{}, Table: "authors", HasMany: []HasMany{h}},
			)
			if err := p.Err(); err != nil {
				t.Fatal(err)
			}
			return p.Handler("/admin")
		}
		noDrafts := AuthorizerFunc(func(ctx Context, q Query) error {
			if q.Resource == "drafts" {
				return ErrForbidden
			}
			return nil
		})
		block := HasMany{Title: "Posts", Table: "articles", Resource: "posts", ForeignKey: "author_id", Columns: []string{"id", "title"}, Limit: 2}

		newest := get(t, build(block, noDrafts), "/r/authors/1").Body.String()
		for _, want := range []string{"Third post", "Second post", `href="/admin/r/posts/3?return=authors%2f1"`, `href="/admin/r/posts/2?return=authors%2f1"`} {
			if !strings.Contains(strings.ToLower(newest), strings.ToLower(want)) {
				t.Errorf("the block by default lacks %q", want)
			}
		}
		if strings.Contains(newest, "First post") {
			t.Error("the block is not ordered by the key, descending, before the limit")
		}

		byTitle := block
		byTitle.OrderBy = "title"
		if body := get(t, build(byTitle, noDrafts), "/r/authors/1").Body.String(); !strings.Contains(body, "First post") || strings.Contains(body, "Third post") {
			t.Error("OrderBy title, ascending, did not come before the limit")
		}

		// The order is a little of the column: a title the person may not
		// read orders nothing, and the key does instead.
		noTitle := AuthorizerFunc(func(ctx Context, q Query) error {
			if q.Resource == "drafts" || (q.Resource == "posts" && q.Field == "title") {
				return ErrForbidden
			}
			return nil
		})
		if body := get(t, build(byTitle, noTitle), "/r/authors/1").Body.String(); !strings.Contains(body, "/admin/r/posts/3") || strings.Contains(body, "/admin/r/posts/1") {
			t.Error("the block was ordered by a column the person may not read")
		}

		noThird := AuthorizerFunc(func(ctx Context, q Query) error {
			if q.Resource == "drafts" {
				return ErrForbidden
			}
			if q.Resource == "posts" && q.Action == ActionView && q.Record != nil && display(q.Record["title"]) == "Third post" {
				return ErrForbidden
			}
			return nil
		})
		body := get(t, build(block, noThird), "/r/authors/1").Body.String()
		if strings.Contains(body, "Third post") || strings.Contains(body, "/admin/r/posts/3") {
			t.Error("the block shows a row the resource refuses to View")
		}
		if !strings.Contains(body, "Second post") {
			t.Error("the block lost a row the person may see")
		}

		noPosts := AuthorizerFunc(func(ctx Context, q Query) error {
			if q.Resource == "posts" && q.Action == ActionList {
				return ErrForbidden
			}
			return nil
		})
		if body := get(t, build(block, noPosts), "/r/authors/1").Body.String(); strings.Contains(body, "Second post") {
			t.Error("the block lists rows of a resource the person may not list")
		}
	})
}

// A relation's Resource must be registered, on the table the relation
// names; OrderBy a column of it; and Add needs one.
func TestRelationsNameRegisteredResources(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for name, c := range map[string]struct {
		h  HasMany
		bt *BelongsTo
	}{
		"an unknown has-many resource":           {h: HasMany{Table: "articles", ForeignKey: "author_id", Resource: "nosuch"}},
		"a has-many resource on another table":   {h: HasMany{Table: "articles", ForeignKey: "author_id", Resource: "authors"}},
		"an OrderBy the resource lacks":          {h: HasMany{Table: "articles", ForeignKey: "author_id", OrderBy: "nosuch"}},
		"an unsafe OrderBy":                      {h: HasMany{Table: "articles", ForeignKey: "author_id", OrderBy: "id;--"}},
		"Add without a resource":                 {h: HasMany{Table: "comments", ForeignKey: "author_id", Add: true}},
		"an unknown belongs-to resource":         {bt: &BelongsTo{Table: "authors", Key: "id", Label: "name", Resource: "nosuch"}},
		"a belongs-to resource on another table": {bt: &BelongsTo{Table: "authors", Key: "id", Label: "name", Resource: "articles"}},
	} {
		article := Resource{Model: Article{}, Table: "articles"}
		if c.bt != nil {
			article.FieldOverrides = map[string]Field{"author_id": {Kind: KindSelect, Relation: c.bt}}
		}
		author := Resource{Model: Author{}, Table: "authors"}
		if c.h.Table != "" {
			author.HasMany = []HasMany{c.h}
		}
		p := New(Config{DB: db, Driver: "sqlite", Authorizer: AllowAll})
		p.Register(article, author)
		if p.Err() == nil {
			t.Errorf("%s: no error", name)
		}
		if rec := get(t, p.Handler("/admin"), "/"); rec.Code != http.StatusInternalServerError {
			t.Errorf("%s: the panel serves (%d)", name, rec.Code)
		}
	}
}

// Add opens the related resource's create form with the foreign key filled
// in, and the save comes back to the record it was opened from. The key is
// only where the form starts: the POST is checked like any other.
func TestHasManyAddPrefillsTheForeignKey(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		build := func(a Authorizer) http.Handler {
			p := New(Config{DB: db, Driver: driver, Authorizer: a})
			p.Register(
				Resource{Model: Article{}, Table: "articles"},
				Resource{Model: Author{}, Table: "authors", HasMany: []HasMany{{
					Table: "articles", ForeignKey: "author_id", Columns: []string{"id", "title"}, Add: true,
				}}},
			)
			if err := p.Err(); err != nil {
				t.Fatal(err)
			}
			return p.Handler("/admin")
		}
		h := build(AllowAll)

		const addURL = "/admin/r/articles/new?author_id=1&amp;return=authors%2f1"
		author := get(t, h, "/r/authors/1").Body.String()
		if !strings.Contains(strings.ToLower(author), addURL) || !strings.Contains(author, "Add Article") {
			t.Fatalf("the block has no Add button opening %s", addURL)
		}

		form := get(t, h, "/r/articles/new?author_id=1&return=authors%2F1").Body.String()
		if !strings.Contains(form, `<option value="1" selected>`) {
			t.Error("the create form does not start with the foreign key")
		}
		if !strings.Contains(strings.ToLower(form), `action="/admin/r/articles?return=authors%2f1"`) {
			t.Error("the create form does not carry the return")
		}
		if !strings.Contains(form, `href="/admin/r/authors/1"`) {
			t.Error("the create form's back link is not the record it came from")
		}

		out := post(t, h, "/r/articles?return=authors%2F1", url.Values{"title": {"Fourth post"}, "author_id": {"1"}})
		if out.Code != http.StatusSeeOther || out.Header().Get("Location") != "/admin/r/authors/1" {
			t.Errorf("the save = %d to %q, want 303 to /admin/r/authors/1", out.Code, out.Header().Get("Location"))
		}
		if out := post(t, h, "/r/articles?return=authors%2F1", url.Values{"title": {"Fifth post"}, "author_id": {"9999"}}); out.Code != http.StatusUnprocessableEntity {
			t.Errorf("a prefilled key changed to one that does not exist = %d, want 422", out.Code)
		} else if !strings.Contains(strings.ToLower(out.Body.String()), `action="/admin/r/articles?return=authors%2f1"`) {
			t.Error("the form shown again with its problems lost the return")
		}

		// A column the person may not write is not filled in from the URL.
		noViews := build(AuthorizerFunc(func(ctx Context, q Query) error {
			if q.Resource == "articles" && q.Field == "views" && q.Action == ActionCreate {
				return ErrForbidden
			}
			return nil
		}))
		if body := get(t, noViews, "/r/articles/new?views=77&title=Prefilled").Body.String(); strings.Contains(body, "77") || !strings.Contains(body, `value="Prefilled"`) {
			t.Error("the prefill fills a column the person may not write, or not one they may")
		}

		for name, rules := range map[string]Authorizer{
			"no create": AuthorizerFunc(func(ctx Context, q Query) error {
				if q.Resource == "articles" && q.Action == ActionCreate {
					return ErrForbidden
				}
				return nil
			}),
			"the foreign key not writable": AuthorizerFunc(func(ctx Context, q Query) error {
				if q.Resource == "articles" && q.Action == ActionCreate && q.Field == "author_id" {
					return ErrForbidden
				}
				return nil
			}),
		} {
			if body := get(t, build(rules), "/r/authors/1").Body.String(); strings.Contains(body, "Add Article") {
				t.Errorf("%s: the block offers Add", name)
			}
		}
	})
}

// return names a registered resource and a record of it, and the panel
// builds the URL from those. Anything else (another host, a path out of
// the panel, an unknown resource, a slash hidden in the id) is ignored, and
// the save goes to the list as without it.
func TestReturnStaysInThePanel(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		h := testPanel(db, driver, AllowAll).Handler("/admin")

		for _, bad := range []string{
			"//evil.example",
			"https://evil.example",
			"https://evil.example/r/authors/1",
			"/\\evil.example",
			"../",
			"../../evil",
			"authors/../../evil",
			"authors/1/../../../evil",
			"authors%2F..%2F..%2Fevil",
			"authors/1%2F..%2F..%2Fevil",
			"authors/1\\evil",
			"authors/..",
			"authors/",
			"nosuch/1",
			"/authors/1",
			"authors/1/delete",
		} {
			q := "?return=" + url.QueryEscape(bad)
			out := post(t, h, "/r/articles"+q, url.Values{"title": {"Returned"}, "author_id": {"1"}})
			if loc := out.Header().Get("Location"); out.Code != http.StatusSeeOther || loc != "/admin/r/articles" {
				t.Errorf("return=%q: %d to %q, want 303 to /admin/r/articles", bad, out.Code, loc)
			}
			form := get(t, h, "/r/articles/new"+q).Body.String()
			if strings.Contains(form, "evil") || strings.Contains(form, "nosuch") || strings.Contains(form, "return=") {
				t.Errorf("return=%q reached the form", bad)
			}
		}

		out := post(t, h, "/r/articles?return="+url.QueryEscape("authors/1"), url.Values{"title": {"Returned"}, "author_id": {"1"}})
		if loc := out.Header().Get("Location"); loc != "/admin/r/authors/1" {
			t.Errorf("return=authors/1 went to %q", loc)
		}
		out = post(t, h, "/r/articles/1?return="+url.QueryEscape("authors/1"), url.Values{"title": {"Returned"}, "author_id": {"1"}})
		if loc := out.Header().Get("Location"); loc != "/admin/r/authors/1" {
			t.Errorf("an update with return=authors/1 went to %q", loc)
		}
	})
}

// Format is for reading: list cells, a field the form shows read only and
// has-many cells. An input holds the value as stored, which is what is
// posted back.
func TestFormatIsUsedForDisplayNotForInputs(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		views := func(v any) string { return display(v) + " views" }
		stars := func(v any) string { return display(v) + " stars" }
		never := func(v any) string { return "FORMATTED-NIL" }
		p := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		p.Register(
			Resource{Model: Article{}, Table: "articles", ListColumns: []string{"id", "title", "views", "published_at"}, FieldOverrides: map[string]Field{
				"views":        {Format: views},
				"rating":       {ReadOnly: true, Format: stars},
				"published_at": {ReadOnly: true, Format: never},
			}},
			Resource{Model: Author{}, Table: "authors", HasMany: []HasMany{{Table: "articles", ForeignKey: "author_id", Columns: []string{"title", "views"}}}},
		)
		h := p.Handler("/admin")

		if list := get(t, h, "/r/articles").Body.String(); !strings.Contains(list, ">10 views<") {
			t.Error("the list cell is not formatted")
		}
		form := get(t, h, "/r/articles/2").Body.String()
		if !strings.Contains(form, `name="views" value="10"`) || strings.Contains(form, "10 views") {
			t.Error("the input holds the formatted value, or not the stored one")
		}
		if !strings.Contains(form, "4.5 stars") {
			t.Error("the read-only field is not formatted")
		}
		if author := get(t, h, "/r/authors/1").Body.String(); !strings.Contains(author, ">20 views<") {
			t.Error("the has-many cell is not formatted")
		}
		for _, path := range []string{"/r/articles", "/r/articles/2"} {
			if strings.Contains(get(t, h, path).Body.String(), "FORMATTED-NIL") {
				t.Errorf("%s: Format was called for NULL", path)
			}
		}
	})
}
