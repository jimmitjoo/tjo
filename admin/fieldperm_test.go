package admin

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/authz"
)

// The tests in this file are the field permission contract (#172): one
// answer per request to which columns a person may read and write, used by
// every surface that touches a column. The first five are the prerelease
// repros (item 1.2 and E5, E7, E20), ported from the hunt that found them.

// refuseBody refuses the body column of articles, for every action.
var refuseBody = AuthorizerFunc(func(ctx Context, q Query) error {
	if q.Resource == "articles" && q.Field == "body" {
		return ErrForbidden
	}
	return nil
})

// rowsOf counts the rows of a list page.
func rowsOf(body string) int { return strings.Count(body, `name="ids"`) }

// A field the authorizer refuses to show was dropped from the list and the
// form, but ?f_<field>=, ?q= (the field was still in SearchFields) and
// ?sort=<field> all ran against it. Filtering by a substring and watching
// which rows come back reads the column out one character at a time.
func TestARefusedFieldIsNotAFilterSearchOrSortOracle(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		h := testPanel(db, driver, refuseBody).Handler("/admin")

		all := get(t, h, "/r/articles").Body.String()
		if strings.Contains(all, "body of") {
			t.Fatal("precondition: the refused column is rendered")
		}

		// "of Second" is only in the body column.
		if got := rowsOf(get(t, h, "/r/articles?f_body=of+Second").Body.String()); got != 3 {
			t.Errorf("filtering on the refused column narrowed the list to %d rows: the filter is an oracle on it", got)
		}
		if got := rowsOf(get(t, h, "/r/articles?q=of+Second").Body.String()); got != 0 {
			t.Errorf("searching for text only in the refused column found %d rows", got)
		}

		// Sorted by body, Second comes first; by the key, First does. A
		// refused sort column is the key.
		mustExec(t, db, `UPDATE articles SET body = 'aaa' WHERE title = 'Second post'`)
		sorted := get(t, h, "/r/articles?sort=body&dir=asc").Body.String()
		if strings.Index(sorted, "Second post") < strings.Index(sorted, "First post") {
			t.Error("?sort=body ordered the list by the refused column")
		}

		// The placeholder counts the columns the search box reaches, which
		// is title alone now.
		if !strings.Contains(all, `placeholder="Search 1 column"`) {
			t.Error("the search placeholder counts a column the person may not read")
		}
	})
}

// query() appended the filters with AND and the search fields with OrWhere
// into one flat WHERE, so ?f_views=0&q=post was
// "views = ? AND title LIKE ? OR body LIKE ?": the filter applied only
// to the first search column and every row whose body matched came back.
func TestSearchDoesNotOverrideFilters(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver) // only "First post" has 0 views

		h := testPanel(db, driver, AllowAll).Handler("/admin")
		if got := rowsOf(get(t, h, "/r/articles?f_views=0&q=post").Body.String()); got != 1 {
			t.Errorf("views filter plus search returned %d rows, want 1 (the others leaked through the OR)", got)
		}
	})
}

// LIKE is case-insensitive on MySQL and MariaDB (ci collations) and on
// SQLite (ASCII), and case-sensitive on PostgreSQL: the same panel found
// "First post" for ?q=first on three databases and not on the fourth. The
// column filters are the same search on one column.
func TestSearchAndTextFiltersAreCaseInsensitiveOnEveryDatabase(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		h := testPanel(db, driver, AllowAll).Handler("/admin")

		for _, path := range []string{"/r/articles?q=first", "/r/articles?q=FIRST", "/r/articles?f_title=fIrSt"} {
			out := get(t, h, path).Body.String()
			if !strings.Contains(out, "First post") || rowsOf(out) != 1 {
				t.Errorf("%s did not find \"First post\" alone on %s (%d rows)", path, driver, rowsOf(out))
			}
		}

		// % and _ are text, not wildcards.
		if got := rowsOf(get(t, h, "/r/articles?q=%25").Body.String()); got != 0 {
			t.Errorf("?q=%% matched %d rows: the search is a wildcard", got)
		}
		if got := rowsOf(get(t, h, "/r/articles?f_title=_irst").Body.String()); got != 0 {
			t.Errorf("?f_title=_irst matched %d rows: the filter is a wildcard", got)
		}
	})
}

