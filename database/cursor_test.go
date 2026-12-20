package database

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/tenant"
)

type cursorCountingDB struct {
	DB
	n atomic.Int32
}

func (c *cursorCountingDB) QueryContext(ctx context.Context, q string, args ...interface{}) (*sql.Rows, error) {
	c.n.Add(1)
	return c.DB.QueryContext(ctx, q, args...)
}

type cRow struct {
	ID    int64     `db:"id"`
	Score int64     `db:"score"`
	Org   string    `db:"organization_id"`
	At    time.Time `db:"at"`
}

var testCursors = mustCursors([]byte("0123456789abcdef0123456789abcdef"))

func mustCursors(key []byte) *Cursors {
	c, err := NewCursors(key)
	if err != nil {
		panic(err)
	}
	return c
}

func cursorDB(t *testing.T, e testdb.Engine, n int) (*sql.DB, *cursorCountingDB, func() *QueryBuilder) {
	t.Helper()
	db, d := e.Open(t), qbDialect(e.Kind)
	at := "TIMESTAMP"
	if e.Kind == testdb.KindMySQL {
		at = "DATETIME(6)"
	}
	if _, err := db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, score INTEGER NOT NULL, organization_id VARCHAR(16) NOT NULL, at ` + at + ` NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	// One transaction: 1,000 autocommits were most of the walk's time.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i++ {
		org := "org_1"
		if i%7 == 0 {
			org = "org_2"
		}
		if _, err := tx.Exec(d.rebind(`INSERT INTO items (id, score, organization_id, at) VALUES (?, ?, ?, ?)`), i, i%10, org, base.Add(time.Duration(i%13)*time.Minute+time.Duration(i%3)*1234*time.Microsecond)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	c := &cursorCountingDB{DB: db}
	return db, c, func() *QueryBuilder { return newQueryBuilderWithDB(c, db).WithDialect(d) }
}

func rowValues(r cRow) []any { return []any{r.Score, r.ID} }

var (
	ascKeys   = []SortKey{{Column: "score"}, {Column: "id"}}
	descKeys  = []SortKey{{Column: "score", Desc: true}, {Column: "id", Desc: true}}
	mixedKeys = []SortKey{{Column: "score", Desc: true}, {Column: "id"}}
)

// less orders rows by keys, as the database should.
func less(keys []SortKey, a, b cRow) bool {
	av, bv := rowValues(a), rowValues(b)
	for i, k := range keys {
		x, y := av[i].(int64), bv[i].(int64)
		if x == y {
			continue
		}
		return (x < y) != k.Desc
	}
	return false
}

// Walking 1,000 rows with inserts and deletes between pages visits every row
// that survives the walk exactly once, in order, whichever way it sorts
// (#394 done-when).
func TestCursorWalkSurvivesWritesBetweenPages(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		for name, keys := range map[string][]SortKey{"asc": ascKeys, "desc": descKeys, "mixed": mixedKeys} {
			t.Run(name, func(t *testing.T) {
				db, _, qb := cursorDB(t, e, 1000)
				d := qbDialect(e.Kind)
				rng := rand.New(rand.NewPCG(1, uint64(len(name))))
				deleted, inserted := map[int64]bool{}, map[int64]bool{}
				seen := map[int64]int{}
				var order []cRow
				next, pages := "", 0
				for {
					page, err := CursorPaginate(context.Background(), testCursors, qb().Table("items"), next, 37, keys, rowValues)
					if err != nil {
						t.Fatal(err)
					}
					pages++
					for _, r := range page.Items {
						seen[r.ID]++
						order = append(order, r)
					}
					if page.Next == "" {
						break
					}
					next = page.Next
					// Between pages: delete two rows anywhere, insert two.
					for range 2 {
						id := int64(1 + rng.IntN(1000))
						if _, err := db.Exec(d.rebind(`DELETE FROM items WHERE id = ?`), id); err != nil {
							t.Fatal(err)
						}
						if seen[id] == 0 {
							deleted[id] = true
						}
						nid := int64(2000 + len(inserted))
						inserted[nid] = true
						if _, err := db.Exec(d.rebind(`INSERT INTO items (id, score, organization_id, at) VALUES (?, ?, 'org_1', ?)`), nid, rng.IntN(10), time.Now().UTC()); err != nil {
							t.Fatal(err)
						}
					}
					if pages > 200 {
						t.Fatal("the walk does not end")
					}
				}
				for id := int64(1); id <= 1000; id++ {
					switch {
					case deleted[id] && seen[id] > 0:
						t.Errorf("row %d was seen after it was deleted", id)
					case !deleted[id] && seen[id] != 1:
						t.Errorf("row %d seen %d times", id, seen[id])
					}
				}
				for id, n := range seen {
					if n > 1 {
						t.Errorf("row %d seen %d times", id, n)
					}
				}
				for i := 1; i < len(order); i++ {
					if less(keys, order[i], order[i-1]) {
						t.Fatalf("out of order at %d: %+v then %+v", i, order[i-1], order[i])
					}
				}
			})
		}
	})
}

