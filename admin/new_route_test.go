package admin

import (
	"database/sql"
	"net/http"
	"strings"
	"testing"
)

// Slug is a resource keyed by text, where "new" is a key like any other.
type Slug struct {
	Code string `db:"code"`
	Name string `db:"name"`
}

func slugPanel(t *testing.T, db *sql.DB, driver string) http.Handler {
	t.Helper()
	db.Exec(`DROP TABLE IF EXISTS slugs`)
	t.Cleanup(func() { db.Exec(`DROP TABLE IF EXISTS slugs`) })
	mustExec(t, db, `CREATE TABLE slugs (code VARCHAR(20) PRIMARY KEY, name VARCHAR(50))`)
	p := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
	p.Register(Resource{Model: Slug{}, Table: "slugs", PrimaryKey: "code"})
	if err := p.Err(); err != nil {
		t.Fatal(err)
	}
	return p.Handler("/admin")
}

// The create form is /new/{resource}, outside /r/{resource}/ where "new"
// would be a record's key, and the list's New button links to it (#305).
// The has-many Add button is TestHasManyAddPrefillsTheForeignKey.
func TestTheCreateFormIsOutsideTheRecordsPaths(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		h := testPanel(db, driver, AllowAll).Handler("/admin")

		form := get(t, h, "/new/articles?author_id=1")
		if form.Code != http.StatusOK || !strings.Contains(form.Body.String(), `action="/admin/r/articles"`) {
			t.Fatalf("/new/articles: %d %s", form.Code, form.Body.String())
		}
		if list := get(t, h, "/r/articles").Body.String(); !strings.Contains(list, `href="/admin/new/articles"`) {
			t.Error("the list's New button does not link to /new/articles")
		}
	})
}

// The old URL is a 303 to the new one, its query kept as it was sent, for
// a resource keyed by a whole number without looking "new" up at all, and
// for one keyed by text when no record is keyed "new". A record keyed
// "new" is shown there (#305).
func TestTheOldCreateURLRedirectsUnlessARecordIsKeyedNew(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		h := testPanel(db, driver, AllowAll).Handler("/admin")
		old := get(t, h, "/r/articles/new?author_id=1&return=authors%2F1")
		if old.Code != http.StatusSeeOther || old.Header().Get("Location") != "/admin/new/articles?author_id=1&return=authors%2F1" {
			t.Errorf("/r/articles/new: %d %q", old.Code, old.Header().Get("Location"))
		}

		// MySQL and MariaDB compare "new" with an integer as 0, so a lookup
		// would show the record keyed 0: a whole-number key is not looked up.
		type Numbered struct {
			Num  int    `db:"num"`
			Name string `db:"name"`
		}
		db.Exec(`DROP TABLE IF EXISTS numbered`)
		t.Cleanup(func() { db.Exec(`DROP TABLE IF EXISTS numbered`) })
		mustExec(t, db, `CREATE TABLE numbered (num INT PRIMARY KEY, name VARCHAR(50))`)
		mustExec(t, db, `INSERT INTO numbered (num, name) VALUES (0, 'Zero')`)
		np := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		np.Register(Resource{Model: Numbered{}, Table: "numbered", PrimaryKey: "num"})
		if out := get(t, np.Handler("/admin"), "/r/numbered/new"); out.Code != http.StatusSeeOther || out.Header().Get("Location") != "/admin/new/numbered" {
			t.Errorf("/r/numbered/new with a record keyed 0: %d %q", out.Code, out.Header().Get("Location"))
		}

		slugs := slugPanel(t, db, driver)
		if out := get(t, slugs, "/r/slugs/new"); out.Code != http.StatusSeeOther || out.Header().Get("Location") != "/admin/new/slugs" {
			t.Errorf("/r/slugs/new without a record keyed new: %d %q", out.Code, out.Header().Get("Location"))
		}
		mustExec(t, db, `INSERT INTO slugs (code, name) VALUES ('new', 'Keyed new')`)
		out := get(t, slugs, "/r/slugs/new")
		if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), "Keyed new") || !strings.Contains(out.Body.String(), `action="/admin/r/slugs/new"`) {
			t.Errorf("/r/slugs/new with a record keyed new: %d %s", out.Code, out.Body.String())
		}
	})
}

// /r/{resource}/new tells someone who may not create or view nothing they
// could not learn otherwise: a panel without an authorizer, and DenyAll,
// answer 404 whether a record is keyed "new" or not; a record keyed "new"
// that the person may not view is not told apart from a missing one, and
// they are sent to the create form if they may create (#305).
func TestTheOldCreateURLIsAuthorizedBeforeItAnswers(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		db.Exec(`DROP TABLE IF EXISTS slugs`)
		t.Cleanup(func() { db.Exec(`DROP TABLE IF EXISTS slugs`) })
		mustExec(t, db, `CREATE TABLE slugs (code VARCHAR(20) PRIMARY KEY, name VARCHAR(50))`)

		build := func(a Authorizer) http.Handler {
			p := New(Config{DB: db, Driver: driver, Authorizer: a})
			p.Register(Resource{Model: Article{}, Table: "articles"}, Resource{Model: Author{}, Table: "authors"},
				Resource{Model: Slug{}, Table: "slugs", PrimaryKey: "code"})
			return p.Handler("/admin")
		}
		createOnly := AuthorizerFunc(func(_ Context, q Query) error {
			if q.Action == ActionCreate {
				return nil
			}
			return ErrForbidden
		})
		forbidden := AuthorizerFunc(func(Context, Query) error { return ErrForbidden })
		noAuthorizer := func() http.Handler {
			p := New(Config{DB: db, Driver: driver})
			p.Register(Resource{Model: Article{}, Table: "articles"}, Resource{Model: Slug{}, Table: "slugs", PrimaryKey: "code"})
			return p.Handler("/admin")
		}()

		check := func(when string) {
			for _, c := range []struct {
				name     string
				h        http.Handler
				path     string
				code     int
				location string
			}{
				{"no authorizer", noAuthorizer, "/r/articles/new", http.StatusNotFound, ""},
				{"no authorizer", noAuthorizer, "/r/slugs/new", http.StatusNotFound, ""},
				{"DenyAll", build(DenyAll), "/r/articles/new", http.StatusNotFound, ""},
				{"DenyAll", build(DenyAll), "/r/slugs/new", http.StatusNotFound, ""},
				{"forbidden", build(forbidden), "/r/slugs/new", http.StatusForbidden, ""},
				{"create only", build(createOnly), "/r/slugs/new?x=1", http.StatusSeeOther, "/admin/new/slugs?x=1"},
				{"create only", build(createOnly), "/r/articles/new", http.StatusSeeOther, "/admin/new/articles"},
			} {
				out := get(t, c.h, c.path)
				if out.Code != c.code || out.Header().Get("Location") != c.location {
					t.Errorf("%s, %s: %s = %d %q, want %d %q", when, c.name, c.path, out.Code, out.Header().Get("Location"), c.code, c.location)
				}
			}
		}
		check("no record keyed new")
		mustExec(t, db, `INSERT INTO slugs (code, name) VALUES ('new', 'Hidden')`)
		check("a record keyed new")
	})
}
