package admin

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/authz"
)

// The edges of the field permission contract (#172) the review of #281
// found untested or open: each of these either failed on the PR's head or
// let a mutation of the code it guards pass.

// A has-many block with configured Columns shows only those the related
// resource lets this person read (the shop's product Variants block is
// configured).
func TestAConfiguredHasManyColumnFollowsTheRelatedResource(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		mustExec(t, db, `UPDATE articles SET body = 'CONFIGURED-SECRET'`)
		p := New(Config{DB: db, Driver: driver, Authorizer: refuseBody})
		p.Register(
			Resource{Model: Article{}, Table: "articles"},
			Resource{Model: Author{}, Table: "authors", HasMany: []HasMany{{Table: "articles", ForeignKey: "author_id", Columns: []string{"id", "title", "body"}}}},
		)
		out := get(t, p.Handler("/admin"), "/r/authors/1").Body.String()
		if strings.Contains(out, "CONFIGURED-SECRET") {
			t.Error("a configured has-many column the related resource refuses is shown")
		}
		if !strings.Contains(out, "Third post") {
			t.Error("the block lost its readable columns")
		}
	})
}

// A DefaultSort on a column the person may not read is not used: an order
// is a little of the column.
func TestARefusedDefaultSortIsNotUsed(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		// By body ascending the order is Second, Third, First, which neither
		// key order gives.
		mustExec(t, db, `UPDATE articles SET body = 'aaa' WHERE title = 'Second post'`)
		mustExec(t, db, `UPDATE articles SET body = 'zzz' WHERE title = 'First post'`)
		mustExec(t, db, `UPDATE articles SET body = 'mmm' WHERE title = 'Third post'`)
		p := New(Config{DB: db, Driver: driver, Authorizer: refuseBody})
		p.Register(Resource{Model: Article{}, Table: "articles", DefaultSort: "body"})
		s := get(t, p.Handler("/admin"), "/r/articles?dir=asc").Body.String()
		f, sc, th := strings.Index(s, "First post"), strings.Index(s, "Second post"), strings.Index(s, "Third post")
		if f < 0 || sc < 0 || th < 0 {
			t.Fatal("the list lost a row")
		}
		if sc < th && th < f {
			t.Error("the list is ordered by the refused DefaultSort column")
		}
	})
}

// Values in the URL's query string are not part of the form, even for a
// column the person may write.
func TestTheQueryStringIsNotTheForm(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		h := testPanel(db, driver, AllowAll).Handler("/admin")
		r := httptest.NewRequest("POST", "/r/articles/1?body=FROM-THE-URL", strings.NewReader(url.Values{"title": {"T"}, "author_id": {"1"}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		var body sql.NullString
		db.QueryRow(`SELECT body FROM articles WHERE id = 1`).Scan(&body)
		if body.String == "FROM-THE-URL" {
			t.Errorf("a value in the query string was written (%d)", rec.Code)
		}
	})
}

// A file part named after a column the person may not write is refused
// like any other posted column.
func TestAFilePartForARefusedColumnIsRefused(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		h := testPanel(db, driver, refuseBody).Handler("/admin")
		var b bytes.Buffer
		mw := multipart.NewWriter(&b)
		mw.WriteField("title", "MP")
		mw.WriteField("author_id", "1")
		fw, _ := mw.CreateFormFile("body", "b.txt")
		fw.Write([]byte("x"))
		mw.Close()
		r := httptest.NewRequest("POST", "/r/articles/1", &b)
		r.Header.Set("Content-Type", mw.FormDataContentType())
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusForbidden {
			t.Errorf("a file part for a refused column: %d, want 403", rec.Code)
		}
		var title string
		db.QueryRow(`SELECT title FROM articles WHERE id = 1`).Scan(&title)
		if title == "MP" {
			t.Error("the rest of the form was written")
		}
	})
}

