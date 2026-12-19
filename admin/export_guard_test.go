package admin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type TimeKeyed struct {
	At   time.Time `db:"at"`
	Note string    `db:"note"`
}

type TimeKeyedAsText struct {
	At   string `db:"at"`
	Note string `db:"note"`
}

// rfc3339Keys is a SQLite table keyed by a DATETIME stored as RFC 3339
// text, with a T, as an application writing time.Format(time.RFC3339)
// leaves it. The driver reads it back as a time, which it would bind as
// "2026-12-19 10:00:00 +0000 UTC": a space sorts before the T, so every row
// of the day would be past it again.
func rfc3339Keys(t *testing.T, rows int) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE time_keyed (at DATETIME PRIMARY KEY, note TEXT)`)
	start := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range rows {
		if _, err := tx.Exec(`INSERT INTO time_keyed (at, note) VALUES (?, ?)`, start.Add(time.Duration(i)*time.Second).Format(time.RFC3339), fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return db
}

// boundedExport posts an export under a deadline, so a page that never
// advances fails the test instead of filling the machine's memory.
func boundedExport(t *testing.T, h http.Handler, resource string) (rec *httptest.ResponseRecorder, aborted bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := httptest.NewRequest("POST", "/export/"+resource, nil).WithContext(ctx)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	func() {
		defer func() {
			if v := recover(); v != nil {
				if !errors.Is(asError(v), http.ErrAbortHandler) {
					panic(v)
				}
				aborted = true
			}
		}()
		h.ServeHTTP(rec, r)
	}()
	if ctx.Err() != nil {
		t.Fatalf("the export of %s ran until the test's deadline", resource)
	}
	return rec, aborted
}

// A SQLite table keyed by a time stored as text the driver does not write
// exports every row once: its pages are read by rowid, which comes back
// as it is stored.
func TestASQLiteTimeKeyExportsEveryRowOnce(t *testing.T) {
	db := rfc3339Keys(t, 1203)
	var leaked atomic.Bool
	p := New(Config{DB: db, Driver: "sqlite", Authorizer: AuthorizerFunc(func(_ Context, q Query) error {
		if _, ok := q.Record[exportRowID]; ok {
			leaked.Store(true)
		}
		return nil
	})})
	p.Register(Resource{Model: TimeKeyed{}, Table: "time_keyed", PrimaryKey: "at"})
	if err := p.Err(); err != nil {
		t.Fatal(err)
	}
	rec, aborted := boundedExport(t, p.Handler("/admin"), "time_keyed")
	if aborted || rec.Code != http.StatusOK {
		t.Fatalf("export = %d, aborted %v", rec.Code, aborted)
	}
	records := readCSV(t, rec.Body.Bytes())
	seen := map[string]bool{}
	for _, row := range records[1:] {
		if seen[row[1]] {
			t.Fatalf("row %s exported twice", row[1])
		}
		seen[row[1]] = true
		if strings.Contains(row[0], "rowid") || len(row) != 2 {
			t.Fatalf("the rowid is in the file: %v", row)
		}
	}
	if len(seen) != 1203 {
		t.Errorf("%d rows exported of 1203", len(seen))
	}
	if leaked.Load() {
		t.Error("the rowid the export pages by is in the record the authorizer is asked about")
	}
}

// Whatever a driver does to a key, an export whose page does not get past
// the last one, or that reads more rows than it counted (and a page of
// rows written meanwhile), is broken off and logged: never a file that
// repeats a page until the memory runs out. Here the key's model field is
// a string, so the panel cannot know the driver reads it as a time.
func TestAnExportWhosePagesDoNotAdvanceIsBrokenOff(t *testing.T) {
	db := rfc3339Keys(t, 600)
	p := New(Config{DB: db, Driver: "sqlite", Authorizer: AllowAll})
	p.Register(Resource{Model: TimeKeyedAsText{}, Table: "time_keyed", PrimaryKey: "at", ExportLimit: 1000})
	if err := p.Err(); err != nil {
		t.Fatal(err)
	}
	rec, aborted := boundedExport(t, p.Handler("/admin"), "time_keyed")
	if !aborted {
		t.Errorf("the export ended as if complete")
	}
	// Broken off at the page that ends where the last one did, before it
	// is written: no row twice.
	if rows := bytes.Count(rec.Body.Bytes(), []byte("\n")) - 1; rows > exportPageSize {
		t.Errorf("%d rows written for a 600-row table whose second page repeats the first", rows)
	}
}

// Rows written while an export runs are in it while they fit: more than a
// page past what was counted is broken off rather than read on, which is
// what a key that advances and never ends looks like too.
func TestAnExportThatOutgrowsItsCountIsBrokenOff(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`)
	fxTable(t, db, "sqlite")
	insert := func(from, to int) {
		tx, _ := db.Begin()
		for i := from; i <= to; i++ {
			tx.Exec(`INSERT INTO fx_orders (id, email, status) VALUES (?, ?, 'paid')`, i, "c@x.example")
		}
		tx.Commit()
	}
	insert(1, 600)
	next := 601
	for _, c := range []struct {
		name    string
		more    int
		aborted bool
	}{
		{"a page more than counted", exportPageSize, false},
		{"two pages more", 2 * exportPageSize, true},
	} {
		var once sync.Once
		p := fxPanel(db, "sqlite", AuthorizerFunc(func(_ Context, q Query) error {
			if q.Action == ActionView && q.Record != nil {
				once.Do(func() { insert(next, next+c.more-1) })
			}
			return nil
		}), nil, func(r *Resource) { r.ExportLimit = 100000; r.ExportColumns = []string{"id"} })
		rec, aborted := boundedExport(t, p.Handler("/admin"), "fx_orders")
		if aborted != c.aborted {
			t.Errorf("%s: aborted %v, want %v (%d bytes)", c.name, aborted, c.aborted, rec.Body.Len())
		}
		next += c.more
	}
}