// On PostgreSQL the create handler took the id from sql.Result.LastInsertId,
// which pgx does not implement, so every create was audited with an empty
// record id and For(resource, id) never found it.
func TestAuditRecordsTheCreatedRecordsIDOnEveryDatabase(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		panel := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		panel.Register(Resource{Model: Article{}, Table: "articles"})
		ctx := context.Background()
		if err := panel.audit.Migrate(ctx); err != nil {
			t.Fatalf("Audit.Migrate: %v", err)
		}

		h := panel.Handler("/admin")
		if code := post(t, h, "/r/articles", url.Values{"title": {"Created"}}).Code; code != http.StatusSeeOther {
			t.Fatalf("create: %d", code)
		}
		var id string
		if err := db.QueryRow(`SELECT id FROM articles WHERE title = 'Created'`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		entries, err := panel.audit.For(ctx, "articles", id, 10)
		if err != nil {
			t.Fatalf("For: %v", err)
		}
		if len(entries) != 1 {
			var ids []string
			if rows, _ := db.Query(`SELECT COALESCE(record_id, '<null>') FROM tjo_admin_audit`); rows != nil {
				for rows.Next() {
					var s string
					rows.Scan(&s)
					ids = append(ids, "'"+s+"'")
				}
				rows.Close()
			}
			t.Errorf("created record %s has %d audit entries, want 1; record ids in the trail: %v", id, len(entries), ids)
		}
	})
}

// The edit screen applied per-field and per-record View checks to the
// record's own inputs, but its has-many block and its history were rendered
// with neither: a column the authorizer refuses on the related resource, a
// related row it refuses, and the before and after values of a refused
// field in the audit trail were all printed.
func TestEditScreenSideBlocksHonourTheAuthorizer(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		restricted := AuthorizerFunc(func(ctx Context, q Query) error {
			if q.Resource == "articles" && q.Field == "body" {
				return ErrForbidden
			}
			if q.Resource == "articles" && q.Action == ActionView && q.Record != nil && display(q.Record["title"]) == "Second post" {
				return ErrForbidden
			}
			return nil
		})
		build := func(a Authorizer) (*Panel, http.Handler) {
			p := New(Config{DB: db, Driver: driver, Authorizer: a})
			p.Register(
				Resource{Model: Article{}, Table: "articles"},
				Resource{Model: Author{}, Table: "authors", HasMany: []HasMany{{Table: "articles", ForeignKey: "author_id"}}},
			)
			return p, p.Handler("/admin")
		}
		admin, adminH := build(AllowAll)
		if err := admin.audit.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		if code := post(t, adminH, "/r/articles/1", url.Values{"title": {"First post"}, "body": {"CONFIDENTIAL-BODY"}}).Code; code != http.StatusSeeOther {
			t.Fatalf("admin update: %d", code)
		}

		_, h := build(restricted)

		article := get(t, h, "/r/articles/1").Body.String()
		if strings.Contains(article, "CONFIDENTIAL-BODY") {
			t.Error("the edit screen's history shows the value of a field the authorizer refuses")
		}
		if !strings.Contains(article, "History") {
			t.Error("the history went missing altogether")
		}

		author := get(t, h, "/r/authors/1").Body.String()
		if strings.Contains(author, "CONFIDENTIAL-BODY") || strings.Contains(author, "body of Third post") {
			t.Error("the has-many block shows a column the authorizer refuses on the related resource")
		}
		if strings.Contains(author, "Second post") {
			t.Error("the has-many block shows a related record the authorizer refuses to View")
		}
		if !strings.Contains(author, "Third post") {
			t.Error("the has-many block lost the rows the person may see")
		}

		// A related resource the person may not list has no block at all.
		noList := AuthorizerFunc(func(ctx Context, q Query) error {
			if q.Resource == "articles" && q.Action == ActionList {
				return ErrForbidden
			}
			return nil
		})
		_, h = build(noList)
		if out := get(t, h, "/r/authors/1").Body.String(); strings.Contains(out, "Third post") {
			t.Error("the has-many block lists rows of a resource the person may not list")
		}
	})
}