// Writable only if readable: a column refused for View but allowed for
// Update is refused on a POST.
func TestAColumnThatMayNotBeReadMayNotBeWritten(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		rules := AuthorizerFunc(func(ctx Context, q Query) error {
			if q.Field == "body" && q.Action == ActionView {
				return ErrForbidden
			}
			return nil
		})
		h := testPanel(db, driver, rules).Handler("/admin")
		if out := post(t, h, "/r/articles/1", url.Values{"title": {"T"}, "author_id": {"1"}, "body": {"W"}}); out.Code != http.StatusForbidden {
			t.Errorf("a write-only column: %d, want 403", out.Code)
		}
	})
}

// A belongs-to into a table with no resource never labels by a credential
// column.
func TestAnUnregisteredRelationNeverLabelsByASecret(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		type Post struct {
			ID       int    `db:"id"`
			Title    string `db:"title"`
			AuthorID int    `db:"author_id" admin:"belongsTo=creds.id:token"`
		}
		db.Exec(`DROP TABLE IF EXISTS creds`)
		mustExec(t, db, `CREATE TABLE creds (id INT PRIMARY KEY, token VARCHAR(50))`)
		mustExec(t, db, `INSERT INTO creds (id, token) VALUES (1, 'top-secret-token')`)
		t.Cleanup(func() { db.Exec(`DROP TABLE IF EXISTS creds`) })
		p := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		p.Register(Resource{Model: Post{}, Table: "articles", Name: "posts"})
		h := p.Handler("/admin")
		for _, page := range []string{"/r/posts", "/r/posts/1"} {
			if strings.Contains(get(t, h, page).Body.String(), "top-secret-token") {
				t.Errorf("%s labels a relation by a credential column", page)
			}
		}
	})
}

// A belongs-to into a resource the person may not list is a plain input
// for the key, not a dropdown, and saving it unchanged keeps the link.
func TestARelationThatMayNotBeListedIsAKeyInput(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		rules := AuthorizerFunc(func(ctx Context, q Query) error {
			if q.Resource == "authors" && q.Action == ActionList {
				return ErrForbidden
			}
			return nil
		})
		h := testPanel(db, driver, rules).Handler("/admin")
		edit := get(t, h, "/r/articles/1").Body.String()
		if strings.Contains(edit, `<select id="author_id"`) {
			t.Error("a relation that may not be listed is a dropdown")
		}
		if !strings.Contains(edit, `name="author_id" value="1"`) {
			t.Error("the key input lacks the current key")
		}
		if out := post(t, h, "/r/articles/1", url.Values{"title": {"Kept"}, "author_id": {"1"}}); out.Code != http.StatusSeeOther {
			t.Errorf("saving with the key unchanged: %d, want 303", out.Code)
		}
		var author int
		db.QueryRow(`SELECT author_id FROM articles WHERE id = 1`).Scan(&author)
		if author != 1 {
			t.Errorf("author_id = %d, want 1", author)
		}
	})
}

// An application whose policy is written for the row as a map, which is
// what PolicyAuthorizer passed before the typed record, keeps working: it
// is given the row, not refused for every record.
func TestAMapPolicyIsGivenTheRow(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		gate := authz.New()
		authz.PolicyFor(gate, "articles", func(_ context.Context, _ authz.Actor, ability string, row map[string]any) bool {
			// The published one may not be edited; a list has no row.
			return row == nil || ability == "view" || display(row["title"]) != "First post"
		})
		h := testPanel(db, driver, PolicyAuthorizer(gate, func(Context) (authz.Actor, error) {
			return authz.Actor{ID: "u"}, nil
		})).Handler("/admin")

		if code := get(t, h, "/r/articles").Code; code != http.StatusOK {
			t.Errorf("list: %d", code)
		}
		if code := get(t, h, "/r/articles/2").Code; code != http.StatusOK {
			t.Errorf("edit of an article the policy allows: %d, want 200", code)
		}
		if code := post(t, h, "/r/articles/2", url.Values{"title": {"Renamed"}, "author_id": {"1"}}).Code; code != http.StatusSeeOther {
			t.Errorf("update the policy allows: %d, want 303", code)
		}
		if code := post(t, h, "/r/articles/1/delete", url.Values{}).Code; code != http.StatusForbidden {
			t.Errorf("delete the policy refuses: %d, want 403", code)
		}
	})
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *lockedBuffer) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b.Reset()
}

