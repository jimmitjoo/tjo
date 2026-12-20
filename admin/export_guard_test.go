package admin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/i18n"
	"golang.org/x/text/language"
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

// An export is of the rows there were when it began: rows a busy table
// gets meanwhile have keys past the largest one then, and are not read, so
// the file is the rows counted and the read cap is not reached. Rows
// written below that key, by more than a page (or a key that never gets
// past the last), are broken off rather than read on.
func TestAnExportIsOfTheRowsThereWereWhenItBegan(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`)
	fxTable(t, db, "sqlite")
	insert := func(ids ...int) {
		tx, _ := db.Begin()
		for _, id := range ids {
			tx.Exec(`INSERT INTO fx_orders (id, email, status) VALUES (?, ?, 'paid')`, id, "c@x.example")
		}
		tx.Commit()
	}
	// 1000 rows, ids 10, 20, ... 10000.
	var ids []int
	for i := 1; i <= 1000; i++ {
		ids = append(ids, 10*i)
	}
	insert(ids...)
	for _, c := range []struct {
		name    string
		more    []int
		aborted bool
		added   int
	}{
		// The first page ends at id 5000; the bound is the largest id.
		{"700 rows appended", span(10001, 700, 1), false, 0},
		{"a page of rows written below the bound", span(5001, exportPageSize, 10), false, exportPageSize},
		{"two pages of rows written below the bound", span(5002, 2*exportPageSize, 5), true, 0},
	} {
		var once sync.Once
		p := fxPanel(db, "sqlite", AuthorizerFunc(func(_ Context, q Query) error {
			if q.Action == ActionView && q.Record != nil {
				once.Do(func() { insert(c.more...) })
			}
			return nil
		}), nil, func(r *Resource) { r.ExportLimit = 100000; r.ExportColumns = []string{"id"} })
		before := 0
		db.QueryRow(`SELECT COUNT(*) FROM fx_orders`).Scan(&before)
		rec, aborted := boundedExport(t, p.Handler("/admin"), "fx_orders")
		if aborted != c.aborted {
			t.Errorf("%s: aborted %v, want %v", c.name, aborted, c.aborted)
			continue
		}
		if !aborted {
			if got := len(readCSV(t, rec.Body.Bytes())) - 1; got != before+c.added {
				t.Errorf("%s: %d rows exported, want %d", c.name, got, before+c.added)
			}
		}
	}
}

// span is n ints from first, step apart.
func span(first, n, step int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = first + i*step
	}
	return out
}

// stallingWriter is a response a browser has stopped reading: a write
// past its first few bytes waits until the write deadline the handler set
// passes, then fails as a real connection's does. deadlineErr is what
// setting the deadline answers.
type stallingWriter struct {
	header      http.Header
	mu          sync.Mutex
	deadline    time.Time
	deadlines   int
	written     int
	deadlineErr error
}

func (w *stallingWriter) Header() http.Header { return w.header }
func (w *stallingWriter) WriteHeader(int)     {}
func (w *stallingWriter) Flush()              {}

func (w *stallingWriter) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deadlines++
	w.deadline = t
	return w.deadlineErr
}

func (w *stallingWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	deadline := w.deadline
	stalled := w.written > 64
	w.written += len(b)
	w.mu.Unlock()
	if !stalled {
		return len(b), nil
	}
	if deadline.IsZero() {
		select {} // no deadline: as long as the connection stays open
	}
	time.Sleep(time.Until(deadline))
	return 0, os.ErrDeadlineExceeded
}

func stalledExport(t *testing.T, h http.Handler, w *stallingWriter) (done chan bool) {
	t.Helper()
	done = make(chan bool, 1)
	go func() {
		aborted := false
		defer func() {
			if v := recover(); v != nil {
				aborted = errors.Is(asError(v), http.ErrAbortHandler)
			}
			done <- aborted
		}()
		r := httptest.NewRequest("POST", "/export/fx_orders", nil)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		h.ServeHTTP(w, r)
	}()
	return done
}

// A download whose reader stops reading (a paused browser download) does
// not hold its export slot for as long as the connection stays open: each
// page has a write deadline, a write past it ends the export, and the slot
// is free for the next one.
func TestAStalledDownloadGivesUpItsSlot(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`)
	fxTable(t, db, "sqlite")
	for i := 1; i <= 3*exportPageSize; i++ {
		mustExec(t, db, `INSERT INTO fx_orders (id, email, status) VALUES (?, ?, 'paid')`, i, "c@x.example")
	}
	p := fxPanel(db, "sqlite", AllowAll, nil)
	p.exportWriteTimeout = 200 * time.Millisecond
	h := p.Handler("/admin")

	a, b := &stallingWriter{header: http.Header{}}, &stallingWriter{header: http.Header{}}
	doneA, doneB := stalledExport(t, h, a), stalledExport(t, h, b)
	for name, done := range map[string]chan bool{"first": doneA, "second": doneB} {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("the %s stalled download still holds its slot", name)
		}
	}
	if a.deadlines == 0 || b.deadlines == 0 {
		t.Errorf("deadlines set: %d and %d", a.deadlines, b.deadlines)
	}
	if rec := postExport(t, h, "fx_orders", "f_id=1"); rec.Code != http.StatusOK {
		t.Errorf("an export after two stalled ones = %d", rec.Code)
	}
}

