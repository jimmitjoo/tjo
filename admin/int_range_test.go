package admin

import (
	"database/sql"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// A whole number past an INT column's range is compared with it, on every
// database: PostgreSQL bound 3000000000 as the column's type, int4, and
// answered a 500 (#305). Past the range no row is equal or above, and every
// row is below, which is what the list shows; nothing is ignored.
func TestAWholeNumberPastTheColumnsRangeIsCompared(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		h := testPanel(db, driver, AllowAll).Handler("/admin")
		for q, want := range map[string]int{
			"f_views=3000000000":       0,
			"f_views.from=3000000000":  0,
			"f_views.to=3000000000":    3,
			"f_views.from=-3000000000": 3,
			"f_views.to=-3000000000":   0,
		} {
			out := get(t, h, "/r/articles?"+q)
			if out.Code != http.StatusOK {
				t.Errorf("%s: %d", q, out.Code)
				continue
			}
			if n := rowsOf(out.Body.String()); n != want {
				t.Errorf("%s: %d rows, want %d", q, n, want)
			}
			if strings.Contains(out.Body.String(), `class="note filter-ignored"`) {
				t.Errorf("%s says a filter was ignored", q)
			}
		}
	})
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		a, _ := fxFour(t, db, driver)
		h := fxPanel(db, driver, AllowAll, nil).Handler("/admin")
		both := "f_author_id=" + strconv.Itoa(a) + "&f_author_id=3000000000"
		for q, want := range map[string]string{
			"f_author_id=3000000000": "",
			both:                     "1,2",
		} {
			out := get(t, h, "/r/fx_orders?"+q)
			if out.Code != http.StatusOK {
				t.Errorf("%s: %d", q, out.Code)
				continue
			}
			if got := sortedIDs(out.Body.String()); got != want {
				t.Errorf("%s = %q, want %q", q, got, want)
			}
		}
	})
}