// captureSlog sends the default logger to a buffer until the test ends. The
// buffer holds each record's level, message and attributes, and not its
// time: tests search it for values that must not be logged, and the time's
// digits can spell one ("7.25" in 02:20:07.251, #431).
func captureSlog(t *testing.T) *lockedBuffer {
	buf := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

// The once-per-resource warning that a row cannot be typed names the
// column and the types, never the cell: the cell is customer data, and the
// log is read by more people than the panel is.
func TestTheUntypedWarningLogsNoCellValue(t *testing.T) {
	logs := captureSlog(t)
	ctx := Context{Context: context.Background(), Request: httptest.NewRequest("GET", "/", nil)}
	base := map[string]any{"id": int64(1), "title": "t", "body": "b", "author_id": int64(1), "views": int64(1), "rating": 1.0,
		"published": int64(1), "secret": "x", "published_at": nil, "created_at": nil}

	for column, cell := range map[string]any{
		"published":    "CUSTOMER-SECRET-123",
		"views":        "CARD 4111111111111111",
		"rating":       "RATING-SECRET",
		"published_at": "TIME-SECRET",
		"id":           uint64(1<<64 - 7),
		"author_id":    7.25,
	} {
		row := map[string]any{}
		for k, v := range base {
			row[k] = v
		}
		row[column] = cell
		p := New(Config{Driver: "sqlite", Authorizer: AllowAll})
		p.Register(Resource{Model: Article{}, Table: "articles"})
		_ = p.allow(ctx, Query{Action: ActionView, Resource: "articles", Record: row})
	}

	s := logs.String()
	for _, leak := range []string{"CUSTOMER-SECRET-123", "4111", "RATING-SECRET", "TIME-SECRET", "18446744073709551609", "7.25"} {
		if strings.Contains(s, leak) {
			t.Errorf("the warning logs a cell value (%s):\n%s", leak, s)
		}
	}
	for _, want := range []string{"column=published", "cell_type=string", "field_type=bool", "resource=articles"} {
		if !strings.Contains(s, want) {
			t.Errorf("the warning lacks %s:\n%s", want, s)
		}
	}
}

// A created record's key is in the audit trail on every database, whatever
// the integer key is named: PostgreSQL has no LastInsertId, and RETURNING
// must name the key.
func TestAuditRecordsANonIDIntegerKeyOnEveryDatabase(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		type Tag struct {
			TagID int    `db:"tag_id"`
			Name  string `db:"name"`
		}
		db.Exec(`DROP TABLE IF EXISTS tags`)
		switch driver {
		case "postgres":
			mustExec(t, db, `CREATE TABLE tags (tag_id SERIAL PRIMARY KEY, name TEXT)`)
		case "sqlite":
			mustExec(t, db, `CREATE TABLE tags (tag_id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT)`)
		default:
			mustExec(t, db, `CREATE TABLE tags (tag_id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(50))`)
		}
		t.Cleanup(func() { db.Exec(`DROP TABLE IF EXISTS tags`) })
		p := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		p.Register(Resource{Model: Tag{}, Table: "tags", PrimaryKey: "tag_id"})
		if err := p.audit.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		h := p.Handler("/admin")
		for _, name := range []string{"x", "y"} {
			if out := post(t, h, "/r/tags", url.Values{"name": {name}}); out.Code != http.StatusSeeOther {
				t.Fatalf("%d %s", out.Code, out.Body.String())
			}
		}
		var id string
		db.QueryRow(`SELECT record_id FROM tjo_admin_audit WHERE resource = 'tags' ORDER BY id DESC LIMIT 1`).Scan(&id)
		var want string
		db.QueryRow(`SELECT tag_id FROM tags WHERE name = 'y'`).Scan(&want)
		if id == "" || id != want {
			t.Errorf("audit record_id = %q, want %q", id, want)
		}
	})
}