// Prev walks the same pages back.
func TestCursorPrevWalksBack(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		_, _, qb := cursorDB(t, e, 95)
		ctx := context.Background()
		var forward [][]int64
		var last CursorPage[cRow]
		cur := ""
		for {
			p, err := CursorPaginate(ctx, testCursors, qb().Table("items"), cur, 20, mixedKeys, rowValues)
			if err != nil {
				t.Fatal(err)
			}
			if len(forward) == 0 && p.Prev != "" {
				t.Error("the first page has a Prev")
			}
			forward = append(forward, rowIDs(p.Items))
			last = p
			if p.Next == "" {
				break
			}
			cur = p.Next
		}
		if len(forward) != 5 || len(forward[4]) != 15 {
			t.Fatalf("pages %v", forward)
		}
		back := [][]int64{rowIDs(last.Items)}
		for cur := last.Prev; cur != ""; {
			p, err := CursorPaginate(ctx, testCursors, qb().Table("items"), cur, 20, mixedKeys, rowValues)
			if err != nil {
				t.Fatal(err)
			}
			if p.Next == "" {
				t.Error("a page reached by Prev has no Next")
			}
			back = append(back, rowIDs(p.Items))
			cur = p.Prev
		}
		slices.Reverse(back)
		if fmt.Sprint(back) != fmt.Sprint(forward) {
			t.Errorf("back %v\nforward %v", back, forward)
		}
	})
}

func rowIDs(rs []cRow) []int64 {
	out := []int64{}
	for _, r := range rs {
		out = append(out, r.ID)
	}
	return out
}

// A cursor that tjo did not issue for this listing is ErrInvalidCursor, and
// no query runs.
func TestCursorRefusesTamperedCursors(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		_, db, qb := cursorDB(t, e, 30)
		ctx := context.Background()
		p, err := CursorPaginate(ctx, testCursors, qb().Table("items"), "", 10, ascKeys, rowValues)
		if err != nil || p.Next == "" {
			t.Fatal(p, err)
		}
		raw, _ := base64.RawURLEncoding.DecodeString(p.Next)
		flipped := append([]byte(nil), raw...)
		flipped[len(flipped)/2] ^= 1
		other := mustCursors([]byte("another key of at least 32 bytes!"))
		otherPage, _ := CursorPaginate(ctx, other, qb().Table("items"), "", 10, ascKeys, rowValues)
		descPage, _ := CursorPaginate(ctx, testCursors, qb().Table("items"), "", 10, descKeys, func(r cRow) []any { return []any{r.Score, r.ID} })
		for name, c := range map[string]struct {
			cursor string
			keys   []SortKey
			table  string
		}{
			"flipped byte":     {base64.RawURLEncoding.EncodeToString(flipped), ascKeys, "items"},
			"bad base64":       {"!!!" + p.Next, ascKeys, "items"},
			"truncated":        {p.Next[:len(p.Next)/2], ascKeys, "items"},
			"another key":      {otherPage.Next, ascKeys, "items"},
			"another key list": {descPage.Next, ascKeys, "items"},
			"another table":    {p.Next, ascKeys, "other_items"},
			"too long":         {strings.Repeat("A", 9000), ascKeys, "items"},
		} {
			db.n.Store(0)
			_, err := CursorPaginate(ctx, testCursors, qb().Table(c.table), c.cursor, 10, c.keys, rowValues)
			if !errors.Is(err, ErrInvalidCursor) || db.n.Load() != 0 {
				t.Errorf("%s: %v, %d queries", name, err, db.n.Load())
			}
		}
	})
}

