package admin

import (
	"database/sql"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/internal/csphtml"
)

// FxOrder is the model the filter and export tests run on: a column of
// every kind a filter is derived for.
type FxOrder struct {
	ID       int       `db:"id,omitempty"`
	Email    string    `db:"email"`
	Status   string    `db:"status" admin:"choices=pending|paid|fulfilled"`
	AuthorID int       `db:"author_id" admin:"belongsTo=authors.id:name"`
	Paid     bool      `db:"paid"`
	Total    int64     `db:"total"`
	Weight   float64   `db:"weight"`
	PlacedAt time.Time `db:"placed_at"`
}

// fxColumns lists every column, so every one is a list field and has a
// derived filter.
var fxColumns = []string{"id", "email", "status", "author_id", "paid", "total", "weight", "placed_at"}

// fxTable makes the fx_orders table on driver's database, dropped again
// when the test ends.
func fxTable(t *testing.T, db *sql.DB, driver string) {
	t.Helper()
	db.Exec(`DROP TABLE IF EXISTS fx_orders`)
	t.Cleanup(func() { db.Exec(`DROP TABLE IF EXISTS fx_orders`) })
	switch driver {
	case "sqlite":
		mustExec(t, db, `CREATE TABLE fx_orders (id INTEGER PRIMARY KEY AUTOINCREMENT, email TEXT, status TEXT,
			author_id INTEGER, paid INTEGER DEFAULT 0, total INTEGER DEFAULT 0, weight REAL DEFAULT 0, placed_at DATETIME)`)
	case "postgres":
		mustExec(t, db, `CREATE TABLE fx_orders (id SERIAL PRIMARY KEY, email TEXT, status TEXT,
			author_id INTEGER, paid BOOLEAN DEFAULT false, total BIGINT DEFAULT 0, weight DOUBLE PRECISION DEFAULT 0, placed_at TIMESTAMPTZ)`)
	default:
		mustExec(t, db, `CREATE TABLE fx_orders (id INT AUTO_INCREMENT PRIMARY KEY, email VARCHAR(191), status VARCHAR(20),
			author_id INT, paid BOOLEAN DEFAULT false, total BIGINT DEFAULT 0, weight DOUBLE DEFAULT 0, placed_at DATETIME NULL)`)
	}
}

// ph is driver's placeholder number n.
func ph(driver string, n int) string {
	if driver == "postgres" {
		return "$" + strconv.Itoa(n)
	}
	return "?"
}

// addAuthor inserts an author and returns its id.
func addAuthor(t *testing.T, db *sql.DB, driver, name string) int {
	t.Helper()
	if driver == "postgres" {
		var id int
		if err := db.QueryRow(`INSERT INTO authors (name) VALUES ($1) RETURNING id`, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	res, err := db.Exec(`INSERT INTO authors (name) VALUES (?)`, name)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

// addFx inserts an order with its id, written by the Go driver as a time.
func addFx(t *testing.T, db *sql.DB, driver string, id int, o FxOrder) {
	t.Helper()
	var placed any
	if !o.PlacedAt.IsZero() {
		placed = o.PlacedAt.UTC()
	}
	args := []any{id, o.Email, o.Status, o.AuthorID, o.Paid, o.Total, o.Weight, placed}
	marks := make([]string, len(args))
	for i := range args {
		marks[i] = ph(driver, i+1)
	}
	mustExec(t, db, `INSERT INTO fx_orders (id, email, status, author_id, paid, total, weight, placed_at) VALUES (`+strings.Join(marks, ", ")+`)`, args...)
}

// fxPanel registers fx_orders, every column listed, with authors.
func fxPanel(db *sql.DB, driver string, authorizer Authorizer, loc *time.Location, tweak ...func(*Resource)) *Panel {
	r := Resource{Model: FxOrder{}, Table: "fx_orders", ListColumns: fxColumns, DefaultSort: "id"}
	for _, f := range tweak {
		f(&r)
	}
	panel := New(Config{DB: db, Driver: driver, Authorizer: authorizer, Location: loc})
	panel.Register(r, Resource{Model: Author{}, Table: "authors"})
	return panel
}

var listedID = regexp.MustCompile(`name="ids" value="([^"]+)"`)

// idsOf is the ids a list page shows, in order.
func idsOf(body string) []string {
	var out []string
	for _, m := range listedID.FindAllStringSubmatch(body, -1) {
		out = append(out, m[1])
	}
	return out
}

func sortedIDs(body string) string {
	ids := idsOf(body)
	sort.Slice(ids, func(i, j int) bool { a, _ := strconv.Atoi(ids[i]); b, _ := strconv.Atoi(ids[j]); return a < b })
	return strings.Join(ids, ",")
}

// fxFour is the four orders most filter tests run on.
func fxFour(t *testing.T, db *sql.DB, driver string) (authorA, authorB int) {
	t.Helper()
	fxTable(t, db, driver)
	authorA = addAuthor(t, db, driver, "Ada")
	authorB = addAuthor(t, db, driver, "Bo")
	addFx(t, db, driver, 1, FxOrder{Email: "ada@x.example", Status: "pending", AuthorID: authorA, Paid: false, Total: 100, Weight: 1.5,
		PlacedAt: time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)})
	addFx(t, db, driver, 2, FxOrder{Email: "bob@x.example", Status: "paid", AuthorID: authorA, Paid: true, Total: 2500, Weight: 2,
		PlacedAt: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)})
	addFx(t, db, driver, 3, FxOrder{Email: "cy@y.example", Status: "fulfilled", AuthorID: authorB, Paid: true, Total: 9900, Weight: 3.25,
		PlacedAt: time.Date(2026, 12, 19, 23, 59, 59, 0, time.UTC)})
	addFx(t, db, driver, 4, FxOrder{Email: "dee@y.example", Status: "paid", AuthorID: authorB, Paid: false, Total: 50, Weight: 0.5,
		PlacedAt: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)})
	return authorA, authorB
}

