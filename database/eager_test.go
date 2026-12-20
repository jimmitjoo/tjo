package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/tenant"
)

// countingDB counts the queries a builder runs.
type countingDB struct {
	DB
	n atomic.Int32
}

func (c *countingDB) QueryContext(ctx context.Context, q string, args ...interface{}) (*sql.Rows, error) {
	c.n.Add(1)
	return c.DB.QueryContext(ctx, q, args...)
}

type ePost struct {
	ID       int64 `db:"id"`
	Title    string
	Comments []*eComment
	Author   *eAuthor
	AuthorID sql.NullInt64 `db:"author_id"`
}

type eComment struct {
	ID     int64  `db:"id"`
	PostID int64  `db:"post_id"`
	Body   string `db:"body"`
}

type eAuthor struct {
	ID   int64  `db:"id"`
	Name string `db:"name"`
}

func eagerDB(t *testing.T, e testdb.Engine) (*countingDB, func() *QueryBuilder) {
	t.Helper()
	db, d := e.Open(t), qbDialect(e.Kind)
	for _, s := range []string{
		`CREATE TABLE authors (id INTEGER PRIMARY KEY, name VARCHAR(64) NOT NULL)`,
		`CREATE TABLE comments (id INTEGER PRIMARY KEY, post_id INTEGER NOT NULL, organization_id VARCHAR(64) NOT NULL, body VARCHAR(64) NOT NULL, deleted_at TIMESTAMP NULL)`,
		`INSERT INTO authors (id, name) VALUES (1, 'ada'), (2, 'bob')`,
		`INSERT INTO comments (id, post_id, organization_id, body) VALUES (1, 1, 'org_1', 'a'), (2, 1, 'org_1', 'b'), (3, 2, 'org_2', 'c'), (5, 1, 'org_1', 'e')`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if _, err := db.Exec(d.rebind(`INSERT INTO comments (id, post_id, organization_id, body, deleted_at) VALUES (4, 2, 'org_2', 'gone', ?)`), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	c := &countingDB{DB: db}
	return c, func() *QueryBuilder { return newQueryBuilderWithDB(c, db).WithDialect(d) }
}

func posts(ids ...int64) []*ePost {
	out := make([]*ePost, len(ids))
	for i, id := range ids {
		out[i] = &ePost{ID: id}
	}
	return out
}

func postKey(p *ePost) int64       { return p.ID }
func commentKey(c *eComment) int64 { return c.PostID }
func setComments(p *ePost, cs []*eComment) {
	p.Comments = cs
}

func bodies(p *ePost) string {
	var b []string
	for _, c := range p.Comments {
		b = append(b, c.Body)
	}
	return strings.Join(b, ",")
}

func TestLoadManyInOneQuery(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db, qb := eagerDB(t, e)
		ctx := context.Background()

		ps := posts(1, 2, 3, 1)
		if err := LoadMany(ctx, qb().Table("comments").OrderBy("id", "DESC"), ps, "post_id", postKey, commentKey, setComments); err != nil {
			t.Fatal(err)
		}
		if n := db.n.Load(); n != 1 {
			t.Errorf("%d queries", n)
		}
		if got := fmt.Sprint(bodies(ps[0]), "|", bodies(ps[1]), "|", bodies(ps[2]), "|", bodies(ps[3])); got != "e,b,a|gone,c||e,b,a" {
			t.Errorf("children %s", got)
		}
		if ps[2].Comments == nil || len(ps[2].Comments) != 0 {
			t.Errorf("a post without comments got %#v", ps[2].Comments)
		}
		if &ps[0].Comments[0] == &ps[3].Comments[0] {
			t.Error("two parents share one slice")
		}

		// 50 parents are one query, 1,200 are three.
		for _, c := range []struct{ parents, queries int }{{50, 1}, {1200, 3}} {
			db.n.Store(0)
			var ids []int64
			for i := 1; i <= c.parents; i++ {
				ids = append(ids, int64(i))
			}
			ps := posts(ids...)
			if err := LoadMany(ctx, qb().Table("comments"), ps, "post_id", postKey, commentKey, setComments); err != nil {
				t.Fatal(err)
			}
			if n := db.n.Load(); int(n) != c.queries {
				t.Errorf("%d parents: %d queries", c.parents, n)
			}
			if len(ps[0].Comments) != 3 || len(ps[c.parents-1].Comments) != 0 {
				t.Errorf("%d parents: first %d, last %d", c.parents, len(ps[0].Comments), len(ps[c.parents-1].Comments))
			}
		}

		// Keys are asked for once: 600 parents of one post are one query.
		db.n.Store(0)
		same := make([]int64, 600)
		for i := range same {
			same[i] = 1
		}
		ps = posts(same...)
		if err := LoadMany(ctx, qb().Table("comments"), ps, "post_id", postKey, commentKey, setComments); err != nil {
			t.Fatal(err)
		}
		if n := db.n.Load(); n != 1 || len(ps[599].Comments) != 3 {
			t.Errorf("600 parents of one post: %d queries, last has %d", n, len(ps[599].Comments))
		}

		// No parents, no query.
		db.n.Store(0)
		if err := LoadMany(ctx, qb().Table("comments"), []*ePost(nil), "post_id", postKey, commentKey, setComments); err != nil {
			t.Fatal(err)
		}
		if n := db.n.Load(); n != 0 {
			t.Errorf("no parents: %d queries", n)
		}
	})
}

