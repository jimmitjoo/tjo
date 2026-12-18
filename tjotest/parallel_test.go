package tjotest_test

import (
	"net/http"
	"testing"
	"testing/fstest"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/tjotest"
)

var itemsSchema = fstest.MapFS{"0001_items.up.sql": {Data: []byte(`CREATE TABLE items (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL);`)}}

// Applications built by tjotest are configured as values, not through the
// process environment, so tests using them can run in parallel. Each has its
// own database: a row written by one is not seen by another.
func TestApplicationsRunInParallel(t *testing.T) {
	for i := 0; i < 8; i++ {
		t.Run("app", func(t *testing.T) {
			t.Parallel()
			app := tjotest.New(t, func(g *tjo.Tjo) { g.Migrations = itemsSchema })
			if _, err := app.Data.DB.Pool.Exec(`INSERT INTO items (name) VALUES ('x')`); err != nil {
				t.Fatal(err)
			}
			var n int
			if err := app.Data.DB.Pool.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&n); err != nil || n != 1 {
				t.Fatalf("count = %d, err = %v: another test's rows are visible", n, err)
			}
			app.Router().Get("/ping", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
			if res := app.Get("/ping"); res.Code != http.StatusNoContent {
				t.Fatalf("status %d", res.Code)
			}
		})
	}
}