// Every kind of filter, derived from the columns, on every database:
// contains (any letter case), choices (several at once), a relation key, a
// boolean, and ranges of integers, decimals and dates, where a date's "to"
// is the whole of that day.
func TestEveryFilterKindOnEveryDatabase(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		a, b := fxFour(t, db, driver)
		h := fxPanel(db, driver, AllowAll, nil).Handler("/admin")

		for query, want := range map[string]string{
			"":                                 "1,2,3,4",
			"f_email=Y.EXAMPLE":                "3,4",
			"f_email=bob":                      "2",
			"f_status=paid":                    "2,4",
			"f_status=paid&f_status=fulfilled": "2,3,4",
			"f_author_id=" + strconv.Itoa(a):   "1,2",
			"f_author_id=" + strconv.Itoa(b):   "3,4",
			"f_author_id=" + strconv.Itoa(a) + "&f_author_id=" + strconv.Itoa(b): "1,2,3,4",
			"f_paid=1":                         "2,3",
			"f_paid=0":                         "1,4",
			"f_paid=true":                      "2,3",
			"f_total.from=100&f_total.to=2500": "1,2",
			"f_total.from=2500":                "2,3",
			"f_total.to=99":                    "4",
			"f_total=2500":                     "2",
			"f_weight.from=1.5&f_weight.to=2":  "1,2",
			"f_weight.to=.5":                   "4",
			"f_placed_at.from=2026-12-19&f_placed_at.to=2026-12-19":             "2,3",
			"f_placed_at=2026-12-19":                                            "2,3",
			"f_placed_at.from=2026-12-19":                                       "2,3,4",
			"f_placed_at.to=2026-12-18":                                         "1",
			"f_placed_at.from=2026-12-19T00:00&f_placed_at.to=2026-12-19T23:59": "2,3",
			"f_placed_at.to=" + url.QueryEscape("2026-12-19 23:59:58"):          "1,2",
			"f_status=paid&f_paid=1":                                            "2",
			"f_status=paid&f_email=dee":                                         "4",
		} {
			out := get(t, h, "/r/fx_orders?"+query)
			if out.Code != http.StatusOK {
				t.Errorf("%s: %d", query, out.Code)
				continue
			}
			if got := sortedIDs(out.Body.String()); got != want {
				t.Errorf("?%s = %s, want %s", query, got, want)
			}
			if strings.Contains(out.Body.String(), `class="note filter-ignored"`) {
				t.Errorf("?%s says a filter was ignored", query)
			}
		}
	})
}