// Embedded structs, a common Go model shape, are read as their fields, in
// the columns the panel shows and in the record a typed policy is given.
type embeddedBase struct {
	ID        int       `db:"id"`
	CreatedAt time.Time `db:"created_at"`
}

type EmbeddedBase struct {
	ID        int       `db:"id"`
	CreatedAt time.Time `db:"created_at"`
}

type embeddedUnexported struct {
	embeddedBase
	Title string `db:"title"`
}

type embeddedExported struct {
	EmbeddedBase
	Title string `db:"title"`
}

type embeddedShadowed struct {
	EmbeddedBase
	ID    int64  `db:"id"`
	Title string `db:"title"`
}

type embeddedPointer struct {
	*embeddedBase
	Title string `db:"title"`
}

func TestEmbeddedStructsAreReadAsTheirFields(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	row := map[string]any{"id": int64(9), "title": "t", "created_at": at}

	names := func(r *Resource) []string {
		var out []string
		for _, f := range r.Fields() {
			out = append(out, f.Name)
		}
		return out
	}

	for _, m := range []any{embeddedUnexported{}, embeddedExported{}} {
		r := &Resource{Model: m, Table: "articles"}
		if got := strings.Join(names(r), ","); got != "id,created_at,title" {
			t.Errorf("%T fields = %s, want id,created_at,title", m, got)
		}
		got, err := r.typed(row)
		if err != nil {
			t.Errorf("%T: %v", m, err)
			continue
		}
		var id int
		var created time.Time
		switch v := got.(type) {
		case *embeddedUnexported:
			id, created = v.ID, v.CreatedAt
		case *embeddedExported:
			id, created = v.ID, v.CreatedAt
		}
		if id != 9 || !created.Equal(at) {
			t.Errorf("%T: id %d, created %v: the embedded fields were left zero", m, id, created)
		}
	}

	// One column, two fields: the outer one is the column, and the
	// shadowed one is filled too, since a policy can still read it.
	r := &Resource{Model: embeddedShadowed{}, Table: "articles"}
	if got := strings.Join(names(r), ","); got != "created_at,id,title" {
		t.Errorf("shadowed fields = %s, want created_at,id,title", got)
	}
	got, err := r.typed(row)
	if err != nil {
		t.Fatal(err)
	}
	if v := got.(*embeddedShadowed); v.ID != 9 || v.EmbeddedBase.ID != 9 {
		t.Errorf("shadowed: outer %d, inner %d, want both 9", v.ID, v.EmbeddedBase.ID)
	}

	// An embedded pointer the panel cannot allocate is an error, not a
	// record with zero fields.
	if _, err := (&Resource{Model: embeddedPointer{}, Table: "articles"}).typed(row); err == nil {
		t.Error("an unexported embedded pointer was skipped without an error")
	}
}

// A NUL byte or invalid UTF-8 in the search box or a filter, or a filter
// value its column cannot be compared with, is dropped like a filter on a
// column the resource does not have, not an error: PostgreSQL refuses each
// of them in a parameter.
func TestOddBytesInSearchAndFiltersAreDropped(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		h := testPanel(db, driver, AllowAll).Handler("/admin")
		for _, q := range []string{
			"q=%00", "q=%ff%fe", "q=a%00b", "q=First%00",
			"f_title=%00", "f_title=%ff", "f_body=a%00", "f_published=%00", "f_views=%ff",
			// A value its column cannot be compared with, likewise.
			"f_views=abc", "f_author_id=abc", "f_rating=x", "f_published_at=abc",
		} {
			out := get(t, h, "/r/articles?"+q)
			if out.Code != http.StatusOK {
				t.Errorf("%s: %d", q, out.Code)
				continue
			}
			if n := rowsOf(out.Body.String()); n != 3 {
				t.Errorf("%s: %d rows, want the unfiltered 3", q, n)
			}
		}
		// Ordinary search still works next to them.
		if n := rowsOf(get(t, h, "/r/articles?q=First").Body.String()); n != 1 {
			t.Errorf("q=First found %d rows", n)
		}
	})
}

