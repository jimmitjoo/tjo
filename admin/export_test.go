package admin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/i18n"
	"golang.org/x/text/language"
)

// postExport posts the export form for query, from the panel's own origin.
func postExport(t *testing.T, h http.Handler, resource, query string) *httptest.ResponseRecorder {
	t.Helper()
	target := "/export/" + resource
	if query != "" {
		target += "?" + query
	}
	r := httptest.NewRequest("POST", target, strings.NewReader(""))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// readCSV checks the BOM and returns the records after it.
func readCSV(t *testing.T, body []byte) [][]string {
	t.Helper()
	rest, found := bytes.CutPrefix(body, []byte("\uFEFF"))
	if !found {
		t.Fatalf("the export does not start with a UTF-8 BOM: %q", body[:min(len(body), 20)])
	}
	records, err := csv.NewReader(bytes.NewReader(rest)).ReadAll()
	if err != nil {
		t.Fatalf("the export is not CSV: %v\n%s", err, rest)
	}
	return records
}

// column is the index of the heading named h, or -1.
func column(records [][]string, h string) int {
	for i, c := range records[0] {
		if c == h {
			return i
		}
	}
	return -1
}

// Who may export: a person who may list the resource and export it. List
// alone is 403, and there is no button; nobody signed in is 404; a POST
// from another site is refused before anything is read.
func TestExportNeedsListAndExport(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxFour(t, db, driver)
		noExport := AuthorizerFunc(func(_ Context, q Query) error {
			if q.Action == ActionExport {
				return ErrForbidden
			}
			return nil
		})
		noList := AuthorizerFunc(func(_ Context, q Query) error {
			if q.Action == ActionList && q.Resource == "fx_orders" {
				return ErrForbidden
			}
			return nil
		})

		h := fxPanel(db, driver, noExport, nil).Handler("/admin")
		if out := postExport(t, h, "fx_orders", ""); out.Code != http.StatusForbidden || strings.Contains(out.Body.String(), "ada@") {
			t.Errorf("list without export: %d", out.Code)
		}
		if body := get(t, h, "/r/fx_orders").Body.String(); strings.Contains(body, "/export") {
			t.Error("the export button is shown to someone who may not export")
		}

		h = fxPanel(db, driver, noList, nil).Handler("/admin")
		if out := postExport(t, h, "fx_orders", ""); out.Code != http.StatusForbidden {
			t.Errorf("export without list: %d", out.Code)
		}

		h = fxPanel(db, driver, DenyAll, nil).Handler("/admin")
		if out := postExport(t, h, "fx_orders", ""); out.Code != http.StatusNotFound {
			t.Errorf("anonymous: %d", out.Code)
		}
		h = fxPanel(db, driver, AllowAll, nil).Handler("/admin")
		if out := postExport(t, h, "nosuch", ""); out.Code != http.StatusNotFound {
			t.Errorf("no such resource: %d", out.Code)
		}

		r := httptest.NewRequest("POST", "/export/fx_orders", nil)
		r.Header.Set("Sec-Fetch-Site", "cross-site")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "ada@") {
			t.Errorf("cross-site: %d", rec.Code)
		}
		if out := get(t, h, "/export/fx_orders"); out.Code == http.StatusOK && strings.Contains(out.Body.String(), "ada@") {
			t.Error("GET exports")
		}

		body := get(t, h, "/r/fx_orders?f_status=paid").Body.String()
		if !strings.Contains(body, `action="/admin/export/fx_orders?f_status=paid&amp;sort=id"`) {
			t.Error("the export button is not a form posting the list's query")
		}
	})
}