func TestCursorRefusesWhatWouldBeWrong(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		_, db, qb := cursorDB(t, e, 5)
		ctx := context.Background()
		for name, c := range map[string]struct {
			b       *QueryBuilder
			perPage int
			keys    []SortKey
			values  func(cRow) []any
		}{
			"order by":     {qb().Table("items").OrderBy("id", "ASC"), 2, ascKeys, rowValues},
			"limit":        {qb().Table("items").Limit(2), 2, ascKeys, rowValues},
			"offset":       {qb().Table("items").Offset(2), 2, ascKeys, rowValues},
			"union":        {qb().Table("items").Union(qb().Table("items")), 2, ascKeys, rowValues},
			"no keys":      {qb().Table("items"), 2, nil, rowValues},
			"bad key":      {qb().Table("items"), 2, []SortKey{{Column: "id; --"}}, rowValues},
			"per page 0":   {qb().Table("items"), 0, ascKeys, rowValues},
			"per page big": {qb().Table("items"), 1001, ascKeys, rowValues},
			"no values":    {qb().Table("items"), 2, ascKeys, nil},
			"no table":     {qb(), 2, ascKeys, rowValues},
			"same column":  {qb().Table("items"), 2, []SortKey{{Column: "score"}, {Column: "score", Desc: true}}, rowValues},
		} {
			db.n.Store(0)
			if _, err := CursorPaginate(ctx, testCursors, c.b, "", c.perPage, c.keys, c.values); err == nil || db.n.Load() != 0 {
				t.Errorf("%s: %v, %d queries", name, err, db.n.Load())
			}
		}
		// values that do not fit the keys are found on the first page.
		for name, f := range map[string]func(cRow) []any{
			"count": func(r cRow) []any { return []any{r.ID} },
			"nil":   func(r cRow) []any { return []any{nil, r.ID} },
			"type":  func(r cRow) []any { return []any{struct{}{}, r.ID} },
			"nan":   func(r cRow) []any { return []any{math.NaN(), r.ID} },
			"inf":   func(r cRow) []any { return []any{math.Inf(1), r.ID} },
			"uint":  func(r cRow) []any { return []any{uint64(math.MaxInt64) + 1, r.ID} },
			"typed nil": func(r cRow) []any {
				var p *int64
				return []any{p, r.ID}
			},
		} {
			if _, err := CursorPaginate(ctx, testCursors, qb().Table("items"), "", 2, ascKeys, f); err == nil {
				t.Errorf("values %s: no error", name)
			}
		}
		// A builder without a table is the program's mistake, not a bad
		// cursor: it must not become a 400.
		first, err := CursorPaginate(ctx, testCursors, qb().Table("items"), "", 2, ascKeys, rowValues)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := CursorPaginate(ctx, testCursors, qb(), first.Next, 2, ascKeys, rowValues); err == nil || errors.Is(err, ErrInvalidCursor) {
			t.Errorf("no table, with a cursor: %v", err)
		}
		// A listing that fits on one page checks values too, so the mistake
		// shows on the first request, not when the table grows.
		if _, err := CursorPaginate(ctx, testCursors, qb().Table("items"), "", 10, ascKeys, func(r cRow) []any { return []any{r.ID} }); err == nil {
			t.Error("one page with wrong values: no error")
		}
		if _, err := CursorPaginate[cRow](ctx, nil, qb().Table("items"), "", 2, ascKeys, rowValues); err == nil {
			t.Error("no Cursors: no error")
		}
	})
}