// slowWriter is a browser that reads, slowly: each flush takes delay, and a
// write past the deadline the handler last set fails, as a connection's
// does.
type slowWriter struct {
	header   http.Header
	delay    time.Duration
	deadline time.Time
	flushes  int
}

func (w *slowWriter) Header() http.Header { return w.header }
func (w *slowWriter) WriteHeader(int)     {}
func (w *slowWriter) Flush()              { w.flushes++; time.Sleep(w.delay) }

func (w *slowWriter) SetWriteDeadline(t time.Time) error {
	w.deadline = t
	return nil
}

func (w *slowWriter) Write(b []byte) (int, error) {
	if !w.deadline.IsZero() && time.Now().After(w.deadline) {
		return 0, os.ErrDeadlineExceeded
	}
	return len(b), nil
}

// The write deadline is for a page, not for the file: an export that takes
// longer than ExportWriteTimeout in all, to a browser that keeps reading,
// is whole.
func TestTheWriteDeadlineIsSetForEveryPage(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`)
	fxTable(t, db, "sqlite")
	const pages = 4
	for i := 1; i <= pages*exportPageSize; i++ {
		mustExec(t, db, `INSERT INTO fx_orders (id, email, status) VALUES (?, ?, 'paid')`, i, "c@x.example")
	}
	p := fxPanel(db, "sqlite", AllowAll, nil, func(r *Resource) { r.ExportColumns = []string{"id"} })
	p.exportWriteTimeout = 400 * time.Millisecond
	w := &slowWriter{header: http.Header{}, delay: 150 * time.Millisecond}
	aborted := false
	func() {
		defer func() {
			if v := recover(); v != nil {
				aborted = errors.Is(asError(v), http.ErrAbortHandler)
			}
		}()
		r := httptest.NewRequest("POST", "/export/fx_orders", nil)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		p.Handler("/admin").ServeHTTP(w, r)
	}()
	if aborted || w.flushes < pages {
		t.Errorf("an export longer than the deadline in all: aborted %v after %d pages", aborted, w.flushes)
	}
}

// A write deadline the connection refuses to set (other than not
// supporting deadlines at all) is a file that could hang: the export is
// broken off rather than run without one.
func TestAnExportWhoseDeadlineCannotBeSetIsBrokenOff(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`)
	fxFour(t, db, "sqlite")
	w := &stallingWriter{header: http.Header{}, deadlineErr: errors.New("the connection is closed")}
	select {
	case aborted := <-stalledExport(t, fxPanel(db, "sqlite", AllowAll, nil).Handler("/admin"), w):
		if !aborted {
			t.Error("the export ran on without a write deadline")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the export hung")
	}
}

// A SQLite table keyed by time is paged by rowid; a view or a table
// WITHOUT ROWID has none, and its export is a 500 page before the file
// begins, not a download that fails.
func TestATimeKeyWithoutARowidIsA500BeforeTheFile(t *testing.T) {
	db := rfc3339Keys(t, 10)
	mustExec(t, db, `CREATE TABLE time_keyed_norowid (at DATETIME PRIMARY KEY, note TEXT) WITHOUT ROWID`)
	mustExec(t, db, `INSERT INTO time_keyed_norowid SELECT * FROM time_keyed`)
	mustExec(t, db, `CREATE VIEW time_keyed_view AS SELECT at, note FROM time_keyed`)
	for _, table := range []string{"time_keyed_norowid", "time_keyed_view"} {
		p := New(Config{DB: db, Driver: "sqlite", Authorizer: AllowAll})
		p.Register(Resource{Model: TimeKeyed{}, Table: table, PrimaryKey: "at"})
		if err := p.Err(); err != nil {
			t.Fatal(err)
		}
		rec, aborted := boundedExport(t, p.Handler("/admin"), table)
		if aborted || rec.Code != http.StatusInternalServerError || rec.Header().Get("Content-Disposition") != "" {
			t.Errorf("%s: aborted %v, %d %q", table, aborted, rec.Code, rec.Header().Get("Content-Disposition"))
		}
	}
}