// A download whose reader stops reading (a paused browser download) does
// not hold its export slot for as long as the connection stays open: each
// page has a write deadline, and a write past it ends the export.
func TestAStalledDownloadGivesUpItsSlot(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`)
	fxTable(t, db, "sqlite")
	tx, _ := db.Begin()
	long := strings.Repeat("x", 400)
	for i := 1; i <= 20000; i++ {
		tx.Exec(`INSERT INTO fx_orders (id, email, status) VALUES (?, ?, 'paid')`, i, long+"@x.example")
	}
	tx.Commit()
	p := fxPanel(db, "sqlite", AllowAll, nil, func(r *Resource) { r.ExportLimit = 100000 })
	p.exportWriteTimeout = time.Second
	srv := httptest.NewServer(p.Handler("/admin"))
	defer srv.Close()
	stall := func() net.Conn {
		c, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		if tc, ok := c.(*net.TCPConn); ok {
			tc.SetReadBuffer(4096)
		}
		fmt.Fprintf(c, "POST /export/fx_orders HTTP/1.1\r\nHost: x\r\nSec-Fetch-Site: same-origin\r\nContent-Length: 0\r\n\r\n")
		return c
	}
	a, b := stall(), stall()
	defer a.Close()
	defer b.Close()

	deadline := time.Now().Add(15 * time.Second)
	for {
		rec := postExport(t, p.Handler("/admin"), "fx_orders", "f_id=1")
		if rec.Code == http.StatusOK {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("two stalled downloads still hold every export slot (%d)", rec.Code)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// The export without ExportColumns leaves out a column the person may not
// read, as the list does; and exactly ExportLimit rows is a file, one more
// the 422.
func TestTheDefaultExportLeavesOutRefusedColumnsAndTheLimitIsInclusive(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxFour(t, db, driver)
		refuse := AuthorizerFunc(func(_ Context, q Query) error {
			if q.Resource == "fx_orders" && q.Field == "email" {
				return ErrForbidden
			}
			return nil
		})
		out := postExport(t, fxPanel(db, driver, refuse, nil).Handler("/admin"), "fx_orders", "")
		if out.Code != http.StatusOK || strings.Contains(out.Body.String(), "@") || column(readCSV(t, out.Body.Bytes()), "Email") >= 0 {
			t.Errorf("the default export has the refused column: %d\n%s", out.Code, out.Body.String())
		}
		at := postExport(t, fxPanel(db, driver, AllowAll, nil, func(r *Resource) { r.ExportLimit = 4 }).Handler("/admin"), "fx_orders", "")
		if at.Code != http.StatusOK || len(readCSV(t, at.Body.Bytes())) != 5 {
			t.Errorf("exactly ExportLimit rows = %d", at.Code)
		}
		over := postExport(t, fxPanel(db, driver, AllowAll, nil, func(r *Resource) { r.ExportLimit = 3 }).Handler("/admin"), "fx_orders", "")
		if over.Code != http.StatusUnprocessableEntity {
			t.Errorf("ExportLimit+1 rows = %d", over.Code)
		}
	})
}

// A relation's label column is neutralised, heading and cells: a related
// record's name is as much somebody else's text as an email.
func TestExportNeutralisesLabels(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxTable(t, db, driver)
		author := addAuthor(t, db, driver, "=HYPERLINK(\"x\")")
		addFx(t, db, driver, 1, FxOrder{Email: "a@x.example", Status: "paid", AuthorID: author})
		p := fxPanel(db, driver, AllowAll, nil, func(r *Resource) {
			r.ExportColumns = []string{"id", "author_id"}
			r.FieldOverrides = map[string]Field{"author_id": {Label: "=Author"}}
		})
		records := readCSV(t, postExport(t, p.Handler("/admin"), "fx_orders", "").Body.Bytes())
		if len(records) != 2 || len(records[0]) != 3 {
			t.Fatalf("export: %v", records)
		}
		if records[0][2] != "'=Author label" {
			t.Errorf("label heading %q is not neutralised", records[0][2])
		}
		if records[1][2] != "'=HYPERLINK(\"x\")" {
			t.Errorf("label %q is not neutralised", records[1][2])
		}
	})
}

// SQLite keeps text in an INTEGER column as text: a number column's value
// that is not a number is neutralised like any text.
func TestExportNeutralisesTextInANumberColumn(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`)
	fxTable(t, db, "sqlite")
	mustExec(t, db, `INSERT INTO fx_orders (id, email, status, total) VALUES (1, 'a@x.example', 'paid', '=2+3'), (2, 'b@x.example', 'paid', '-7')`)
	p := fxPanel(db, "sqlite", AllowAll, nil, func(r *Resource) { r.ExportColumns = []string{"id", "total"} })
	records := readCSV(t, postExport(t, p.Handler("/admin"), "fx_orders", "").Body.Bytes())
	if records[1][1] != "'=2+3" || records[2][1] != "-7" {
		t.Errorf("totals %q and %q, want '=2+3 and -7", records[1][1], records[2][1])
	}
}