// A date's "to" is that whole day in Config.Location: its last second is
// in, the next midnight there is out, and so is the second before its
// first midnight. In UTC+1, 2026-12-19 is 2026-12-18 23:00 to 2026-12-19
// 23:00 UTC.
func TestADatesToIsTheWholeDayInTheConfiguredLocation(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxTable(t, db, driver)
		for id, at := range map[int]time.Time{
			1: time.Date(2026, 12, 18, 22, 59, 59, 0, time.UTC),
			2: time.Date(2026, 12, 18, 23, 0, 0, 0, time.UTC),
			3: time.Date(2026, 12, 19, 22, 59, 59, 0, time.UTC),
			4: time.Date(2026, 12, 19, 23, 0, 0, 0, time.UTC),
		} {
			addFx(t, db, driver, id, FxOrder{Email: "x@example.test", Status: "paid", PlacedAt: at})
		}
		plusOne := time.FixedZone("UTC+1", 3600)
		h := fxPanel(db, driver, AllowAll, plusOne).Handler("/admin")
		for query, want := range map[string]string{
			"f_placed_at.from=2026-12-19&f_placed_at.to=2026-12-19": "2,3",
			"f_placed_at=2026-12-19":                                "2,3",
			"f_placed_at.to=2026-12-18":                             "1",
			"f_placed_at.from=2026-12-20":                           "4",
			// A time of day is in the location too, and its "to" is the
			// whole of that minute.
			"f_placed_at.from=2026-12-19T00:00&f_placed_at.to=2026-12-19T23:59": "2,3",
			// One with its own offset says where it is.
			"f_placed_at.from=" + url.QueryEscape("2026-12-18T23:00:00Z"): "2,3,4",
		} {
			if got := sortedIDs(get(t, h, "/r/fx_orders?"+query).Body.String()); got != want {
				t.Errorf("UTC+1 ?%s = %s, want %s", query, got, want)
			}
		}

		// The same day in UTC is a different set of rows.
		h = fxPanel(db, driver, AllowAll, nil).Handler("/admin")
		if got := sortedIDs(get(t, h, "/r/fx_orders?f_placed_at=2026-12-19").Body.String()); got != "3,4" {
			t.Errorf("UTC ?f_placed_at=2026-12-19 = %s, want 3,4", got)
		}
	})
}

// SQLite keeps a time as text, and the three ways one gets there differ:
// CURRENT_TIMESTAMP writes "2006-01-02 15:04:05", the driver writes a
// time.Time as Go prints it ("2006-01-02 15:04:05.5 +0000 UTC"), and the
// panel's own form writes through the driver. A date range is right for
// each: the last second of the day is in, the next midnight out.
func TestSQLiteDateRangesMatchEveryWayATimeIsStored(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`)
	fxTable(t, db, "sqlite")
	mustExec(t, db, `ALTER TABLE fx_orders ADD COLUMN made_at DATETIME DEFAULT CURRENT_TIMESTAMP`)

	// As CURRENT_TIMESTAMP writes it.
	mustExec(t, db, `INSERT INTO fx_orders (id, email, placed_at) VALUES (1, 'literal-in', '2026-12-19 23:59:59'), (2, 'literal-out', '2026-12-20 00:00:00')`)
	// As the driver writes a time.Time, a fraction of a second included.
	mustExec(t, db, `INSERT INTO fx_orders (id, email, placed_at) VALUES (3, 'driver-in', ?), (4, 'driver-out', ?)`,
		time.Date(2026, 12, 19, 23, 59, 59, 500_000_000, time.UTC), time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC))
	// CURRENT_TIMESTAMP itself, now: today in UTC.
	mustExec(t, db, `INSERT INTO fx_orders (id, email) VALUES (7, 'default')`)

	p := fxPanel(db, "sqlite", AllowAll, nil)
	h := p.Handler("/admin")
	// As the panel's own form writes it.
	for email, at := range map[string]string{"panel-in": "2026-12-19T23:59", "panel-out": "2026-12-20T00:00"} {
		if out := post(t, h, "/r/fx_orders", url.Values{"email": {email}, "placed_at": {at}, "status": {"paid"}}); out.Code != http.StatusSeeOther {
			t.Fatalf("create %s: %d %s", email, out.Code, out.Body.String())
		}
	}
	var stored []string
	rows, err := db.Query(`SELECT email || ' ' || CAST(placed_at AS TEXT) FROM fx_orders WHERE placed_at IS NOT NULL ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		rows.Scan(&s)
		stored = append(stored, s)
	}
	rows.Close()
	t.Logf("stored: %q", stored)

	emails := func(query string) string {
		body := get(t, h, "/r/fx_orders?"+query).Body.String()
		var out []string
		for _, e := range []string{"literal-in", "literal-out", "driver-in", "driver-out", "panel-in", "panel-out"} {
			if strings.Contains(body, ">"+e+"<") {
				out = append(out, e)
			}
		}
		return strings.Join(out, ",")
	}
	if got := emails("f_placed_at.to=2026-12-19"); got != "literal-in,driver-in,panel-in" {
		t.Errorf("to 2026-12-19: %s", got)
	}
	if got := emails("f_placed_at.from=2026-12-20"); got != "literal-out,driver-out,panel-out" {
		t.Errorf("from 2026-12-20: %s", got)
	}
	if got := emails("f_placed_at=2026-12-19"); got != "literal-in,driver-in,panel-in" {
		t.Errorf("on 2026-12-19: %s", got)
	}

	// A column the database filled with CURRENT_TIMESTAMP is today.
	p2 := New(Config{DB: db, Driver: "sqlite", Authorizer: AllowAll})
	type Made struct {
		ID     int       `db:"id"`
		Email  string    `db:"email"`
		MadeAt time.Time `db:"made_at"`
	}
	p2.Register(Resource{Model: Made{}, Table: "fx_orders"})
	today := time.Now().UTC().Format("2006-01-02")
	body := get(t, p2.Handler("/admin"), "/r/fx_orders?f_made_at="+today+"&f_email=default").Body.String()
	if !strings.Contains(body, ">default<") {
		t.Errorf("a CURRENT_TIMESTAMP default is not in today's range %s", today)
	}
}