// A panic in the middle of an export (an authorizer's, on the second page)
// breaks the connection off from the panel itself, whatever recoverer the
// application has: one that answers with a 500 and returns would end the
// file as if it were whole.
func TestAnExportThatPanicsMidwayIsBrokenOff(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`)
	fxTable(t, db, "sqlite")
	for i := 1; i <= exportPageSize+5; i++ {
		mustExec(t, db, `INSERT INTO fx_orders (id, email, status) VALUES (?, ?, 'paid')`, i, "c@x.example")
	}
	var views atomic.Int32
	h := fxPanel(db, "sqlite", AuthorizerFunc(func(_ Context, q Query) error {
		if q.Action == ActionView && q.Record != nil && views.Add(1) == exportPageSize+1 {
			panic("authorizer bug")
		}
		return nil
	}), nil).Handler("/admin")
	rec, aborted := boundedExport(t, h, "fx_orders")
	if !aborted {
		t.Errorf("the export ended as if complete: %d bytes", rec.Body.Len())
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

// A refusal's reason is a translation, and a translation is text: markup
// in one is shown, not run.
func TestARefusalsReasonIsEscaped(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`)
	fxFour(t, db, "sqlite")
	catalogue := i18n.NewWithFramework(language.English)
	catalogue.SetString(language.Swedish, "admin.export_too_many", `<img src=x onerror=alert(1)> {count} & {limit}`)
	inner := catalogue.Middleware(fxPanel(db, "sqlite", AllowAll, nil, func(r *Resource) { r.ExportLimit = 3 }).Handler("/admin"))
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Accept-Language", "sv")
		inner.ServeHTTP(w, r)
	})
	body := postExport(t, h, "fx_orders", "").Body.String()
	if strings.Contains(body, "<img") || !strings.Contains(body, "&lt;img src=x onerror=alert(1)&gt; 4 &amp; 3") {
		t.Errorf("the reason is not escaped:\n%s", body)
	}
}

type UUIDKeyed struct {
	ID string `db:"id"`
	N  int    `db:"n"`
}

// A key in each database's own uuid type exports over several pages.
// PostgreSQL has no max(uuid), so the bound is not read with MAX there.
func TestAUUIDKeyedResourceExportsOnEveryDatabase(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		typ := map[string]string{"sqlite": "TEXT", "postgres": "UUID DEFAULT gen_random_uuid()", "mysql": "CHAR(36) DEFAULT (UUID())", "mariadb": "UUID DEFAULT UUID()"}[driver]
		db.Exec(`DROP TABLE IF EXISTS uuid_keyed`)
		mustExec(t, db, `CREATE TABLE uuid_keyed (id `+typ+` PRIMARY KEY, n INT)`)
		t.Cleanup(func() { db.Exec(`DROP TABLE IF EXISTS uuid_keyed`) })
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for i := range 2*exportPageSize + 7 {
			if driver == "sqlite" {
				_, err = tx.Exec(`INSERT INTO uuid_keyed (id, n) VALUES (lower(hex(randomblob(16))), ?)`, i)
			} else {
				_, err = tx.Exec(`INSERT INTO uuid_keyed (n) VALUES (`+ph(driver, 1)+`)`, i)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		p := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		p.Register(Resource{Model: UUIDKeyed{}, Table: "uuid_keyed", PrimaryKey: "id"})
		if err := p.Err(); err != nil {
			t.Fatal(err)
		}
		rec, aborted := boundedExport(t, p.Handler("/admin"), "uuid_keyed")
		if aborted || rec.Code != http.StatusOK {
			t.Fatalf("aborted %v, %d: %.200s", aborted, rec.Code, rec.Body.String())
		}
		rows := readCSV(t, rec.Body.Bytes())[1:]
		seen := map[string]bool{}
		for _, row := range rows {
			seen[row[0]] = true
		}
		if len(rows) != 2*exportPageSize+7 || len(seen) != len(rows) {
			t.Errorf("%d rows, %d keys, want %d", len(rows), len(seen), 2*exportPageSize+7)
		}
	})
}

// JSONNote is a row of a view whose note is computed per row.
type JSONNote struct {
	ID   int64  `db:"id"`
	Note string `db:"note"`
}

// The first page is read before the file begins, as the bound is: a first
// page that fails after the bound was read is a 500 page, not a file of a
// header and no rows (#305). A view that computes a column per row fails
// on the page and not on MAX(id): SQLite reads the key without computing
// json_extract on a row whose JSON is malformed.
func TestAFirstPageThatFailsAfterTheBoundIsA500(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE raw_notes (id INTEGER PRIMARY KEY, body TEXT)`)
	mustExec(t, db, `INSERT INTO raw_notes (id, body) VALUES (1, '{"n":"one"}'), (2, 'not json')`)
	mustExec(t, db, `CREATE VIEW json_notes AS SELECT id, json_extract(body, '$.n') AS note FROM raw_notes`)
	var max int64
	if err := db.QueryRow(`SELECT MAX(id) FROM json_notes`).Scan(&max); err != nil || max != 2 {
		t.Fatalf("the bound must succeed: %v, %v", max, err)
	}

	p := New(Config{DB: db, Driver: "sqlite", Authorizer: AllowAll})
	p.Register(Resource{Model: JSONNote{}, Table: "json_notes", PrimaryKey: "id"})
	if err := p.Err(); err != nil {
		t.Fatal(err)
	}
	rec, aborted := boundedExport(t, p.Handler("/admin"), "json_notes")
	if aborted || rec.Code != http.StatusInternalServerError || rec.Header().Get("Content-Disposition") != "" {
		t.Errorf("aborted %v, %d %q, body %q", aborted, rec.Code, rec.Header().Get("Content-Disposition"), rec.Body.String())
	}
}