// The audit has the query the export ran, said canonically: not the URL as
// typed, with its repeats, unknown parameters, page and values the filters
// dropped.
func TestTheExportsAuditHasTheCanonicalQuery(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxFour(t, db, driver)
		p := fxPanel(db, driver, AllowAll, nil)
		if err := p.audit.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		raw := "zzz=1&f_status=paid&f_status=paid&f_status=nosuch&page=3&per_page=5&q=+y.example+&f_total.from=abc&secret=hunter2"
		if out := postExport(t, p.Handler("/admin"), "fx_orders", raw); out.Code != http.StatusOK {
			t.Fatalf("%d", out.Code)
		}
		var changes string
		if err := db.QueryRow(`SELECT changes FROM tjo_admin_audit WHERE resource = 'fx_orders'`).Scan(&changes); err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(changes), &got); err != nil {
			t.Fatal(err)
		}
		if got["query"] != "f_status=paid&q=y.example&sort=id" {
			t.Errorf("audited query %q, want f_status=paid&q=y.example&sort=id", got["query"])
		}
	})
}

// An export refused for its size or for the exports already running is a
// page of the panel, in its layout and CSP-clean, with the reason and a
// link back to the list with the same filters: the button posted a form,
// and a bare line of text would leave the person nowhere.
func TestARefusedExportIsAPanelPageWithAWayBack(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`)
	fxFour(t, db, "sqlite")
	p := fxPanel(db, "sqlite", AllowAll, nil, func(r *Resource) { r.ExportLimit = 3 })
	h := p.Handler("/admin")

	tooMany := postExport(t, h, "fx_orders", "q=example&sort=total&dir=desc&page=2")
	busyPanel := fxPanel(db, "sqlite", AllowAll, nil)
	busyPanel.exports <- struct{}{}
	busyPanel.exports <- struct{}{}
	busy := postExport(t, busyPanel.Handler("/admin"), "fx_orders", "f_status=paid")
	for name, c := range map[string]struct {
		out  *httptest.ResponseRecorder
		code int
		says string
		back string
	}{
		"too many": {tooMany, http.StatusUnprocessableEntity, "4 records match", `href="/admin/r/fx_orders?dir=desc&amp;q=example&amp;sort=total"`},
		"busy":     {busy, http.StatusTooManyRequests, "", `href="/admin/r/fx_orders?f_status=paid&amp;sort=id"`},
	} {
		body := c.out.Body.String()
		// The headers as sent, not as the handler left the map.
		sent := c.out.Result().Header
		if c.out.Code != c.code || sent.Get("Content-Type") != "text/html; charset=utf-8" || sent.Get("X-Frame-Options") != "DENY" || sent.Get("Referrer-Policy") != "same-origin" || sent.Get("X-Robots-Tag") == "" {
			t.Errorf("%s: %d %q, sent headers %v", name, c.out.Code, sent.Get("Content-Type"), sent)
		}
		if !strings.Contains(body, `<link rel="stylesheet"`) || !strings.Contains(body, `role="alert"`) || !strings.Contains(body, c.says) || !strings.Contains(body, c.back) {
			t.Errorf("%s: not a panel page with the reason and the way back:\n%s", name, body)
		}
		if c.out.Header().Get("Content-Disposition") != "" {
			t.Errorf("%s: the refusal is a download", name)
		}
	}
	if busy.Header().Get("Retry-After") == "" {
		t.Error("busy: no Retry-After")
	}
}