// The builder's scope stays: OrWhere, Require and tenancy.
func TestCursorKeepsTheBuildersScope(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		_, _, qb := cursorDB(t, e, 60)
		ctx := context.Background()
		walk := func(ctx context.Context, b func() *QueryBuilder) []int64 {
			var all []int64
			cur := ""
			for {
				p, err := CursorPaginate(ctx, testCursors, b(), cur, 4, ascKeys, rowValues)
				if err != nil {
					t.Fatal(err)
				}
				all = append(all, rowIDs(p.Items)...)
				if p.Next == "" {
					return all
				}
				cur = p.Next
			}
		}
		// score 3 or score 4: an OrWhere must not let the cursor's condition
		// slip, which would repeat or skip rows.
		got := walk(ctx, func() *QueryBuilder {
			return qb().Table("items").Where("score", "=", 3).OrWhere("score", "=", 4)
		})
		var want []int64
		for s := int64(3); s <= 4; s++ {
			for id := int64(1); id <= 60; id++ {
				if id%10 == s {
					want = append(want, id)
				}
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("OrWhere: %v, want %v", got, want)
		}
		for name, b := range map[string]func() *QueryBuilder{
			"require": func() *QueryBuilder { return qb().Table("items").Require("organization_id", "=", "org_2") },
			"tenancy": func() *QueryBuilder {
				return qb().WithTenancy(TenantScope{Column: "organization_id", Tables: []string{"items"}}).Table("items")
			},
		} {
			got := walk(tenant.With(ctx, "org_2"), b)
			if len(got) != 8 {
				t.Errorf("%s: %v", name, got)
			}
			for _, id := range got {
				if id%7 != 0 {
					t.Errorf("%s: row %d of org_1", name, id)
				}
			}
		}
	})
}

// A time sort key round-trips through the cursor on every database.
func TestCursorWithATimeKey(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		_, _, qb := cursorDB(t, e, 40)
		keys := []SortKey{{Column: "at", Desc: true}, {Column: "id"}}
		values := func(r cRow) []any { return []any{r.At, r.ID} }
		seen := map[int64]bool{}
		cur := ""
		for {
			p, err := CursorPaginate(context.Background(), testCursors, qb().Table("items"), cur, 7, keys, values)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range p.Items {
				if seen[r.ID] {
					t.Fatalf("row %d twice", r.ID)
				}
				seen[r.ID] = true
			}
			if p.Next == "" {
				break
			}
			cur = p.Next
		}
		if len(seen) != 40 {
			t.Errorf("saw %d rows", len(seen))
		}

	})
}

func TestNewCursorsNeedsALongKey(t *testing.T) {
	for _, k := range [][]byte{nil, []byte("short"), make([]byte, 31)} {
		if c, err := NewCursors(k); err == nil || c != nil {
			t.Errorf("%d bytes: %v", len(k), err)
		}
	}
	key := []byte("0123456789abcdef0123456789abcdef")
	c, err := NewCursors(key)
	if err != nil {
		t.Fatal(err)
	}
	key[0] = 'x'
	if c.key[0] != '0' {
		t.Error("the key was not copied")
	}
}

// One key is one comparison; several are expanded, in parentheses of their
// own so nothing around them can change what they mean.
func TestKeysetConditionShape(t *testing.T) {
	sql, params := keysetCondition([]SortKey{{Column: "id"}}, []any{int64(5)}, false)
	if sql != "(id > ?)" || len(params) != 1 {
		t.Errorf("one key: %s %v", sql, params)
	}
	sql, _ = keysetCondition([]SortKey{{Column: "id", Desc: true}}, []any{int64(5)}, true)
	if sql != "(id > ?)" {
		t.Errorf("one descending key, back: %s", sql)
	}
	sql, params = keysetCondition(mixedKeys, []any{int64(3), int64(9)}, false)
	if sql != "(score <= ? AND (score < ? OR (score = ? AND id > ?)))" || len(params) != 4 {
		t.Errorf("two keys: %s %v", sql, params)
	}
}

