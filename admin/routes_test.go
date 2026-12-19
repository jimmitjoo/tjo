package admin

import (
	"database/sql"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// A record keyed like what acts on a whole list ("bulk", "export") is a
// record like any other: its screen opens, and its form saves it.
func TestARecordKeyedLikeAListRouteIsSaved(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE keyed (k VARCHAR(64) PRIMARY KEY, n INT)`)
	mustExec(t, db, `INSERT INTO keyed (k, n) VALUES ('export', 1), ('bulk', 2)`)
	p := New(Config{DB: db, Driver: "sqlite", Authorizer: AllowAll})
	p.Register(Resource{Model: Keyed{}, Table: "keyed", PrimaryKey: "k"})
	h := p.Handler("/admin")
	formAction := regexp.MustCompile(`<form method="POST" action="([^"]+)" >`)
	for _, k := range []string{"export", "bulk"} {
		form := get(t, h, "/r/keyed/"+k)
		m := formAction.FindStringSubmatch(form.Body.String())
		if form.Code != http.StatusOK || m == nil {
			t.Fatalf("record %q: GET %d, no form", k, form.Code)
		}
		target := strings.TrimPrefix(m[1], "/admin")
		out := post(t, h, target, url.Values{"n": {"99"}})
		var n int
		if err := db.QueryRow(`SELECT n FROM keyed WHERE k = ?`, k).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 99 || out.Header().Get("Content-Type") == "text/csv; charset=utf-8" {
			t.Errorf("record %q is not saved from its form (POST %s = %d %s)", k, target, out.Code, out.Header().Get("Content-Type"))
		}
	}
}

type Keyed struct {
	K string `db:"k"`
	N int    `db:"n"`
}

type Flagged struct {
	K    string `db:"k"`
	Name string `db:"name"`
	On   bool   `db:"on_sale"`
}

// A page still open from before the bulk form moved posts to the old
// /r/<resource>/bulk, which is now the record keyed "bulk": a form with
// the bulk form's ids or action and none of the record's own fields is
// refused with 400, not saved as that record with every field blank.
func TestAStaleBulkFormDoesNotBlankTheRecordKeyedBulk(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE flagged (k TEXT PRIMARY KEY, name TEXT, on_sale INTEGER)`)
	mustExec(t, db, `INSERT INTO flagged VALUES ('bulk', 'the bulk record', 1), ('a', 'a', 1)`)
	p := New(Config{DB: db, Driver: "sqlite", Authorizer: AllowAll})
	p.Register(Resource{Model: Flagged{}, Table: "flagged", PrimaryKey: "k"})
	h := p.Handler("/admin")
	for _, form := range []url.Values{
		{"action": {"delete"}, "ids": {"a"}},
		{"ids": {"a"}},
		{"action": {"publish"}},
	} {
		out := post(t, h, "/r/flagged/bulk", form)
		var name string
		var on, n int
		db.QueryRow(`SELECT name, on_sale FROM flagged WHERE k = 'bulk'`).Scan(&name, &on)
		db.QueryRow(`SELECT COUNT(*) FROM flagged`).Scan(&n)
		if out.Code != http.StatusBadRequest || name != "the bulk record" || on != 1 || n != 2 {
			t.Errorf("%v: %d; record bulk name=%q on_sale=%d, %d rows", form, out.Code, name, on, n)
		}
	}
	// The record's own form, which has its fields, still saves it.
	if out := post(t, h, "/r/flagged/bulk", url.Values{"name": {"renamed"}, "on_sale": {"1"}}); out.Code != http.StatusSeeOther {
		t.Errorf("the record's own form = %d", out.Code)
	}
}

type Toggles struct {
	K        string `db:"k"`
	Featured bool   `db:"featured"`
	OnSale   bool   `db:"on_sale"`
}

type Actioned struct {
	K      string `db:"k"`
	Action string `db:"action"`
}

// The stale bulk form is told by its ids or action with none of the
// record's fields, nothing more: a record's own form still saves when every
// box on it is unticked (the browser then sends none of its fields), or
// when the resource has a field of its own named action.
func TestARecordsOwnFormIsNotAStaleBulkForm(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE toggles (k TEXT PRIMARY KEY, featured INTEGER, on_sale INTEGER)`)
	mustExec(t, db, `INSERT INTO toggles VALUES ('bulk', 1, 1)`)
	mustExec(t, db, `CREATE TABLE actioned (k TEXT PRIMARY KEY, action TEXT)`)
	mustExec(t, db, `INSERT INTO actioned VALUES ('bulk', 'ship')`)
	p := New(Config{DB: db, Driver: "sqlite", Authorizer: AllowAll})
	p.Register(Resource{Model: Toggles{}, Table: "toggles", PrimaryKey: "k"})
	p.Register(Resource{Model: Actioned{}, Table: "actioned", PrimaryKey: "k"})
	h := p.Handler("/admin")

	if out := post(t, h, "/r/toggles/bulk", url.Values{}); out.Code != http.StatusSeeOther {
		t.Errorf("every box unticked = %d", out.Code)
	}
	var featured, onSale int
	db.QueryRow(`SELECT featured, on_sale FROM toggles WHERE k = 'bulk'`).Scan(&featured, &onSale)
	if featured != 0 || onSale != 0 {
		t.Errorf("unticking every box saved featured=%d on_sale=%d", featured, onSale)
	}

	if out := post(t, h, "/r/actioned/bulk", url.Values{"action": {"refund"}}); out.Code != http.StatusSeeOther {
		t.Errorf("a field named action = %d", out.Code)
	}
	var action string
	db.QueryRow(`SELECT action FROM actioned WHERE k = 'bulk'`).Scan(&action)
	if action != "refund" {
		t.Errorf("action = %q", action)
	}
}