// The file: a UTF-8 BOM, a translated heading, and the headers that make it
// a download nobody caches or sniffs, named after the resource and the day
// in Config.Location.
func TestExportIsACSVDownload(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxFour(t, db, driver)
		plusTen := time.FixedZone("UTC+10", 10*3600)
		p := fxPanel(db, driver, AllowAll, plusTen)
		p.now = func() time.Time { return time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC) } // the 20th at UTC+10
		out := postExport(t, p.Handler("/admin"), "fx_orders", "")
		if out.Code != http.StatusOK {
			t.Fatalf("%d %s", out.Code, out.Body.String())
		}
		for header, want := range map[string]string{
			"Content-Type":           "text/csv; charset=utf-8",
			"Content-Disposition":    `attachment; filename="fx_orders-20261220.csv"`,
			"Cache-Control":          "no-store",
			"X-Content-Type-Options": "nosniff",
		} {
			if got := out.Header().Get(header); got != want {
				t.Errorf("%s = %q, want %q", header, got, want)
			}
		}
		records := readCSV(t, out.Body.Bytes())
		if got := strings.Join(records[0], ","); got != "ID,Email,Status,Author ID,Author ID label,Paid,Total,Weight,Placed At" {
			t.Errorf("heading = %s", got)
		}
		if len(records) != 5 {
			t.Fatalf("%d records, want a heading and 4", len(records))
		}
		// Raw values: times in UTC, RFC 3339, booleans as true and false,
		// numbers as the database holds them.
		row := records[3] // id 3
		for heading, want := range map[string]string{
			"ID": "3", "Email": "cy@y.example", "Status": "fulfilled", "Author ID label": "Bo",
			"Paid": "true", "Total": "9900", "Weight": "3.25", "Placed At": "2026-12-19T23:59:59Z",
		} {
			if got := row[column(records, heading)]; got != want {
				t.Errorf("%s = %q, want %q", heading, got, want)
			}
		}
		if got := records[1][column(records, "Paid")]; got != "false" {
			t.Errorf("Paid = %q, want false", got)
		}
	})
}