// An empty page has no cursors and a non-nil, empty list.
func TestCursorEmptyPage(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		_, _, qb := cursorDB(t, e, 3)
		p, err := CursorPaginate(context.Background(), testCursors, qb().Table("items").Where("score", "=", 99), "", 5, ascKeys, rowValues)
		if err != nil || p.Items == nil || len(p.Items) != 0 || p.Next != "" || p.Prev != "" {
			t.Errorf("%+v %v", p, err)
		}
	})
}

type keyRow struct {
	ID  int64  `db:"id"`
	Key string `db:"k"`
}

// walkKeys pages through keys, perPage at a time, ordered by k and id, and
// returns the ids in the order the pages gave them.
func walkKeys(t *testing.T, qb func() *QueryBuilder, perPage int) ([]int64, error) {
	t.Helper()
	keys := []SortKey{{Column: "k"}, {Column: "id"}}
	values := func(r keyRow) []any { return []any{r.Key, r.ID} }
	var ids []int64
	cur := ""
	for range 100 {
		p, err := CursorPaginate(context.Background(), testCursors, qb().Table("cursor_keys"), cur, perPage, keys, values)
		if err != nil {
			return ids, err
		}
		for _, r := range p.Items {
			ids = append(ids, r.ID)
		}
		if p.Next == "" {
			return ids, nil
		}
		cur = p.Next
	}
	t.Fatal("the walk did not end")
	return nil, nil
}

// A sort value that is not valid UTF-8 is a position like any other: the
// walk shows every row once (#623).
func TestCursorKeepsASortValueThatIsNotUTF8(t *testing.T) {
	// The cursor itself keeps the bytes, whatever the database.
	values := []any{"a\xffb\xfe", int64(1)}
	s, err := testCursors.decode(testCursors.encode(cursorState{fingerprint: "f", values: values}), "f", 2)
	if err != nil || !slices.Equal(s.values, values) {
		t.Fatalf("a cursor for %q decodes as %q, %v", values, s.values, err)
	}

	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		// A PostgreSQL text value is always valid UTF-8, so the key there is
		// bytea, which docs/query-builder.md says a cursor does not support.
		column := "TEXT"
		switch e.Kind {
		case testdb.KindPostgres:
			column = "BYTEA"
		case testdb.KindMySQL:
			column = "VARBINARY(16)"
		}
		db, d := e.Open(t), qbDialect(e.Kind)
		if _, err := db.Exec(`CREATE TABLE cursor_keys (id INTEGER PRIMARY KEY, k ` + column + ` NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		// Rows 2 and 3 sort after "\xef\xbf\xbd", the U+FFFD that a lossy
		// cursor would turn the key of row 1 into.
		for id, k := range map[int64]string{1: "\xff\x01", 2: "\xf0", 3: "\xef\xc0", 4: "\x7f"} {
			var v any = k
			if e.Kind == testdb.KindPostgres {
				v = []byte(k)
			}
			if _, err := db.Exec(d.rebind(`INSERT INTO cursor_keys (id, k) VALUES (?, ?)`), id, v); err != nil {
				t.Fatal(err)
			}
		}
		qb := func() *QueryBuilder { return newQueryBuilderWithDB(db, db).WithDialect(d) }
		ids, err := walkKeys(t, qb, 1)
		want := []int64{4, 3, 2, 1}
		if !slices.Equal(ids, want[:min(len(ids), len(want))]) {
			t.Fatalf("the walk gave rows %v, want %v or the start of it", ids, want)
		}
		switch {
		case e.Kind == testdb.KindPostgres:
			// Not supported, but never a wrong page: the value is bound as
			// text, which PostgreSQL refuses.
			if err == nil {
				t.Errorf("a bytea key walked as %v with no error: say so in docs/query-builder.md", ids)
			}
		case err != nil:
			t.Fatal(err)
		case len(ids) != len(want):
			t.Errorf("the walk gave rows %v, want %v", ids, want)
		}
	})
}

// A sort value too long for a cursor is an error on the page that would
// issue it, not a cursor the next request is refused with (#623).
func TestCursorTooLongIsAnErrorWhereItIsIssued(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db, d := e.Open(t), qbDialect(e.Kind)
		if _, err := db.Exec(`CREATE TABLE cursor_keys (id INTEGER PRIMARY KEY, k VARCHAR(8000) NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		for id := int64(1); id <= 2; id++ {
			if _, err := db.Exec(d.rebind(`INSERT INTO cursor_keys (id, k) VALUES (?, ?)`), id, strings.Repeat("a", 7000)); err != nil {
				t.Fatal(err)
			}
		}
		qb := func() *QueryBuilder { return newQueryBuilderWithDB(db, db).WithDialect(d) }
		ids, err := walkKeys(t, qb, 1)
		if err == nil {
			t.Fatalf("the walk gave rows %v with no error, from cursors of 7000-byte values", ids)
		}
		if !errors.Is(err, ErrCursorTooLong) || len(ids) != 0 {
			t.Errorf("got rows %v, then %v; want the first page to fail", ids, err)
		}
	})
}