// %, _, ! and \ in a contains filter match themselves on every database:
// the escape is !, which no database reads as anything else.
func TestAContainsFilterTakesWildcardsAndEscapesAsText(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxTable(t, db, driver)
		for id, email := range map[int]string{1: "100%@x.example", 2: "a_b@x.example", 3: "x!y@x.example", 4: `back\slash@x.example`, 5: "plain@x.example"} {
			addFx(t, db, driver, id, FxOrder{Email: email, Status: "paid"})
		}
		h := fxPanel(db, driver, AllowAll, nil).Handler("/admin")
		for needle, want := range map[string]string{
			"%": "1", "_": "2", "!": "3", `\`: "4", "!%": "", `\%`: "", "0%@": "1", "a_b": "2", "x!y": "3", `k\s`: "4", "@x": "1,2,3,4,5",
		} {
			if got := sortedIDs(get(t, h, "/r/fx_orders?f_email="+url.QueryEscape(needle)).Body.String()); got != want {
				t.Errorf("f_email=%q matched %s, want %s", needle, got, want)
			}
		}
	})
}

// A choice the column does not offer is dropped, and said so; and a filter
// takes MaxFilterValues values, the rest dropped and said so too.
func TestUnknownChoicesAreDroppedAndValuesAreCapped(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		a, _ := fxFour(t, db, driver)
		h := fxPanel(db, driver, AllowAll, nil).Handler("/admin")

		out := get(t, h, "/r/fx_orders?f_status=paid&f_status=bogus").Body.String()
		if got := sortedIDs(out); got != "2,4" {
			t.Errorf("paid and an unknown choice = %s, want 2,4", got)
		}
		if !strings.Contains(out, `class="note filter-ignored"`) || !strings.Contains(out, "Status") {
			t.Error("an unknown choice was dropped without a word")
		}
		if strings.Contains(out, "bogus") {
			t.Error("the dropped value is shown back")
		}

		// 50 keys no author has, then a's: a's is the 51st, and dropped.
		q := url.Values{}
		for i := range MaxFilterValues {
			q.Add("f_author_id", strconv.Itoa(100000+i))
		}
		q.Add("f_author_id", strconv.Itoa(a))
		out = get(t, h, "/r/fx_orders?"+q.Encode()).Body.String()
		if got := sortedIDs(out); got != "" {
			t.Errorf("the 51st value was used: %s", got)
		}
		if !strings.Contains(out, `class="note filter-ignored"`) {
			t.Error("values past the cap were dropped without a word")
		}
		// Within the cap it is used.
		q = url.Values{}
		for i := range MaxFilterValues - 1 {
			q.Add("f_author_id", strconv.Itoa(100000+i))
		}
		q.Add("f_author_id", strconv.Itoa(a))
		if got := sortedIDs(get(t, h, "/r/fx_orders?"+q.Encode()).Body.String()); got != "1,2" {
			t.Errorf("the 50th value = %s, want 1,2", got)
		}
		// One value repeated is one value.
		q = url.Values{}
		for range MaxFilterValues + 10 {
			q.Add("f_status", "paid")
		}
		out = get(t, h, "/r/fx_orders?"+q.Encode()).Body.String()
		if got := sortedIDs(out); got != "2,4" || strings.Contains(out, `class="note filter-ignored"`) {
			t.Errorf("one choice repeated = %s, notice %v", got, strings.Contains(out, `class="note filter-ignored"`))
		}
	})
}

// A value its filter cannot read is dropped, never a 500, and the list
// says a filter was ignored, by its label and not its value. The others
// still apply.
func TestUnreadableFilterValuesAreIgnoredWithANotice(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxFour(t, db, driver)
		h := fxPanel(db, driver, AllowAll, nil).Handler("/admin")
		for query, want := range map[string]string{
			"f_total.from=abc":                        "1,2,3,4",
			"f_total.to=1_0":                          "1,2,3,4",
			"f_total=99999999999999999999":            "1,2,3,4",
			"f_weight.from=NaN":                       "1,2,3,4",
			"f_paid=maybe":                            "1,2,3,4",
			"f_placed_at.to=2026-13-45":               "1,2,3,4",
			"f_placed_at.from=yesterday":              "1,2,3,4",
			"f_placed_at.from=2026-12-19T00:00:00.5Z": "1,2,3,4",
			"f_author_id=abc":                         "1,2,3,4",
			"f_email=%00":                             "1,2,3,4",
			"f_status=paid&f_total.from=abc":          "2,4",
		} {
			out := get(t, h, "/r/fx_orders?"+query)
			if out.Code != http.StatusOK {
				t.Errorf("?%s: %d", query, out.Code)
				continue
			}
			body := out.Body.String()
			if got := sortedIDs(body); got != want {
				t.Errorf("?%s = %s, want %s", query, got, want)
			}
			if !strings.Contains(body, `class="note filter-ignored"`) {
				t.Errorf("?%s: no notice that a filter was ignored", query)
			}
		}
		// An empty value is no filter, not one that was ignored.
		body := get(t, h, "/r/fx_orders?f_total.from=&f_email=&f_paid=&f_status=").Body.String()
		if got := sortedIDs(body); got != "1,2,3,4" || strings.Contains(body, `class="note filter-ignored"`) {
			t.Errorf("empty values: %s, notice %v", got, strings.Contains(body, `class="note filter-ignored"`))
		}
	})
}

// A filter on a column the person may not read is ignored exactly as a
// column that does not exist: the same rows, the same count, no notice, no
// input. So is a relation filter on a resource the person may not list.
func TestAFilterOnARefusedColumnIsNoOracle(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		a, _ := fxFour(t, db, driver)
		refuse := AuthorizerFunc(func(_ Context, q Query) error {
			if q.Resource == "fx_orders" && q.Field == "email" {
				return ErrForbidden
			}
			if q.Resource == "authors" && q.Action == ActionList {
				return ErrForbidden
			}
			return nil
		})
		h := fxPanel(db, driver, refuse, nil).Handler("/admin")
		plain := get(t, h, "/r/fx_orders").Body.String()
		if strings.Contains(plain, `name="f_email"`) || strings.Contains(plain, `name="f_author_id"`) {
			t.Error("the refused filters are offered")
		}
		for _, query := range []string{
			"f_email=ada", "f_email=" + url.QueryEscape("%00"), "f_email=zzz",
			"f_author_id=" + strconv.Itoa(a), "f_author_id=abc",
		} {
			body := get(t, h, "/r/fx_orders?"+query).Body.String()
			if got := sortedIDs(body); got != "1,2,3,4" {
				t.Errorf("?%s narrowed the list to %s", query, got)
			}
			if !strings.Contains(body, ">4 records<") {
				t.Errorf("?%s changed the count", query)
			}
			if strings.Contains(body, `class="note filter-ignored"`) || strings.Contains(body, `class="chip"`) {
				t.Errorf("?%s is acknowledged", query)
			}
		}
		// The readable ones still work next to them.
		if got := sortedIDs(get(t, h, "/r/fx_orders?f_email=ada&f_status=paid").Body.String()); got != "2,4" {
			t.Errorf("a readable filter beside a refused one = %s", got)
		}
	})
}

// Filters combine with the search, the sort and the pages, and every link
// the list draws keeps them: the pager, the column headings, the export
// form, the filter form (the sort, as hidden inputs) and each active
// filter's remove link, which keeps the others.
func TestFiltersCombineWithSearchSortAndPagingAndLinksKeepThem(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxFour(t, db, driver)
		addFx(t, db, driver, 5, FxOrder{Email: "eve@y.example", Status: "paid", Total: 700})
		addFx(t, db, driver, 6, FxOrder{Email: "fay@y.example", Status: "pending", Total: 800})
		h := fxPanel(db, driver, AllowAll, nil).Handler("/admin")

		// Paid on y.example: 4 (50), 5 (700). By total ascending, one a page.
		base := "/r/fx_orders?f_status=paid&q=y.example&sort=total&dir=asc&per_page=1"
		if got := idsOf(get(t, h, base).Body.String()); !slices.Equal(got, []string{"4"}) {
			t.Errorf("page 1 = %v, want [4]", got)
		}
		page2 := get(t, h, base+"&page=2").Body.String()
		if got := idsOf(page2); !slices.Equal(got, []string{"5"}) {
			t.Errorf("page 2 = %v, want [5]", got)
		}
		if !strings.Contains(page2, ">2 records<") {
			t.Error("the count is not of the filtered rows")
		}

		hrefs := regexp.MustCompile(`(?:href|action)="([^"]*/(?:r|export)/fx_orders[^"]*)"`)
		var pager, sorting, export, chips int
		for _, m := range hrefs.FindAllStringSubmatch(page2, -1) {
			link := strings.ReplaceAll(m[1], "&amp;", "&")
			u, err := url.Parse(link)
			if err != nil {
				t.Fatal(err)
			}
			q := u.Query()
			switch {
			case strings.HasSuffix(u.Path, "/export/fx_orders"):
				export++
				if q.Get("f_status") != "paid" || q.Get("q") != "y.example" || q.Get("sort") != "total" || q.Has("page") {
					t.Errorf("the export form posts %s", link)
				}
			case q.Has("page") && q.Get("sort") == "total":
				pager++
				if q.Get("f_status") != "paid" || q.Get("q") != "y.example" || q.Get("per_page") != "1" {
					t.Errorf("a pager link loses the filters: %s", link)
				}
			case q.Has("sort") && q.Get("sort") != "total":
				sorting++
				if q.Get("f_status") != "paid" || q.Get("q") != "y.example" {
					t.Errorf("a sort link loses the filters: %s", link)
				}
			case !q.Has("f_status") && q.Get("q") == "y.example":
				chips++
				if q.Get("sort") != "total" {
					t.Errorf("a remove link loses the sort: %s", link)
				}
			}
		}
		if pager == 0 || sorting == 0 || export != 1 || chips != 1 {
			t.Errorf("links: %d pager, %d sort, %d export, %d remove", pager, sorting, export, chips)
		}
		if !strings.Contains(page2, `<input type="hidden" name="sort" value="total">`) || !strings.Contains(page2, `<input type="hidden" name="dir" value="asc">`) {
			t.Error("the filter form does not keep the sort")
		}

		// The active filters are shown, each with its values, and the clear
		// link drops them all.
		if !strings.Contains(page2, `class="chip"`) || !strings.Contains(page2, "Status: Paid") {
			t.Error("the active filter is not shown")
		}
		if !strings.Contains(page2, `href="/admin/r/fx_orders"`) {
			t.Error("no link clears the filters")
		}

		// A range and a choice of two: the links say them canonically.
		body := get(t, h, "/r/fx_orders?f_total.from=+0100&f_paid=yes&f_status=paid&f_status=fulfilled&f_placed_at=2026-12-19&sort=id").Body.String()
		for _, want := range []string{
			"f_total.from=100", "f_paid=1", "f_status=paid&amp;f_status=fulfilled",
			"f_placed_at.from=2026-12-19&amp;f_placed_at.to=2026-12-19",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("no link carries %s", want)
			}
		}
	})
}

// Filters that cannot work are refused when the resource is registered.
func TestFiltersThatCannotWorkAreRefusedAtRegistration(t *testing.T) {
	for name, filters := range map[string][]Filter{
		"no such column":       {{Field: "nope"}},
		"duplicate":            {{Field: "email"}, {Field: "email"}},
		"contains on a number": {{Field: "total", Kind: FilterContains}},
		"range on text":        {{Field: "email", Kind: FilterRange}},
		"bool on text":         {{Field: "email", Kind: FilterBool}},
		"relation without one": {{Field: "total", Kind: FilterRelation}},
		"choice without any":   {{Field: "email", Kind: FilterChoice}},
		"unknown kind":         {{Field: "email", Kind: "fuzzy"}},
		"a hidden column":      {{Field: "secret"}},
		"contains on the key":  {{Field: "id", Kind: FilterContains}},
	} {
		p := New(Config{Authorizer: AllowAll})
		type withSecret struct {
			FxOrder
			Secret string `db:"secret"`
		}
		p.Register(Resource{Model: withSecret{}, Table: "fx_orders", Filters: filters})
		if p.Err() == nil {
			t.Errorf("%s: registered", name)
		}
	}
	// And these work.
	p := New(Config{Authorizer: AllowAll})
	p.Register(Resource{Model: FxOrder{}, Table: "fx_orders", Filters: []Filter{
		{Field: "email"}, {Field: "status", Kind: FilterChoice}, {Field: "total"}, {Field: "id", Kind: FilterRange},
		{Field: "author_id"}, {Field: "paid", Label: "Paid?"},
	}})
	if err := p.Err(); err != nil {
		t.Errorf("good filters refused: %v", err)
	}
	// A choice filter may bring its own choices, for a column without any.
	p = New(Config{Authorizer: AllowAll})
	p.Register(Resource{Model: FxOrder{}, Table: "fx_orders", Filters: []Filter{
		{Field: "email", Kind: FilterChoice, Choices: []Choice{{Value: "a@x.example", Label: "A"}}},
	}})
	if err := p.Err(); err != nil {
		t.Errorf("a choice filter with its own choices refused: %v", err)
	}
}

// The filter form of every kind, the filters applied, the notice and the
// export form, as rendered: nothing the production CSP blocks.
func TestTheFilteredListPassesTheProductionCSP(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`)
	a, _ := fxFour(t, db, "sqlite")
	h := fxPanel(db, "sqlite", AllowAll, nil).Handler("/admin")
	body := get(t, h, "/r/fx_orders?f_email=a&f_status=paid&f_author_id="+strconv.Itoa(a)+"&f_paid=1&f_total.from=1&f_weight.to=9&f_placed_at.from=2026-12-01&f_total.to=abc").Body.String()
	for _, want := range []string{
		`name="f_email"`, `type="checkbox" name="f_status" value="paid" checked`, `<option value="` + strconv.Itoa(a) + `" selected>Ada</option>`,
		`<option value="1" selected>`, `type="number" step="1" name="f_total.from" value="1"`, `type="number" step="any" name="f_weight.to" value="9"`,
		`type="date" name="f_placed_at.from" value="2026-12-01"`, `class="note filter-ignored"`, `Author ID: Ada`, `Paid: Yes`, "Total: from 1", "Placed At: from 2026-12-01",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the list does not render %s", want)
		}
	}
	for _, v := range csphtml.Check(body) {
		t.Errorf("the filtered list violates the production CSP: %s", v)
	}
}