// The batch keeps everything the builder says, and nothing in it widens the
// batch to other parents' rows.
func TestLoadManyKeepsTheBuildersScope(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		_, qb := eagerDB(t, e)
		ctx := context.Background()
		load := func(b *QueryBuilder, ctx context.Context, ids ...int64) ([]*ePost, error) {
			ps := posts(ids...)
			return ps, LoadMany(ctx, b, ps, "post_id", postKey, commentKey, setComments)
		}

		// An OrWhere in the builder cannot reach post 2's comments when only
		// post 1 is loaded.
		ps, err := load(qb().Table("comments").Where("body", "=", "a").OrWhere("body", "=", "c").OrderBy("id", "ASC"), ctx, 1)
		if err != nil || bodies(ps[0]) != "a" {
			t.Errorf("OrWhere: %q %v", bodies(ps[0]), err)
		}

		// The soft-delete filter stays.
		ps, err = load(qb().Table("comments").WhereNull("deleted_at").OrderBy("id", "ASC"), ctx, 2)
		if err != nil || bodies(ps[0]) != "c" {
			t.Errorf("deleted_at: %q %v", bodies(ps[0]), err)
		}

		// A Require scope, which is what auth.ScopeTo adds, stays.
		ps, err = load(qb().Table("comments").Require("organization_id", "=", "org_1").OrderBy("id", "ASC"), ctx, 1, 2)
		if err != nil || bodies(ps[0]) != "a,b,e" || bodies(ps[1]) != "" {
			t.Errorf("Require: %q %q %v", bodies(ps[0]), bodies(ps[1]), err)
		}

		// And so does tenancy.
		scoped := func() *QueryBuilder {
			return qb().WithTenancy(TenantScope{Column: "organization_id", Tables: []string{"comments"}}).Table("comments").OrderBy("id", "ASC")
		}
		ps, err = load(scoped(), tenant.With(ctx, "org_2"), 1, 2)
		if err != nil || bodies(ps[0]) != "" || bodies(ps[1]) != "c,gone" {
			t.Errorf("tenancy: %q %q %v", bodies(ps[0]), bodies(ps[1]), err)
		}
		if _, err := load(scoped(), ctx, 1); !errors.Is(err, ErrNoTenant) {
			t.Errorf("no tenant: %v", err)
		}

		// The caller's builder is not changed.
		b := qb().Table("comments").Where("body", "=", "a")
		before, _, _ := b.ToSQL()
		if _, err := load(b, ctx, 1, 2); err != nil {
			t.Fatal(err)
		}
		if after, _, _ := b.ToSQL(); after != before {
			t.Errorf("the builder changed: %s, then %s", before, after)
		}
	})
}

func TestLoadRefusesWhatWouldBeWrong(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db, qb := eagerDB(t, e)
		ctx := context.Background()
		for name, b := range map[string]*QueryBuilder{
			"limit":  qb().Table("comments").Limit(1),
			"offset": qb().Table("comments").Offset(1),
			"union":  qb().Table("comments").Union(qb().Table("comments")),
			"column": qb().Table("comments"),
		} {
			col := "post_id"
			if name == "column" {
				col = "post_id; DROP TABLE comments"
			}
			db.n.Store(0)
			ps := posts(1)
			called := false
			err := LoadMany(ctx, b, ps, col, postKey, commentKey, func(*ePost, []*eComment) { called = true })
			if err == nil || called || db.n.Load() != 0 {
				t.Errorf("%s: err %v, set %v, %d queries", name, err, called, db.n.Load())
			}
		}
		// A failing query sets nothing.
		called := false
		err := LoadMany(ctx, qb().Table("no_such_table"), posts(1), "post_id", postKey, commentKey, func(*ePost, []*eComment) { called = true })
		if err == nil || called {
			t.Errorf("failing query: %v, set %v", err, called)
		}
	})
}