// A cursor of exactly maxCursorLen bytes is issued, since decode takes it,
// and one byte more is ErrCursorTooLong (#623).
func TestCursorOfExactlyTheLimitIsIssued(t *testing.T) {
	at := func(n int) cursorState {
		return cursorState{fingerprint: "f", values: []any{strings.Repeat("a", n), int64(1)}}
	}
	n := 0
	for len(testCursors.encode(at(n+1))) <= maxCursorLen {
		n++
	}
	if got := len(testCursors.encode(at(n))); got != maxCursorLen {
		t.Fatalf("no value makes a cursor of exactly %d bytes (closest %d)", maxCursorLen, got)
	}
	cursor, err := testCursors.issue(at(n))
	if err != nil {
		t.Fatalf("a cursor of %d bytes: %v", len(cursor), err)
	}
	if _, err := testCursors.decode(cursor, "f", 2); err != nil {
		t.Fatalf("an issued cursor of %d bytes does not decode: %v", len(cursor), err)
	}
	if _, err := testCursors.issue(at(n + 1)); !errors.Is(err, ErrCursorTooLong) {
		t.Fatalf("a cursor of %d bytes: %v, want ErrCursorTooLong", len(testCursors.encode(at(n+1))), err)
	}
}

// A cursor issued in this format decodes to the same position in every
// later release: a change to the format must keep this one (#623). It holds
// one value of each tag, "x" being a string that is not valid UTF-8.
func TestCursorFormatIsStable(t *testing.T) {
	const issued = "eyJmIjoiZWExMzc4NjdjMWI4NjdmMyIsInAiOnRydWUsInYiOltbImkiLCItNyJdLFsidSIsIjciXSxbImYiLCIxLjUiXSxbInMiLCJhZGEiXSxbImIiLCJ0cnVlIl0sWyJ0IiwiMjAyNi0xMi0yMFQxMjowMDowMC4xMjM0NTY3ODlaIl0sWyJ4IiwiWWY5aSJdXX1k7DTyR8q3ms8ro3nLFeZ5"
	want := []any{int64(-7), uint64(7), 1.5, "ada", true, time.Date(2026, 12, 20, 12, 0, 0, 123456789, time.UTC), "a\xffb"}
	fp := cursorFingerprint("posts", []SortKey{{Column: "a"}})
	got, err := testCursors.decode(issued, fp, len(want))
	if err != nil {
		t.Fatal(err)
	}
	if !got.prev || len(got.values) != len(want) {
		t.Fatalf("decoded as %+v", got)
	}
	for i := range want {
		if w, ok := want[i].(time.Time); ok {
			if g, _ := got.values[i].(time.Time); !g.Equal(w) {
				t.Errorf("value %d = %v, want %v", i, got.values[i], w)
			}
		} else if got.values[i] != want[i] {
			t.Errorf("value %d = %#v, want %#v", i, got.values[i], want[i])
		}
	}
	if again := testCursors.encode(got); again != issued {
		t.Errorf("encoding it again gives\n%s\nwant\n%s", again, issued)
	}
}