// The heading follows the catalogue, like the list's.
func TestExportHeadingIsTranslated(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`)
	fxTable(t, db, "sqlite")
	addFx(t, db, "sqlite", 1, FxOrder{Email: "a@x.example", Status: "paid"})
	p := fxPanel(db, "sqlite", AllowAll, nil, func(r *Resource) { r.ExportColumns = []string{"id", "email"} })
	h := withSwedishEmail(p.Handler("/admin"))
	records := readCSV(t, postExport(t, h, "fx_orders", "").Body.Bytes())
	if got := strings.Join(records[0], ","); got != "ID,E-post" {
		t.Errorf("heading = %s", got)
	}
}

// Cells and headings that a spreadsheet would run as a formula are
// neutralised with a leading ': = + - @, a tab and a carriage return.
// "=1+1@example.com" is an address mail.ParseAddress accepts, so an order
// can carry it. Numbers are not text, and a negative one is left alone.
func TestExportNeutralisesFormulas(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxTable(t, db, driver)
		emails := []string{"=1+1@example.com", "+cmd@x.example", "-2+3@x.example", "@SUM(A1)@x.example", "\tx@x.example", "\rx@x.example", "plain=@x.example"}
		for i, e := range emails {
			addFx(t, db, driver, i+1, FxOrder{Email: e, Status: "paid", Total: int64(-5 * i)})
		}
		p := fxPanel(db, driver, AllowAll, nil, func(r *Resource) {
			r.ExportColumns = []string{"id", "email", "total"}
			r.FieldOverrides = map[string]Field{"total": {Label: "=Total+1"}}
		})
		records := readCSV(t, postExport(t, p.Handler("/admin"), "fx_orders", "").Body.Bytes())
		if records[0][2] != "'=Total+1" {
			t.Errorf("heading %q is not neutralised", records[0][2])
		}
		for i, e := range emails {
			want := "'" + e
			if e == "plain=@x.example" {
				want = e
			}
			if got := records[i+1][1]; got != want {
				t.Errorf("email %q exported as %q, want %q", e, got, want)
			}
			if got, want := records[i+1][2], strconv.Itoa(-5*i); got != want {
				t.Errorf("total %q, want %q", got, want)
			}
		}
	})
}

// The columns are the ones the person may read, of ExportColumns, and a
// record they may not view is not in the file.
func TestExportLeavesOutRefusedColumnsAndRows(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxFour(t, db, driver)
		refuse := AuthorizerFunc(func(_ Context, q Query) error {
			if q.Resource == "fx_orders" && q.Field == "email" {
				return ErrForbidden
			}
			if q.Resource == "fx_orders" && q.Action == ActionView && q.Field == "" && q.Record != nil && display(q.Record["id"]) == "3" {
				return ErrForbidden
			}
			return nil
		})
		p := fxPanel(db, driver, refuse, nil, func(r *Resource) { r.ExportColumns = []string{"id", "email", "total"} })
		out := postExport(t, p.Handler("/admin"), "fx_orders", "")
		body := out.Body.String()
		records := readCSV(t, out.Body.Bytes())
		if got := strings.Join(records[0], ","); got != "ID,Total" {
			t.Errorf("heading = %s", got)
		}
		if strings.Contains(body, "@") {
			t.Error("a refused column is in the file")
		}
		var ids []string
		for _, r := range records[1:] {
			ids = append(ids, r[0])
		}
		if got := strings.Join(ids, ","); got != "1,2,4" {
			t.Errorf("rows %s, want 1,2,4", got)
		}
		// And a filter on the refused column is ignored here as on the list.
		records = readCSV(t, postExport(t, p.Handler("/admin"), "fx_orders", "f_email=ada").Body.Bytes())
		if len(records) != 4 {
			t.Errorf("f_email on a refused column narrowed the export to %d rows", len(records)-1)
		}
	})
}

// The export reads the list's query: filters and search alike, and a
// column filter's notice is no reason to fail.
func TestExportUsesTheListsFiltersAndSearch(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxFour(t, db, driver)
		h := fxPanel(db, driver, AllowAll, nil).Handler("/admin")
		for query, want := range map[string]string{
			"f_status=paid":                         "2,4",
			"f_status=paid&q=dee":                   "4",
			"f_placed_at=2026-12-19":                "2,3",
			"f_total.from=abc&f_status=paid":        "2,4",
			"sort=total&dir=desc&page=2&per_page=1": "1,2,3,4",
		} {
			out := postExport(t, h, "fx_orders", query)
			if out.Code != http.StatusOK {
				t.Errorf("?%s: %d", query, out.Code)
				continue
			}
			var ids []string
			for _, r := range readCSV(t, out.Body.Bytes())[1:] {
				ids = append(ids, r[0])
			}
			if got := strings.Join(ids, ","); got != want {
				t.Errorf("?%s exported %s, want %s", query, got, want)
			}
		}
	})
}

// More rows than ExportLimit is refused with the count, never a file cut
// short; under it, the same query is the whole file.
func TestExportOverTheLimitIsRefusedWithTheCount(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxFour(t, db, driver)
		p := fxPanel(db, driver, AllowAll, nil, func(r *Resource) { r.ExportLimit = 3 })
		h := p.Handler("/admin")
		out := postExport(t, h, "fx_orders", "")
		if out.Code != http.StatusUnprocessableEntity {
			t.Fatalf("4 rows over a limit of 3: %d", out.Code)
		}
		if body := out.Body.String(); !strings.Contains(body, "4") || !strings.Contains(body, "3") || strings.Contains(body, "@") {
			t.Errorf("the refusal does not give the count and the limit: %q", body)
		}
		if ct := out.Header().Get("Content-Disposition"); ct != "" {
			t.Errorf("a refusal is a download: %q", ct)
		}
		if out := postExport(t, h, "fx_orders", "f_status=paid"); out.Code != http.StatusOK || len(readCSV(t, out.Body.Bytes())) != 3 {
			t.Errorf("2 rows under the limit: %d", out.Code)
		}
	})
}

// ExportLimit past MaxExportLimit, or negative, and ExportColumns naming a
// column that is not one the panel shows, are refused at registration.
func TestExportSettingsThatCannotWorkAreRefused(t *testing.T) {
	type withSecret struct {
		FxOrder
		Secret string `db:"secret"`
	}
	for name, r := range map[string]Resource{
		"limit too high":  {ExportLimit: MaxExportLimit + 1},
		"limit negative":  {ExportLimit: -1},
		"no such column":  {ExportColumns: []string{"id", "nope"}},
		"a hidden column": {ExportColumns: []string{"secret"}},
		"a column twice":  {ExportColumns: []string{"id", "id"}},
	} {
		r.Model, r.Table = withSecret{}, "fx_orders"
		p := New(Config{Authorizer: AllowAll})
		p.Register(r)
		if p.Err() == nil {
			t.Errorf("%s: registered", name)
		}
	}
	p := New(Config{Authorizer: AllowAll})
	p.Register(Resource{Model: FxOrder{}, Table: "fx_orders", ExportLimit: MaxExportLimit, ExportColumns: []string{"email", "id"}})
	if err := p.Err(); err != nil {
		t.Error(err)
	}
}

// The file is read a page at a time by key, so more rows than a page are
// each in it once, in key order, whatever the list was sorted by.
func TestExportPagesByKeyWithoutDuplicatesOrGaps(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxTable(t, db, driver)
		const n = 2*exportPageSize + 3
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		insert := `INSERT INTO fx_orders (id, email, status, total) VALUES (` + ph(driver, 1) + `, ` + ph(driver, 2) + `, 'paid', ` + ph(driver, 3) + `)`
		for i := 1; i <= n; i++ {
			// Totals run against the key, so a sort by total would
			// reverse it.
			if _, err := tx.Exec(insert, i, "c"+strconv.Itoa(i)+"@x.example", n-i); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		h := fxPanel(db, driver, AllowAll, nil).Handler("/admin")
		out := postExport(t, h, "fx_orders", "sort=total&dir=asc")
		if out.Code != http.StatusOK {
			t.Fatalf("%d", out.Code)
		}
		records := readCSV(t, out.Body.Bytes())[1:]
		if len(records) != n {
			t.Fatalf("%d rows, want %d", len(records), n)
		}
		for i, r := range records {
			if r[0] != strconv.Itoa(i+1) {
				t.Fatalf("row %d is id %s: not every id once, in key order", i+1, r[0])
			}
		}
	})
}

// A relation's label is a column of its own after the key, when the
// person may read it, as on the list; otherwise it is not in the file.
func TestExportLabelsRelationsOnlyWhenReadable(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxFour(t, db, driver)
		for name, authorizer := range map[string]Authorizer{
			"no list": AuthorizerFunc(func(_ Context, q Query) error {
				if q.Resource == "authors" && q.Action == ActionList {
					return ErrForbidden
				}
				return nil
			}),
			"no name": AuthorizerFunc(func(_ Context, q Query) error {
				if q.Resource == "authors" && q.Field == "name" {
					return ErrForbidden
				}
				return nil
			}),
		} {
			h := fxPanel(db, driver, authorizer, nil).Handler("/admin")
			out := postExport(t, h, "fx_orders", "")
			records := readCSV(t, out.Body.Bytes())
			if column(records, "Author ID label") >= 0 || strings.Contains(out.Body.String(), "Ada") {
				t.Errorf("%s: the author's name is in the file", name)
			}
			if column(records, "Author ID") < 0 {
				t.Errorf("%s: the key is not", name)
			}
		}
		// One row of authors refused: its label is empty, the rest are named.
		refuseBo := AuthorizerFunc(func(_ Context, q Query) error {
			if q.Resource == "authors" && q.Action == ActionView && q.Record != nil && q.Record["name"] == "Bo" {
				return ErrForbidden
			}
			return nil
		})
		records := readCSV(t, postExport(t, fxPanel(db, driver, refuseBo, nil).Handler("/admin"), "fx_orders", "").Body.Bytes())
		label := column(records, "Author ID label")
		if label < 0 || records[1][label] != "Ada" || records[3][label] != "" {
			t.Errorf("labels with Bo refused: %v", records)
		}
	})
}

// An export is an entry in the audit trail: who, which resource, the query,
// how many rows and which columns. Not an error, not a value.
func TestExportIsAudited(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxFour(t, db, driver)
		p := fxPanel(db, driver, AllowAll, nil, func(r *Resource) { r.ExportColumns = []string{"id", "email"} })
		p.actor = func(Context) string { return "user:7" }
		if err := p.audit.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		if out := postExport(t, p.Handler("/admin"), "fx_orders", "f_status=paid&q=y.example"); out.Code != http.StatusOK {
			t.Fatalf("%d", out.Code)
		}
		entries, err := p.audit.About(context.Background(), "fx_orders", "")
		if err != nil || len(entries) != 1 {
			t.Fatalf("About(fx_orders): %+v, %v", entries, err)
		}
		entry := entries[0]
		if entry.Actor != "user:7" || entry.Action != ActionExport {
			t.Errorf("entry by %q, %q", entry.Actor, entry.Action)
		}
		query, _ := url.ParseQuery(entry.Changes["query"].(string))
		if query.Get("f_status") != "paid" || query.Get("q") != "y.example" {
			t.Errorf("query = %v", entry.Changes["query"])
		}
		if entry.Changes["rows"] != float64(1) {
			t.Errorf("rows = %v, want 1", entry.Changes["rows"])
		}
		if cols, _ := json.Marshal(entry.Changes["columns"]); string(cols) != `["id","email"]` {
			t.Errorf("columns = %s", cols)
		}
		var rawChanges string
		if err := db.QueryRow(`SELECT changes FROM tjo_activity WHERE subject = 'fx_orders'`).Scan(&rawChanges); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(rawChanges, "@") {
			t.Error("the entry carries a value")
		}
	})
}

// Two exports at once per panel; a third is told to try again, and runs
// once one of them is done.
func TestAThirdExportAtOnceIsToldToWait(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`)
	fxFour(t, db, "sqlite")

	var started atomic.Int32
	inside := make(chan struct{}, 2)
	release := make(chan struct{})
	hold := AuthorizerFunc(func(_ Context, q Query) error {
		if q.Action == ActionView && q.Field == "" && q.Record != nil && q.Resource == "fx_orders" && started.Add(1) <= 2 {
			inside <- struct{}{}
			<-release
		}
		return nil
	})
	h := fxPanel(db, "sqlite", hold, nil).Handler("/admin")

	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range 2 {
		wg.Go(func() { codes[i] = postExport(t, h, "fx_orders", "").Code })
	}
	for range 2 {
		select {
		case <-inside:
		case <-time.After(10 * time.Second):
			close(release)
			t.Fatal("two exports did not start")
		}
	}
	third := postExport(t, h, "fx_orders", "")
	close(release)
	wg.Wait()
	if third.Code != http.StatusTooManyRequests || third.Header().Get("Retry-After") == "" {
		t.Errorf("a third export at once: %d, Retry-After %q", third.Code, third.Header().Get("Retry-After"))
	}
	if codes[0] != http.StatusOK || codes[1] != http.StatusOK {
		t.Errorf("the two: %v", codes)
	}
	if out := postExport(t, h, "fx_orders", ""); out.Code != http.StatusOK {
		t.Errorf("after them: %d", out.Code)
	}
}