// An integer that fits 64 bits and not the column (3000000000 for an INT on
// PostgreSQL) is the database's error, which the list answers with a plain
// 500: the database's words are for the log, not the page.
func TestAFilterTheDatabaseRefusesShowsNoDatabaseWords(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		h := testPanel(db, driver, AllowAll).Handler("/admin")
		out := get(t, h, "/r/articles?f_views.from=3000000000")
		body := strings.ToLower(out.Body.String())
		if out.Code != http.StatusOK && out.Code != http.StatusInternalServerError {
			t.Errorf("%d", out.Code)
		}
		for _, words := range []string{"range", "sqlstate", "int4", "encode"} {
			if strings.Contains(body, words) {
				t.Errorf("the page has the database's words (%q): %s", words, body)
			}
		}
		t.Logf("%s: %d", driver, out.Code)
	})
}

// The ends of the calendar: a "to" of 9999-12-31 is the whole of that day,
// and its next midnight is year 10000, which SQLite compares as text that
// sorts before every real time and MySQL refuses. A bound past the
// calendar is no bound. A "from" of 0001-01-01 east of UTC is year 0 in
// UTC, which is no bound either. Year 0, five-digit years and days and
// times that do not exist are dropped with the notice.
func TestTheEndsOfTheCalendarAreEveryRow(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxFour(t, db, driver)
		for _, loc := range []*time.Location{time.UTC, time.FixedZone("UTC+1", 3600), time.FixedZone("UTC-5", -5*3600)} {
			h := fxPanel(db, driver, AllowAll, loc).Handler("/admin")
			for _, q := range []string{
				"f_placed_at.to=9999-12-31",
				"f_placed_at.to=9999-12-31T23:59",
				"f_placed_at.to=9999-12-31T23:59:59",
				"f_placed_at.from=0001-01-01",
				"f_placed_at.from=0001-01-01T00:00",
				"f_placed_at.from=0001-01-01&f_placed_at.to=9999-12-31",
				"f_placed_at=9999-12-31",
			} {
				out := get(t, h, "/r/fx_orders?"+q)
				want := "1,2,3,4"
				if q == "f_placed_at=9999-12-31" {
					want = ""
				}
				body := out.Body.String()
				if got := sortedIDs(body); out.Code != http.StatusOK || got != want || strings.Contains(body, "filter-ignored") {
					t.Errorf("%s ?%s: %d rows %q, want %q", loc, q, out.Code, got, want)
				}
				if !strings.Contains(body, `class="chip"`) {
					t.Errorf("%s ?%s: the filter is not shown as applied", loc, q)
				}
				rows := 4
				if want == "" {
					rows = 0
				}
				if ex := postExport(t, h, "fx_orders", q); ex.Code != http.StatusOK || len(readCSV(t, ex.Body.Bytes()))-1 != rows {
					t.Errorf("%s export ?%s: %d, want %d rows", loc, q, ex.Code, rows)
				}
			}
			for _, q := range []string{
				"f_placed_at.to=0000-01-01", "f_placed_at.from=0000-12-31", "f_placed_at.to=0000-06-01T12:00",
				"f_placed_at.to=99999-01-01", "f_placed_at.to=2026-02-30", "f_placed_at.to=2026-13-01",
				"f_placed_at.to=2026-12-19T24:00", "f_placed_at.to=2026-12-19T23:59:60",
			} {
				body := get(t, h, "/r/fx_orders?"+q).Body.String()
				if sortedIDs(body) != "1,2,3,4" || !strings.Contains(body, "filter-ignored") {
					t.Errorf("%s ?%s: rows %s, notice %v", loc, q, sortedIDs(body), strings.Contains(body, "filter-ignored"))
				}
			}
		}
	})
}