// PolicyAuthorizer handed the policy authz.Resource{Record: map[string]any}.
// A policy registered for the domain type, as the generated policy says to
// do, cannot be given a map, so PolicyFor passed the zero value of the type
// instead and every per-record rule judged an empty record: "an editor may
// delete an article unless it is published" let the editor delete the
// published one through the panel.
func TestPolicyAuthorizerJudgesTheRealRecord(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver) // article 1 is published

		gate := authz.New()
		var seen []*Article
		authz.PolicyFor(gate, "articles", func(_ context.Context, actor authz.Actor, ability string, a *Article) bool {
			if ability == "delete" {
				seen = append(seen, a)
				return actor.HasRole("editor") && a != nil && !a.Published
			}
			return actor.HasRole("editor")
		})
		authorizer := PolicyAuthorizer(gate, func(Context) (authz.Actor, error) {
			return authz.Actor{ID: "u1", Role: "editor"}, nil
		})
		h := testPanel(db, driver, authorizer).Handler("/admin")

		out := post(t, h, "/r/articles/1/delete", url.Values{})
		var n int
		db.QueryRow(`SELECT COUNT(*) FROM articles WHERE id = 1`).Scan(&n)
		if n == 0 {
			t.Fatalf("the policy forbids deleting a published article and the panel deleted it (status %d): the policy was given a zero Article", out.Code)
		}
		if out.Code != http.StatusForbidden {
			t.Errorf("deleting the published article: %d, want 403", out.Code)
		}
		if len(seen) == 0 || seen[0] == nil || seen[0].ID != 1 || seen[0].Title != "First post" || !seen[0].Published || seen[0].CreatedAt.IsZero() {
			t.Errorf("the policy was given %+v, want article 1 as stored", seen)
		}

		// The unpublished one may go.
		if code := post(t, h, "/r/articles/2/delete", url.Values{}).Code; code != http.StatusSeeOther {
			t.Errorf("deleting an unpublished article: %d, want 303", code)
		}
	})
}

// A policy for *Model is told a list-level question (no record) from a
// record one: the pointer is nil for the first.
func TestPolicyForAPointerTellsAListFromARecord(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		gate := authz.New()
		authz.PolicyFor(gate, "articles", func(ctx context.Context, actor authz.Actor, ability string, a *Article) bool {
			// views is readable on published articles only: the column is
			// refused where there is no record to judge.
			if authz.FieldFrom(ctx) == "views" {
				return a != nil && a.Published
			}
			return true
		})
		authorizer := PolicyAuthorizer(gate, func(Context) (authz.Actor, error) {
			return authz.Actor{ID: "u1"}, nil
		})
		h := testPanel(db, driver, authorizer).Handler("/admin")

		if list := get(t, h, "/r/articles").Body.String(); strings.Contains(list, ">Views") {
			t.Error("the list shows a column whose rule needs a record")
		}
		if edit := get(t, h, "/r/articles/1").Body.String(); !strings.Contains(edit, `name="views"`) {
			t.Error("the published article's edit screen does not show views")
		}
		if edit := get(t, h, "/r/articles/2").Body.String(); strings.Contains(edit, `name="views"`) {
			t.Error("an unpublished article's edit screen shows views")
		}
	})
}