type embeddedDeep struct {
	OwnerID int `db:"owner_id"`
}

type EmbeddedDeeper struct{ embeddedDeep }

type EmbeddedOwner struct {
	OwnerID int `db:"owner_id"`
}

type EmbeddedOtherOwner struct {
	OwnerID int `db:"owner_id"`
}

// Go promotes EmbeddedOwner.OwnerID (depth 1) over the deeper one.
type embeddedByDepth struct {
	ID int `db:"id"`
	EmbeddedDeeper
	EmbeddedOwner
}

// Two at the same depth: Go promotes neither.
type embeddedAmbiguous struct {
	ID int `db:"id"`
	EmbeddedOwner
	EmbeddedOtherOwner
}

type EmbeddedSecrets struct {
	SSN    string `db:"ssn"`
	Notes  string `db:"notes" admin:"show"`
	Locked string `db:"locked"`
}

type embeddedTagged struct {
	ID              int `db:"id"`
	EmbeddedSecrets `admin:"hidden,readonly"`
}

type embeddedExportedPointer struct {
	ID int `db:"id"`
	*EmbeddedOwner
}

// Every field a column maps to is filled, wherever Go puts it: the one Go
// promotes, the deeper one it shadows and the two it will not choose
// between. A policy reads any of them, and a zero one is an empty owner.
func TestAnEmbeddedColumnFillsEveryFieldItMapsTo(t *testing.T) {
	row := map[string]any{"id": int64(1), "owner_id": int64(42)}

	got, err := (&Resource{Model: embeddedByDepth{}, Table: "x"}).typed(row)
	if err != nil {
		t.Fatal(err)
	}
	if m := got.(*embeddedByDepth); m.OwnerID != 42 || m.EmbeddedDeeper.OwnerID != 42 {
		t.Errorf("by depth: promoted %d, deeper %d, want both 42", m.OwnerID, m.EmbeddedDeeper.OwnerID)
	}

	got, err = (&Resource{Model: embeddedAmbiguous{}, Table: "x"}).typed(row)
	if err != nil {
		t.Fatal(err)
	}
	if m := got.(*embeddedAmbiguous); m.EmbeddedOwner.OwnerID != 42 || m.EmbeddedOtherOwner.OwnerID != 42 {
		t.Errorf("ambiguous: %d and %d, want both 42", m.EmbeddedOwner.OwnerID, m.EmbeddedOtherOwner.OwnerID)
	}
	if n := len((&Resource{Model: embeddedAmbiguous{}, Table: "x"}).Fields()); n != 2 {
		t.Errorf("ambiguous: %d columns, want id and owner_id once", n)
	}

	got, err = (&Resource{Model: embeddedExportedPointer{}, Table: "x"}).typed(row)
	if err != nil || got.(*embeddedExportedPointer).EmbeddedOwner == nil || got.(*embeddedExportedPointer).OwnerID != 42 {
		t.Errorf("an exported embedded pointer: %v %+v", err, got)
	}
}

// The admin tag on an embedded struct reaches its fields: hidden, readonly
// and nosearch narrow every one of them, and a field's own "show" does not
// undo the struct's "hidden".
func TestAnEmbeddedStructsAdminTagReachesItsFields(t *testing.T) {
	r := &Resource{Model: embeddedTagged{}, Table: "x"}
	seen := 0
	for _, f := range r.Fields() {
		if f.Name == "id" {
			continue
		}
		seen++
		if !f.Hidden || !f.ReadOnly || f.Searchable {
			t.Errorf("%s: hidden %v, readonly %v, searchable %v; want hidden, readonly, not searchable", f.Name, f.Hidden, f.ReadOnly, f.Searchable)
		}
	}
	if seen != 3 {
		t.Errorf("%d embedded columns, want 3", seen)
	}

	// A column two fields map to is narrowed by either one's tag.
	for _, f := range (&Resource{Model: embeddedNarrowedTwice{}, Table: "x"}).Fields() {
		if f.Name == "owner_id" && !f.Hidden {
			t.Error("owner_id is hidden on the embedded field and shown on the outer one")
		}
	}
}