// A contains filter or a search longer than MaxTextFilterLength is ignored
// with the notice, not sent: SQLite refuses a LIKE pattern past 50 000
// bytes with a 500, and no screen needs one. One at the limit is applied.
func TestOverlongTextFiltersAndSearchesAreIgnored(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxFour(t, db, driver)
		h := fxPanel(db, driver, AllowAll, nil).Handler("/admin")
		atLimit := strings.Repeat("å", MaxTextFilterLength)
		for q, want := range map[string]string{
			"f_email=" + url.QueryEscape(strings.Repeat("a", 100000)):                "1,2,3,4",
			"f_email=" + url.QueryEscape(strings.Repeat("å", MaxTextFilterLength+1)): "1,2,3,4",
			"q=" + url.QueryEscape(strings.Repeat("%", 100000)):                      "1,2,3,4",
			"q=" + url.QueryEscape(strings.Repeat("y", MaxTextFilterLength+1)):       "1,2,3,4",
			"f_email=" + url.QueryEscape(atLimit):                                    "",
			"q=" + url.QueryEscape(atLimit):                                          "",
		} {
			out := get(t, h, "/r/fx_orders?"+q)
			body := out.Body.String()
			ignored := want != ""
			if out.Code != http.StatusOK || sortedIDs(body) != want || strings.Contains(body, "filter-ignored") != ignored {
				t.Errorf("?%.40s...: %d, rows %q, notice %v", q, out.Code, sortedIDs(body), strings.Contains(body, "filter-ignored"))
			}
			if ignored && strings.Contains(body, strings.Repeat("a", 300)) {
				t.Errorf("?%.40s...: the ignored value is drawn back", q)
			}
			if ignored && strings.HasPrefix(q, "q=") && !strings.Contains(body, "was ignored: Search.") {
				t.Errorf("?%.40s...: the notice does not name the search", q)
			}
			if ex := postExport(t, h, "fx_orders", q); ex.Code != http.StatusOK {
				t.Errorf("export ?%.40s...: %d", q, ex.Code)
			}
		}
	})
}

