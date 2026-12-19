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