type EmbeddedHiddenOwner struct {
	OwnerID int `db:"owner_id" admin:"hidden"`
}

type embeddedNarrowedTwice struct {
	ID      int `db:"id"`
	OwnerID int `db:"owner_id"`
	EmbeddedHiddenOwner
}

type EmbeddedAddress struct {
	Street string `db:"street"`
}

type embeddedAsColumns struct {
	ID int `db:"id"`
	sql.NullString
	EmbeddedAddress `db:"address"`
	EmbeddedOwner   `db:"-"`
}

// An embedded sql.Scanner, and an embedded struct with a db tag, are one
// column each, read by their own Scan: their fields are not columns. One
// tagged db:"-" is no column at all.
func TestAnEmbeddedScannerOrTaggedStructIsOneColumn(t *testing.T) {
	r := &Resource{Model: embeddedAsColumns{}, Table: "x"}
	var names []string
	for _, f := range r.Fields() {
		names = append(names, f.Name)
	}
	if got := strings.Join(names, ","); got != "id,null_string,address" {
		t.Errorf("columns = %s, want id,null_string,address", got)
	}
	got, err := r.typed(map[string]any{"id": int64(1), "null_string": "n", "address": nil})
	if err != nil {
		t.Fatal(err)
	}
	if m := got.(*embeddedAsColumns); !m.Valid || m.String != "n" {
		t.Errorf("the embedded scanner was not scanned: %+v", m.NullString)
	}
}

// Filter values a column cannot be compared with are dropped on every
// database (the list is the unfiltered one), and the ones it can are
// compared, never a 500: Go's parsers accept more than PostgreSQL does
// (1_0, 0x1p2, NaN), and a time is bound as a time, not as Go's text.
func TestFilterValuesThatDoNotFitAreDropped(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		mustExec(t, db, `UPDATE articles SET published_at = created_at`)
		h := testPanel(db, driver, AllowAll).Handler("/admin")
		for _, q := range []string{
			"f_views=abc", "f_views=1e3", "f_views=0x10", "f_views=99999999999999999999", "f_views=1_0",
			"f_rating=NaN", "f_rating=Inf", "f_rating=-Inf", "f_rating=0x1p2", "f_rating=1_0", "f_rating=infinity",
			"f_author_id=abc", "f_author_id=1.5", "f_published=maybe",
			"f_published_at=2026-13-45", "f_created_at=yesterday",
		} {
			out := get(t, h, "/r/articles?"+q)
			if out.Code != http.StatusOK {
				t.Errorf("%s: %d", q, out.Code)
				continue
			}
			if n := rowsOf(out.Body.String()); n != 3 {
				t.Errorf("%s: %d rows, want the unfiltered 3", q, n)
			}
		}
		for _, q := range []string{
			"f_views=%2B10", "f_views=%2010%20", "f_rating=1e3", "f_rating=-.5", "f_published=no",
			"f_published_at=2026-01-02", "f_published_at=2026-01-02T03:04:05.999999999",
			"f_published_at=2026-01-02%2015:04:05.999999999%20-0700%20MST", "f_published_at=2026-01-02%2015:04",
		} {
			if out := get(t, h, "/r/articles?"+q); out.Code != http.StatusOK {
				t.Errorf("%s: %d", q, out.Code)
			}
		}
	})
}