func TestLoadOne(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db, qb := eagerDB(t, e)
		ctx := context.Background()
		ps := []*ePost{
			{ID: 1, AuthorID: sql.NullInt64{Int64: 1, Valid: true}},
			{ID: 2, AuthorID: sql.NullInt64{Int64: 2, Valid: true}},
			{ID: 3}, // no author
			{ID: 4, AuthorID: sql.NullInt64{Int64: 9, Valid: true}}, // a missing one
			{ID: 5, AuthorID: sql.NullInt64{Int64: 1, Valid: true}}, // ada again
		}
		set := 0
		err := LoadOne(ctx, qb().Table("authors"), ps, "id",
			func(p *ePost) (int64, bool) { return p.AuthorID.Int64, p.AuthorID.Valid },
			func(a *eAuthor) int64 { return a.ID },
			func(p *ePost, a *eAuthor) { set++; p.Author = a })
		if err != nil {
			t.Fatal(err)
		}
		if n := db.n.Load(); n != 1 {
			t.Errorf("%d queries", n)
		}
		name := func(p *ePost) string {
			if p.Author == nil {
				return "-"
			}
			return p.Author.Name
		}
		if got := fmt.Sprint(name(ps[0]), name(ps[1]), name(ps[2]), name(ps[3]), name(ps[4])); got != "adabob--ada" || set != 3 {
			t.Errorf("authors %s, set %d", got, set)
		}

		// No keys, no query.
		db.n.Store(0)
		if err := LoadOne(ctx, qb().Table("authors"), []*ePost{{ID: 3}}, "id",
			func(p *ePost) (int64, bool) { return 0, false },
			func(a *eAuthor) int64 { return a.ID },
			func(*ePost, *eAuthor) { t.Error("set without a key") }); err != nil {
			t.Fatal(err)
		}
		if n := db.n.Load(); n != 0 {
			t.Errorf("no keys: %d queries", n)
		}
	})
}

// What would be refused with parents is refused without them too, before
// any query runs: an empty list is not a way around a check (review of #393).
func TestLoadFailsClosedWithoutParents(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db, qb := eagerDB(t, e)
		ctx := context.Background()
		tenancy := TenantScope{Column: "organization_id", Tables: []string{"comments"}}
		for name, c := range map[string]struct {
			b          *QueryBuilder
			parentKey  func(*ePost) int64
			childKey   func(*eComment) int64
			set        func(*ePost, []*eComment)
			wantTenant bool
		}{
			"builder error": {b: qb().Table("comments").Where("bad column", "=", 1), parentKey: postKey, childKey: commentKey, set: setComments},
			"no table":      {b: qb(), parentKey: postKey, childKey: commentKey, set: setComments},
			"no parentKey":  {b: qb().Table("comments"), childKey: commentKey, set: setComments},
			"no childKey":   {b: qb().Table("comments"), parentKey: postKey, set: setComments},
			"no set":        {b: qb().Table("comments"), parentKey: postKey, childKey: commentKey},
			"no tenant":     {b: qb().WithTenancy(tenancy).Table("comments"), parentKey: postKey, childKey: commentKey, set: setComments, wantTenant: true},
		} {
			for _, ps := range [][]*ePost{nil, posts(1)} {
				db.n.Store(0)
				err := LoadMany(ctx, c.b, ps, "post_id", c.parentKey, c.childKey, c.set)
				if err == nil || db.n.Load() != 0 || (c.wantTenant && !errors.Is(err, ErrNoTenant)) {
					t.Errorf("%s, %d parents: %v, %d queries", name, len(ps), err, db.n.Load())
				}
			}
		}
		for name, f := range map[string]func() error{
			"no parentKey": func() error {
				return LoadOne[*ePost, *eComment, int64](ctx, qb().Table("comments"), nil, "post_id", nil, commentKey, func(*ePost, *eComment) {})
			},
			"no childKey": func() error {
				return LoadOne[*ePost, *eComment, int64](ctx, qb().Table("comments"), nil, "post_id", func(*ePost) (int64, bool) { return 0, false }, nil, func(*ePost, *eComment) {})
			},
			"no set": func() error {
				return LoadOne[*ePost, *eComment, int64](ctx, qb().Table("comments"), nil, "post_id", func(*ePost) (int64, bool) { return 0, false }, commentKey, nil)
			},
		} {
			if err := f(); err == nil {
				t.Errorf("LoadOne %s: no error", name)
			}
		}
		db.n.Store(0)
		err := LoadOne(ctx, qb().WithTenancy(tenancy).Table("comments"), []*ePost{{ID: 3}}, "post_id",
			func(*ePost) (int64, bool) { return 0, false }, commentKey, func(*ePost, *eComment) {})
		if !errors.Is(err, ErrNoTenant) || db.n.Load() != 0 {
			t.Errorf("LoadOne without keys or tenant: %v, %d queries", err, db.n.Load())
		}
	})
}

// A join and a table-qualified column work with tenancy (review of #393).
func TestLoadManyWithAJoinAndAQualifiedColumn(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		_, qb := eagerDB(t, e)
		ctx := tenant.With(context.Background(), "org_1")
		b := qb().WithTenancy(TenantScope{Column: "organization_id", Tables: []string{"comments"}}).
			Table("comments").Select("comments.id", "comments.post_id", "comments.body").
			LeftJoin("authors", "authors.id = comments.post_id").OrderBy("comments.id", "ASC")
		ps := posts(1, 2)
		if err := LoadMany(ctx, b, ps, "comments.post_id", postKey, commentKey, setComments); err != nil {
			t.Fatal(err)
		}
		if bodies(ps[0]) != "a,b,e" || bodies(ps[1]) != "" {
			t.Errorf("children %q %q", bodies(ps[0]), bodies(ps[1]))
		}
	})
}