// cancelOnFlush cancels its request's context the first time the handler
// flushes: a browser that went away after the first page.
type cancelOnFlush struct {
	*httptest.ResponseRecorder
	cancel  context.CancelFunc
	flushes int
}

func (c *cancelOnFlush) Flush() {
	c.flushes++
	c.ResponseRecorder.Flush()
	c.cancel()
}

// A request that goes away stops the export: no further page is read, and
// what was sent is audited.
func TestACancelledExportStops(t *testing.T) {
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
	var views atomic.Int32
	count := AuthorizerFunc(func(_ Context, q Query) error {
		if q.Action == ActionView && q.Field == "" && q.Record != nil {
			views.Add(1)
		}
		return nil
	})
	p := fxPanel(db, "sqlite", count, nil)
	if err := p.audit.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequest("POST", "/export/fx_orders", nil).WithContext(ctx)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	w := &cancelOnFlush{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	p.Handler("/admin").ServeHTTP(w, r)

	if got := views.Load(); got != exportPageSize {
		t.Errorf("%d rows were read after the first page, want %d", got, exportPageSize)
	}
	if rows := len(readCSV(t, w.Body.Bytes())) - 1; rows != exportPageSize {
		t.Errorf("%d rows sent, want %d", rows, exportPageSize)
	}
	entries, err := p.audit.About(context.Background(), "fx_orders", "")
	if err != nil || len(entries) != 1 || entries[0].Action != ActionExport {
		t.Fatalf("the cancelled export is not audited: %+v, %v", entries, err)
	}
	if entries[0].Changes["rows"] != float64(exportPageSize) {
		t.Errorf("audited rows = %v, want %d", entries[0].Changes["rows"], exportPageSize)
	}
}

// A database that fails after the file has begun aborts the response, so
// the browser reports a failed download rather than keeping a file that
// looks whole and is not.
func TestAnExportThatFailsMidwayIsAborted(t *testing.T) {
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
	var once sync.Once
	drop := AuthorizerFunc(func(_ Context, q Query) error {
		if q.Action == ActionView && q.Record != nil {
			once.Do(func() { db.Exec(`DROP TABLE fx_orders`) })
		}
		return nil
	})
	h := fxPanel(db, "sqlite", drop, nil).Handler("/admin")
	defer func() {
		if v := recover(); !errors.Is(asError(v), http.ErrAbortHandler) {
			t.Errorf("recovered %v, want http.ErrAbortHandler", v)
		}
	}()
	postExport(t, h, "fx_orders", "")
	t.Error("an export that failed midway finished as if it had not")
}

func asError(v any) error {
	err, _ := v.(error)
	return err
}

// withSwedishEmail serves h in Swedish, where the email column is E-post.
func withSwedishEmail(h http.Handler) http.Handler {
	catalogue := i18n.NewWithFramework(language.English)
	catalogue.SetString(language.Swedish, "admin.field.email", "E-post")
	inner := catalogue.Middleware(h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Accept-Language", "sv")
		inner.ServeHTTP(w, r)
	})
}