// A key the database did not generate (a default, no auto-increment) is
// audited as the key, or not at all: never the rowid, never 0.
func TestTheAuditNeverRecordsAKeyTheRowDoesNotHave(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		type Code struct {
			Num  int    `db:"num"`
			Name string `db:"name"`
		}
		db.Exec(`DROP TABLE IF EXISTS codes`)
		t.Cleanup(func() { db.Exec(`DROP TABLE IF EXISTS codes`) })
		mustExec(t, db, `CREATE TABLE codes (num INT NOT NULL DEFAULT 7 PRIMARY KEY, name VARCHAR(20))`)
		p := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		p.Register(Resource{Model: Code{}, Table: "codes", PrimaryKey: "num"})
		if err := p.audit.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		if out := post(t, p.Handler("/admin"), "/r/codes", url.Values{"name": {"x"}}); out.Code != http.StatusSeeOther {
			t.Fatalf("%d %s", out.Code, out.Body.String())
		}
		var id string
		db.QueryRow(`SELECT record_id FROM tjo_admin_audit WHERE resource = 'codes'`).Scan(&id)
		want := "7"
		if driver == "mysql" || driver == "mariadb" {
			want = "" // no RETURNING, and LastInsertId is 0 without AUTO_INCREMENT
		}
		if id != want {
			t.Errorf("audit record_id %q, want %q for a row whose key is 7", id, want)
		}
	})
}

// The panel's own datetime-local value ("2006-01-02T15:04", what its form
// writes and readForm reads) is a time filter, not a value dropped as
// unreadable: that minute, in Config.Location.
func TestTheFormsOwnTimeFormatIsAFilter(t *testing.T) {
	r := &Resource{Model: Article{}, Table: "articles", Filters: []Filter{{Field: "published_at"}}}
	active, ignored := r.parseFilters(url.Values{"f_published_at": {"2026-12-19T10:30"}}, r.filters(), time.UTC)
	if len(active) != 1 || len(ignored) != 0 {
		t.Fatalf("active %v, ignored %v: the panel's own time format was dropped", active, ignored)
	}
	a := active[0]
	if a.From != "2026-12-19T10:30" || a.To != "2026-12-19T10:30" {
		t.Errorf("from %q to %q", a.From, a.To)
	}
	if lo, ok := a.lo.(time.Time); !ok || !lo.Equal(time.Date(2026, 12, 19, 10, 30, 0, 0, time.UTC)) {
		t.Errorf("from = %v", a.lo)
	}
	if hi, ok := a.hi.(time.Time); !ok || !a.hiOpen || !hi.Equal(time.Date(2026, 12, 19, 10, 31, 0, 0, time.UTC)) {
		t.Errorf("to = %v (open %v), want the next minute, open", a.hi, a.hiOpen)
	}
}

// A model that embeds a pointer to itself is walked once, not forever.
type selfEmbedding struct {
	ID int `db:"id"`
	//lint:ignore U1000 never read: the walk over it is what is tested
	*selfEmbedding
}

func TestASelfEmbeddingPointerIsWalkedOnce(t *testing.T) {
	done := make(chan []Field, 1)
	go func() { done <- (&Resource{Model: selfEmbedding{}, Table: "x"}).Fields() }()
	select {
	case fs := <-done:
		if len(fs) != 1 || fs[0].Name != "id" {
			t.Errorf("columns = %v, want id", fs)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("walking a self-embedding *T does not end")
	}
}

// SQLite keeps a time as the text it was written as and compares text, so
// a time filter there is bound as the text typed: bound as a time.Time it
// is the driver's own text, which matches no row written as a literal.
func TestSQLiteComparesATimeFilterAsTheTextTyped(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	type Event struct {
		ID   int       `db:"id"`
		Name string    `db:"name"`
		At   time.Time `db:"at"`
	}
	mustExec(t, db, `CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT, at DATETIME)`)
	mustExec(t, db, `INSERT INTO events (name, at) VALUES ('a', '2026-12-19 00:00:00'), ('b', '2026-12-19 10:30:00')`)
	p := New(Config{DB: db, Driver: "sqlite", Authorizer: AllowAll})
	p.Register(Resource{Model: Event{}, Table: "events"})
	h := p.Handler("/admin")
	if n := rowsOf(get(t, h, "/r/events?f_at="+url.QueryEscape("2026-12-19 10:30:00")).Body.String()); n != 1 {
		t.Errorf("f_at as stored: %d rows, want 1", n)
	}
}