// formNames returns the names a rendered form posts.
func formNames(body string) []string {
	form := body
	if i := strings.Index(form, `<form method="POST"`); i >= 0 {
		form = form[i:]
		if j := strings.Index(form, "</form>"); j >= 0 {
			form = form[:j]
		}
	}
	var names []string
	for _, m := range regexp.MustCompile(`name="([^"]+)"`).FindAllStringSubmatch(form, -1) {
		names = append(names, m[1])
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// A field the person may not write was ignored when it arrived: the rest of
// the form was written. Now the request is refused, and nothing is written,
// whatever the reason the field is not writable.
func TestAFieldThatMayNotBeWrittenIsRefusedNotIgnored(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		rules := AuthorizerFunc(func(ctx Context, q Query) error {
			if q.Field == "views" && (q.Action == ActionUpdate || q.Action == ActionCreate) {
				return ErrForbidden
			}
			return nil
		})
		h := testPanel(db, driver, rules).Handler("/admin")

		for name, form := range map[string]url.Values{
			"refused by the authorizer": {"title": {"Changed"}, "views": {"9999"}},
			"a read-only column":        {"title": {"Changed"}, "created_at": {"2001-01-01T00:00"}},
			"the primary key":           {"title": {"Changed"}, "id": {"77"}},
			"a hidden column":           {"title": {"Changed"}, "secret": {"mine"}},
		} {
			if code := post(t, h, "/r/articles/1", form).Code; code != http.StatusForbidden {
				t.Errorf("update with %s: %d, want 403", name, code)
			}
			if code := post(t, h, "/r/articles", form).Code; code != http.StatusForbidden {
				t.Errorf("create with %s: %d, want 403", name, code)
			}
		}

		var (
			title string
			views int
			n     int
		)
		if err := db.QueryRow(`SELECT title, views FROM articles WHERE id = 1`).Scan(&title, &views); err != nil {
			t.Fatal(err)
		}
		if title != "First post" || views == 9999 {
			t.Errorf("a refused update was partly applied: title %q, views %d", title, views)
		}
		db.QueryRow(`SELECT COUNT(*) FROM articles`).Scan(&n)
		if n != 3 {
			t.Errorf("%d articles, want 3: a refused create wrote a row", n)
		}

		// The panel's own forms post only what may be written, so sending
		// one back as rendered is never refused.
		for _, path := range []string{"/r/articles/1", "/r/articles/new"} {
			names := formNames(get(t, h, path).Body.String())
			for _, bad := range []string{"id", "views", "created_at", "secret"} {
				if slices.Contains(names, bad) {
					t.Errorf("%s posts %q, which the person may not write", path, bad)
				}
			}
			form := url.Values{}
			for _, name := range names {
				switch name {
				case "author_id":
					form.Set(name, "1")
				case "rating":
					form.Set(name, "2.5")
				case "published":
					form.Set(name, "true")
				case "published_at":
					form.Set(name, "2026-01-02T03:04")
				default:
					form.Set(name, "Sent back")
				}
			}
			target := "/r/articles/1"
			if strings.HasSuffix(path, "/new") {
				target = "/r/articles"
			}
			if out := post(t, h, target, form); out.Code != http.StatusSeeOther {
				t.Errorf("posting %s's own form %v back: %d\n%s", path, names, out.Code, out.Body.String())
			}
		}
	})
}

// A select's value is one of its choices: a hand-posted other value was
// written as it came.
func TestASelectValueOutsideItsChoicesIsRefused(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		panel := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		panel.Register(Resource{
			Model: Article{}, Table: "articles",
			FieldOverrides: map[string]Field{
				"body": {Kind: KindSelect, Choices: []Choice{{Value: "draft"}, {Value: "live"}}},
			},
		})
		h := panel.Handler("/admin")

		if code := post(t, h, "/r/articles/1", url.Values{"title": {"First post"}, "body": {"bogus"}}).Code; code != http.StatusUnprocessableEntity {
			t.Errorf("update with a value outside the choices: %d, want 422", code)
		}
		if code := post(t, h, "/r/articles", url.Values{"title": {"New"}, "body": {"bogus"}}).Code; code != http.StatusUnprocessableEntity {
			t.Errorf("create with a value outside the choices: %d, want 422", code)
		}
		var body string
		db.QueryRow(`SELECT body FROM articles WHERE id = 1`).Scan(&body)
		if body == "bogus" {
			t.Error("the value outside the choices was written")
		}
		if code := post(t, h, "/r/articles/1", url.Values{"title": {"First post"}, "body": {"live"}}).Code; code != http.StatusSeeOther {
			t.Errorf("update with one of the choices: %d, want 303", code)
		}
	})
}