// Each range input's type is its own value's: a date "from" beside a
// date and time "to" stays a date input, which a browser shows, rather
// than a datetime-local it cannot put a date in and sends empty.
func TestEachRangeInputHasItsOwnValuesType(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`)
	fxFour(t, db, "sqlite")
	h := fxPanel(db, "sqlite", AllowAll, nil).Handler("/admin")
	body := get(t, h, "/r/fx_orders?f_placed_at.from=2026-12-05&f_placed_at.to=2026-12-15T12:00:30").Body.String()
	for _, want := range []string{
		`<input id="f_placed_at.from" type="date" name="f_placed_at.from" value="2026-12-05">`,
		`<input id="f_placed_at.to" type="datetime-local" step="1" name="f_placed_at.to" value="2026-12-15T12:00:30">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the form has no %s", want)
		}
	}
	body = get(t, h, "/r/fx_orders?f_placed_at.to=2026-12-15T12:00").Body.String()
	for _, want := range []string{
		`<input id="f_placed_at.from" type="date" name="f_placed_at.from" value="">`,
		`<input id="f_placed_at.to" type="datetime-local" name="f_placed_at.to" value="2026-12-15T12:00">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the form has no %s", want)
		}
	}
}

// Row-level View hides a row's content, and is not a boundary for counts:
// documented in docs/admin.md (Field permissions), and pinned here so it
// does not change unnoticed. A row this person may not View is in the
// list's count and in the count an export is refused with, and a range
// filter on a column they may read narrows that count, so its value can
// be read off the count. A policy that needs more refuses ActionList, or
// keeps such rows out of the resource's table.
func TestRowsRefusedByViewAreCountedAsDocumented(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		fxFour(t, db, driver)
		refuse := AuthorizerFunc(func(_ Context, q Query) error {
			if q.Resource == "fx_orders" && q.Action == ActionView && q.Field == "" && q.Record != nil && display(q.Record["id"]) == "3" {
				return ErrForbidden
			}
			return nil
		})
		h := fxPanel(db, driver, refuse, nil, func(r *Resource) { r.ExportLimit = 3 }).Handler("/admin")
		body := get(t, h, "/r/fx_orders").Body.String()
		if sortedIDs(body) != "1,2,4" || !strings.Contains(body, ">4 records<") {
			t.Errorf("the list shows %s and counts %q; documented: 1,2,4 and 4 records", sortedIDs(body), listedCount(body))
		}
		narrow := get(t, h, "/r/fx_orders?f_total.from=9900&f_total.to=9900").Body.String()
		if sortedIDs(narrow) != "" || !strings.Contains(narrow, ">1 record<") {
			t.Errorf("a range on the refused row's total counts %q; documented: 1 record", listedCount(narrow))
		}
		ex := postExport(t, h, "fx_orders", "")
		if ex.Code != http.StatusUnprocessableEntity || !strings.Contains(ex.Body.String(), "4 records match") {
			t.Errorf("the export of 3 viewable rows of 4 = %d; documented: refused with the count of 4", ex.Code)
		}
	})
}

var countText = regexp.MustCompile(`>(\d+) records?<`)

func listedCount(body string) string {
	if m := countText.FindStringSubmatch(body); m != nil {
		return m[1]
	}
	return "?"
}