// A belongs-to key names a row that exists, and that the person may see
// when the related table is a registered resource.
func TestABelongsToKeyMustExistAndBeVisible(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		authorID := seed(t, db, driver)

		h := testPanel(db, driver, AllowAll).Handler("/admin")
		if code := post(t, h, "/r/articles/1", url.Values{"title": {"First post"}, "author_id": {"999"}}).Code; code != http.StatusUnprocessableEntity {
			t.Errorf("an author that does not exist: %d, want 422", code)
		}
		if code := post(t, h, "/r/articles", url.Values{"title": {"New"}, "author_id": {"999"}}).Code; code != http.StatusUnprocessableEntity {
			t.Errorf("creating with an author that does not exist: %d, want 422", code)
		}

		mustExec(t, db, `INSERT INTO authors (name) VALUES ('Bob')`)
		var bob string
		if err := db.QueryRow(`SELECT id FROM authors WHERE name = 'Bob'`).Scan(&bob); err != nil {
			t.Fatal(err)
		}
		hidden := AuthorizerFunc(func(ctx Context, q Query) error {
			if q.Resource == "authors" && q.Action == ActionView && q.Record != nil && display(q.Record["name"]) == "Bob" {
				return ErrForbidden
			}
			return nil
		})
		h = testPanel(db, driver, hidden).Handler("/admin")
		if code := post(t, h, "/r/articles/1", url.Values{"title": {"First post"}, "author_id": {bob}}).Code; code != http.StatusUnprocessableEntity {
			t.Errorf("an author the person may not view: %d, want 422", code)
		}
		var stored string
		db.QueryRow(`SELECT author_id FROM articles WHERE id = 1`).Scan(&stored)
		if stored == bob {
			t.Error("the article was linked to an author the person may not view")
		}

		// The current link is not checked again: an article whose author the
		// person may not see can still be saved.
		mustExec(t, db, `UPDATE articles SET author_id = `+bob+` WHERE id = 2`)
		if out := post(t, h, "/r/articles/2", url.Values{"title": {"Second post"}, "author_id": {bob}}); out.Code != http.StatusSeeOther {
			t.Errorf("saving an article whose author is hidden, unchanged: %d, want 303\n%s", out.Code, out.Body.String())
		}
		if edit := get(t, h, "/r/articles/2").Body.String(); strings.Contains(edit, "Bob") || !strings.Contains(edit, `<option value="`+bob+`" selected`) {
			t.Error("the edit screen does not keep the hidden author selected by key alone")
		}
		_ = authorID
	})
}

// A belongs-to label is a column of the related resource, and is shown
// only when that resource would show it: otherwise the key.
func TestBelongsToLabelsAreJudgedByTheRelatedResource(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		allowed := testPanel(db, driver, AllowAll).Handler("/admin")
		if !strings.Contains(get(t, allowed, "/r/articles").Body.String(), "Ada") {
			t.Fatal("precondition: the list shows the author's name")
		}

		for name, rules := range map[string]Authorizer{
			"the label column refused": AuthorizerFunc(func(ctx Context, q Query) error {
				if q.Resource == "authors" && q.Field == "name" {
					return ErrForbidden
				}
				return nil
			}),
			"the related resource not listable": AuthorizerFunc(func(ctx Context, q Query) error {
				if q.Resource == "authors" && q.Action == ActionList {
					return ErrForbidden
				}
				return nil
			}),
			"the related row not viewable": AuthorizerFunc(func(ctx Context, q Query) error {
				if q.Resource == "authors" && q.Action == ActionView && q.Record != nil {
					return ErrForbidden
				}
				return nil
			}),
		} {
			h := testPanel(db, driver, rules).Handler("/admin")
			for _, path := range []string{"/r/articles", "/r/articles/1"} {
				if strings.Contains(get(t, h, path).Body.String(), "Ada") {
					t.Errorf("%s: %s shows the author's name", name, path)
				}
			}
		}
	})
}

// Filters and sort take only columns the person may read, and the search
// box only the searchable ones among them, even when the column is not in
// the list.
func TestListParametersTakeOnlyReadableColumns(t *testing.T) {
	r := &Resource{Model: Article{}, Table: "articles"}
	cols := columns{read: map[string]bool{"id": true, "title": true}}
	q := url.Values{
		"sort":    {"body"},
		"f_body":  {"x"},
		"f_title": {"y"},
	}
	params := parseListParams(r, q, cols)
	if params.Sort != "id" {
		t.Errorf("sort = %q, want the key", params.Sort)
	}
	p := New(Config{Authorizer: AllowAll})
	p.Register(*r)
	ctx := Context{Context: context.Background(), Request: httptest.NewRequest("GET", "/", nil)}
	active, _ := r.parseFilters(q, p.filtersFor(ctx, r, cols), time.UTC)
	if len(active) != 1 || active[0].Field != "title" || active[0].Values[0] != "y" {
		t.Errorf("filters = %+v, want title alone", active)
	}
	if got := cols.search(r); len(got) != 1 || got[0].Name != "title" {
		t.Errorf("search fields = %v, want title", got)
	}
}

// The typed record is filled from the row as each driver returns it: SQLite
// integers for booleans and text for times, MySQL text for numbers.
func TestTypedRecordReadsEveryDriversCells(t *testing.T) {
	r := &Resource{Model: Article{}, Table: "articles"}
	row := map[string]any{
		"id": int64(3), "title": "T", "body": nil, "author_id": "7", "views": int64(10),
		"rating": "4.5", "published": int64(1), "secret": "s",
		"published_at": "2026-01-02 03:04:05", "created_at": time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
	}
	got, err := r.typed(row)
	if err != nil {
		t.Fatal(err)
	}
	a, ok := got.(*Article)
	if !ok {
		t.Fatalf("typed = %T, want *Article", got)
	}
	if a.ID != 3 || a.Title != "T" || a.Body != "" || a.AuthorID != 7 || a.Views != 10 || a.Rating != 4.5 ||
		!a.Published || a.PublishedAt.Hour() != 3 || a.CreatedAt.Day() != 2 {
		t.Errorf("typed = %+v", a)
	}

	// A column missing, or a value that does not fit, is an error rather
	// than a zero field.
	delete(row, "published")
	if _, err := r.typed(row); err == nil {
		t.Error("a row without the published column was read")
	}
	row["published"] = "maybe"
	if _, err := r.typed(row); err == nil {
		t.Error("published = \"maybe\" was read")
	}
}

// When the row cannot be read as the model, PolicyAuthorizer hands the
// policy the map, which a typed policy refuses, rather than nothing, which
// it would judge as a zero record.
func TestPolicyAuthorizerRefusesARowItCannotType(t *testing.T) {
	gate := authz.New()
	authz.PolicyFor(gate, "articles", func(_ context.Context, _ authz.Actor, _ string, a Article) bool {
		return !a.Published
	})
	authorizer := PolicyAuthorizer(gate, func(Context) (authz.Actor, error) { return authz.Actor{ID: "u1"}, nil })
	ctx := Context{Context: context.Background(), Request: httptest.NewRequest("GET", "/", nil)}

	if err := authorizer.Allow(ctx, Query{Action: ActionDelete, Resource: "articles", Record: map[string]any{"published": true}}); err == nil {
		t.Error("a row with no model was judged as a zero Article and allowed")
	}
	if err := authorizer.Allow(ctx, Query{Action: ActionDelete, Resource: "articles", Record: map[string]any{}, Model: &Article{}}); err != nil {
		t.Errorf("an unpublished Article was refused: %v", err)
	}
	if err := authorizer.Allow(ctx, Query{Action: ActionList, Resource: "articles"}); err != nil {
		t.Errorf("the list was refused: %v", err)
	}
}
