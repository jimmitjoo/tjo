package search_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jimmitjoo/tjo/events"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/search"
	_ "modernc.org/sqlite"
)

const ownSchema = "tjo_search_test"

type driverFixture struct {
	driver search.Driver
	index  string
}

func ownPostgres(t *testing.T, dsn string) string {
	t.Helper()
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec("CREATE SCHEMA IF NOT EXISTS " + ownSchema); err != nil {
		t.Fatal(err)
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + "search_path=" + ownSchema
}

func ownMySQL(t *testing.T, dsn string) string {
	t.Helper()
	cfg, err := mysqldriver.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec("CREATE DATABASE IF NOT EXISTS " + ownSchema); err != nil {
		t.Fatal(err)
	}
	cfg.DBName = ownSchema
	return cfg.FormatDSN()
}

func openSQLFixture(t *testing.T, db *sql.DB, dialect jobs.Dialect) driverFixture {
	t.Helper()
	ctx := context.Background()
	_, _ = db.Exec("DROP TABLE IF EXISTS tjo_search_facets")
	_, _ = db.Exec("DROP TABLE IF EXISTS tjo_search_fts")
	_, _ = db.Exec("DROP TABLE IF EXISTS tjo_search_documents")
	t.Cleanup(func() {
		_, _ = db.Exec("DROP TABLE IF EXISTS tjo_search_facets")
		_, _ = db.Exec("DROP TABLE IF EXISTS tjo_search_fts")
		_, _ = db.Exec("DROP TABLE IF EXISTS tjo_search_documents")
	})

	drv, err := search.NewSQL(db, dialect)
	if err != nil {
		t.Fatal(err)
	}
	if err := drv.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	// Second Migrate must be idempotent.
	if err := drv.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate failed: %v", err)
	}
	return driverFixture{driver: drv, index: "articles"}
}

func eachDriver(t *testing.T, fn func(t *testing.T, fx driverFixture)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		defer db.Close()
		fn(t, openSQLFixture(t, db, jobs.DialectSQLite))
	})

	if dsn := os.Getenv("TJO_TEST_POSTGRES_DSN"); dsn != "" {
		t.Run("postgres", func(t *testing.T) {
			db, err := sql.Open("pgx", ownPostgres(t, dsn))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			fn(t, openSQLFixture(t, db, jobs.DialectPostgres))
		})
	}

	if dsn := os.Getenv("TJO_TEST_MYSQL_DSN"); dsn != "" {
		t.Run("mysql", func(t *testing.T) {
			db, err := sql.Open("mysql", ownMySQL(t, dsn))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			fn(t, openSQLFixture(t, db, jobs.DialectMySQL))
		})
	}

	if dsn := os.Getenv("TJO_TEST_MARIADB_DSN"); dsn != "" {
		t.Run("mariadb", func(t *testing.T) {
			db, err := sql.Open("mysql", ownMySQL(t, dsn))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			fn(t, openSQLFixture(t, db, jobs.DialectMySQL))
		})
	}

	if meiliURL := os.Getenv("TJO_TEST_MEILISEARCH_URL"); meiliURL != "" {
		t.Run("meilisearch", func(t *testing.T) {
			drv, err := search.NewMeilisearch(meiliURL, os.Getenv("TJO_TEST_MEILISEARCH_KEY"))
			if err != nil {
				t.Fatal(err)
			}
			index := fmt.Sprintf("tjo_test_%d", time.Now().UnixNano())
			t.Cleanup(func() {
				_ = drv.DeleteIndex(context.Background(), index)
			})
			fn(t, driverFixture{driver: drv, index: index})
		})
	}
}

// The same search contract test runs against SQLite FTS5, PostgreSQL tsvector,
// MySQL FULLTEXT, MariaDB FULLTEXT, and Meilisearch.
func TestDriverContract(t *testing.T) {
	eachDriver(t, func(t *testing.T, fx driverFixture) {
		ctx := context.Background()
		drv := fx.driver
		idx := fx.index

		// Searching an empty or non-existent index returns 0 hits, not an error.
		emptyRes, err := drv.Search(ctx, idx, search.Query{Text: "webhooks"})
		if err != nil {
			t.Fatalf("empty Search error = %v", err)
		}
		if emptyRes.Total != 0 || len(emptyRes.Hits) != 0 {
			t.Fatalf("empty Search = %+v, want 0 hits", emptyRes)
		}

		// Index a small catalog of articles.
		err = drv.Index(ctx, idx,
			search.Document{
				ID:    "doc-1",
				Title: "Postgres Fulltext Indexing",
				Body:  "Practical guide to the tsvector indexes and fast search queries.",
				Attributes: map[string]string{
					"category": "database",
					"status":   "published",
				},
			},
			search.Document{
				ID:    "doc-2",
				Title: "Webhook Delivery Patterns",
				Body:  "Retrying signed HTTP webhooks reliably with postgres queues.",
				Attributes: map[string]string{
					"category": "networking",
					"status":   "published",
				},
			},
			search.Document{
				ID:    "doc-3",
				Title: "Draft Notes on Postgres Backups",
				Body:  "Internal draft about postgres snapshots and point-in-time recovery.",
				Attributes: map[string]string{
					"category": "database",
					"status":   "draft",
				},
			},
			search.Document{
				ID:    "doc-4",
				Title: "Frontend Asset Bundling",
				Body:  "Shipping Tailwind CSS templates without naïve runtime build steps.",
				Attributes: map[string]string{
					"category": "frontend",
					"status":   "published",
				},
			},
		)
		if err != nil {
			t.Fatalf("Index failed: %v", err)
		}

		// 1. Full-text search matches across title and body, excluding unrelated docs.
		res, err := drv.Search(ctx, idx, search.Query{
			Text:   "postgres",
			Facets: []string{"category", "status"},
		})
		if err != nil {
			t.Fatalf("Search(postgres) error = %v", err)
		}
		if res.Total != 3 || len(res.Hits) != 3 {
			t.Fatalf("Search(postgres) total=%d hits=%d, want 3", res.Total, len(res.Hits))
		}
		// Facets must reflect the 3 matching documents.
		if got := res.Facets["category"]["database"]; got != 2 {
			t.Errorf("facet category=database = %d, want 2 (facets=%v)", got, res.Facets)
		}
		if got := res.Facets["category"]["networking"]; got != 1 {
			t.Errorf("facet category=networking = %d, want 1", got)
		}
		if got := res.Facets["status"]["published"]; got != 2 {
			t.Errorf("facet status=published = %d, want 2", got)
		}
		if got := res.Facets["status"]["draft"]; got != 1 {
			t.Errorf("facet status=draft = %d, want 1", got)
		}

		// 2. Filters combine AND across keys and OR within a key.
		filtered, err := drv.Search(ctx, idx, search.Query{
			Text: "postgres",
			Filters: map[string][]string{
				"status":   {"published"},
				"category": {"database", "networking"},
			},
			Facets: []string{"category"},
		})
		if err != nil {
			t.Fatalf("filtered Search error = %v", err)
		}
		if filtered.Total != 2 || len(filtered.Hits) != 2 {
			t.Fatalf("filtered Search total=%d hits=%d, want 2", filtered.Total, len(filtered.Hits))
		}
		for _, h := range filtered.Hits {
			if h.Attributes["status"] != "published" {
				t.Errorf("hit %s has status=%q, want published", h.ID, h.Attributes["status"])
			}
		}

		// 3. Multi-word query requires all words; bare "or" is a literal word
		// (not boolean OR on Postgres), stopwords do not break MySQL, and
		// decomposed Unicode accents match composed NFC text.
		multi, err := drv.Search(ctx, idx, search.Query{Text: "webhooks postgres"})
		if err != nil {
			t.Fatalf("multi-word Search error = %v", err)
		}
		if multi.Total != 1 || len(multi.Hits) != 1 || multi.Hits[0].ID != "doc-2" {
			t.Fatalf("multi-word Search = %+v, want only doc-2", multi.Hits)
		}
		orQuery, err := drv.Search(ctx, idx, search.Query{Text: "postgres or frontend"})
		if err != nil {
			t.Fatalf("or-word Search error = %v", err)
		}
		if orQuery.Total != 0 {
			t.Fatalf("Search('postgres or frontend') matched %d docs, want 0 (bare 'or' must not act as OR)", orQuery.Total)
		}
		stopQuery, err := drv.Search(ctx, idx, search.Query{Text: "the postgres"})
		if err != nil {
			t.Fatalf("stopword Search error = %v", err)
		}
		if stopQuery.Total == 0 {
			t.Fatalf("Search('the postgres') returned 0 hits, want matches")
		}
		nfcQuery, err := drv.Search(ctx, idx, search.Query{Text: "nai\u0308ve"})
		if err != nil {
			t.Fatalf("NFC Search error = %v", err)
		}
		if nfcQuery.Total != 1 || len(nfcQuery.Hits) != 1 || nfcQuery.Hits[0].ID != "doc-4" {
			t.Fatalf("Search(decomposed naive) = %+v, want doc-4", nfcQuery.Hits)
		}

		// 4. Empty text with filter returns matching documents and supports pagination.
		page1, err := drv.Search(ctx, idx, search.Query{
			Filters: map[string][]string{"status": {"published"}},
			Limit:   2,
			Offset:  0,
		})
		if err != nil {
			t.Fatalf("page1 error = %v", err)
		}
		if page1.Total != 3 || len(page1.Hits) != 2 {
			t.Fatalf("page1 total=%d len=%d, want total=3 len=2", page1.Total, len(page1.Hits))
		}
		page2, err := drv.Search(ctx, idx, search.Query{
			Filters: map[string][]string{"status": {"published"}},
			Limit:   2,
			Offset:  2,
		})
		if err != nil {
			t.Fatalf("page2 error = %v", err)
		}
		if page2.Total != 3 || len(page2.Hits) != 1 {
			t.Fatalf("page2 total=%d len=%d, want total=3 len=1", page2.Total, len(page2.Hits))
		}

		// 5. Special characters and driver operators in user query never error.
		if _, err := drv.Search(ctx, idx, search.Query{Text: `postgres -draft "unclosed: +foo* ()`}); err != nil {
			t.Fatalf("special-char Search failed: %v", err)
		}
		punct, err := drv.Search(ctx, idx, search.Query{Text: "!!! --- ???"})
		if err != nil {
			t.Fatalf("punctuation-only Search failed: %v", err)
		}
		if punct.Total != 0 || len(punct.Hits) != 0 {
			t.Fatalf("punctuation-only Search = %+v, want 0 hits", punct)
		}

		// 6. Updating a document replaces its text and drops removed attribute values.
		if err := drv.Index(ctx, idx, search.Document{
			ID:    "doc-3",
			Title: "Published Storage Guide",
			Body:  "Durable storage snapshots and recovery.",
			Attributes: map[string]string{
				"category": "storage",
				"status":   "published",
			},
		}); err != nil {
			t.Fatalf("update Index failed: %v", err)
		}
		afterUpdate, err := drv.Search(ctx, idx, search.Query{
			Text:   "postgres",
			Facets: []string{"status"},
		})
		if err != nil {
			t.Fatalf("Search after update error = %v", err)
		}
		if afterUpdate.Total != 2 {
			t.Fatalf("Search(postgres) after update total=%d, want 2", afterUpdate.Total)
		}
		if afterUpdate.Facets["status"]["draft"] != 0 {
			t.Fatalf("stale draft facet remained after update: %v", afterUpdate.Facets)
		}

		// 7. Deleting a document removes it from hits and facets.
		if err := drv.Delete(ctx, idx, "doc-2"); err != nil {
			t.Fatalf("Delete failed: %v", err)
		}
		afterDelete, err := drv.Search(ctx, idx, search.Query{Text: "webhooks"})
		if err != nil {
			t.Fatalf("Search after delete error = %v", err)
		}
		if afterDelete.Total != 0 || len(afterDelete.Hits) != 0 {
			t.Fatalf("deleted doc-2 still matched: %+v", afterDelete.Hits)
		}

		// 8. Validation guards invalid index names, doc IDs, attribute lengths,
		// filter keys, offset caps, and filter value limits consistently across all drivers.
		if err := drv.Index(ctx, "../bad", search.Document{ID: "1"}); !errors.Is(err, search.ErrInvalidIndex) {
			t.Errorf("invalid index = %v, want ErrInvalidIndex", err)
		}
		for _, badID := range []string{"", "post:1", "has space", strings.Repeat("a", 192)} {
			if err := drv.Index(ctx, idx, search.Document{ID: badID}); !errors.Is(err, search.ErrInvalidDocument) {
				t.Errorf("bad doc ID %q = %v, want ErrInvalidDocument", badID, err)
			}
		}
		if err := drv.Index(ctx, idx, search.Document{
			ID:         "ok-id",
			Attributes: map[string]string{"category": strings.Repeat("x", 192)},
		}); !errors.Is(err, search.ErrInvalidDocument) {
			t.Errorf("oversized attribute value = %v, want ErrInvalidDocument", err)
		}
		if _, err := drv.Search(ctx, idx, search.Query{Filters: map[string][]string{"bad key": {"x"}}}); !errors.Is(err, search.ErrInvalidFilterKey) {
			t.Errorf("invalid filter key = %v, want ErrInvalidFilterKey", err)
		}
		if _, err := drv.Search(ctx, idx, search.Query{Offset: 1001}); !errors.Is(err, search.ErrInvalidQuery) {
			t.Errorf("offset 1001 = %v, want ErrInvalidQuery", err)
		}
		tooMany := make([]string, 201)
		for i := range tooMany {
			tooMany[i] = fmt.Sprintf("v%d", i)
		}
		if _, err := drv.Search(ctx, idx, search.Query{Filters: map[string][]string{"category": tooMany}}); !errors.Is(err, search.ErrInvalidQuery) {
			t.Errorf("201 filter values = %v, want ErrInvalidQuery", err)
		}
	})
}

// Exercises Meilisearch HTTP serialization, task UID 0 handling, filterable
// attribute merging across processes, filter escaping, and 404 index handling
// without requiring Docker.
func TestMeilisearchHTTPContract(t *testing.T) {
	var (
		mu             sync.Mutex
		gotAuth        string
		putFilterables []string
		gotSearchReq   map[string]any
		polledTaskZero bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		mu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/indexes/missing/search":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Index missing not found","code":"index_not_found"}`))
			return

		case r.Method == http.MethodPost && r.URL.Path == "/indexes/products/documents":
			w.WriteHeader(http.StatusAccepted)
			// Task UID 0 is the very first task on a fresh Meilisearch server.
			_, _ = w.Write([]byte(`{"taskUid":0}`))
			return

		case r.Method == http.MethodGet && r.URL.Path == "/tasks/0":
			mu.Lock()
			polledTaskZero = true
			mu.Unlock()
			_, _ = w.Write([]byte(`{"uid":0,"status":"succeeded"}`))
			return

		case r.Method == http.MethodGet && r.URL.Path == "/indexes/products/settings/filterable-attributes":
			// Simulate an attribute already registered by another instance.
			_, _ = w.Write([]byte(`["attributes.brand"]`))
			return

		case r.Method == http.MethodPut && r.URL.Path == "/indexes/products/settings/filterable-attributes":
			var attrs []string
			if err := json.NewDecoder(r.Body).Decode(&attrs); err != nil {
				t.Errorf("decode filterables: %v", err)
			}
			mu.Lock()
			putFilterables = attrs
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"taskUid":1}`))
			return

		case r.Method == http.MethodGet && r.URL.Path == "/tasks/1":
			_, _ = w.Write([]byte(`{"uid":1,"status":"succeeded"}`))
			return

		case r.Method == http.MethodPost && r.URL.Path == "/indexes/products/search":
			var req map[string]any
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode search: %v", err)
			}
			// Simulate Meilisearch returning 400 invalid_search_filter for an
			// attribute that was never indexed on any document.
			if rawFilters, ok := req["filter"].([]any); ok && len(rawFilters) > 0 {
				if g0, ok := rawFilters[0].([]any); ok && len(g0) > 0 {
					if s, _ := g0[0].(string); strings.Contains(s, "attributes.unindexed_key") {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte(`{"message":"Attribute attributes.unindexed_key is not filterable","code":"invalid_search_filter"}`))
						return
					}
				}
			}
			mu.Lock()
			gotSearchReq = req
			mu.Unlock()
			_, _ = w.Write([]byte(`{
				"hits":[{"id":"sku-1","title":"Espresso Grinder","body":"Burr grinder","attributes":{"category":"coffee"},"_rankingScore":0.95}],
				"estimatedTotalHits":1,
				"facetDistribution":{"attributes.category":{"coffee":1}}
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	drv, err := search.NewMeilisearch(srv.URL, "secret-key", search.WithMeilisearchHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// Missing index returns empty Result, not error.
	missing, err := drv.Search(ctx, "missing", search.Query{Text: "anything"})
	if err != nil || missing.Total != 0 {
		t.Fatalf("missing index Search = (%+v, %v), want empty", missing, err)
	}

	// Filtering on an attribute that was never indexed returns empty Result, not 500.
	unindexed, err := drv.Search(ctx, "products", search.Query{Filters: map[string][]string{"unindexed_key": {"val"}}})
	if err != nil || unindexed.Total != 0 {
		t.Fatalf("unindexed filter Search = (%+v, %v), want empty", unindexed, err)
	}

	if err := drv.Index(ctx, "products", search.Document{
		ID:         "sku-1",
		Title:      "Espresso Grinder",
		Body:       "Burr grinder",
		Attributes: map[string]string{"category": "coffee"},
	}); err != nil {
		t.Fatalf("Index error = %v", err)
	}

	res, err := drv.Search(ctx, "products", search.Query{
		Text:    "grinder",
		Filters: map[string][]string{"category": {`coffee "dark"`}},
		Facets:  []string{"category"},
	})
	if err != nil {
		t.Fatalf("Search error = %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotAuth != "Bearer secret-key" {
		t.Errorf("Authorization = %q, want Bearer secret-key", gotAuth)
	}
	if !polledTaskZero {
		t.Error("expected Meilisearch driver to wait for taskUid=0")
	}
	if len(putFilterables) != 2 || putFilterables[0] != "attributes.brand" || putFilterables[1] != "attributes.category" {
		t.Errorf("filterable-attributes = %v, want merged [attributes.brand attributes.category]", putFilterables)
	}
	if res.Total != 1 || len(res.Hits) != 1 || res.Hits[0].ID != "sku-1" || res.Facets["category"]["coffee"] != 1 {
		t.Errorf("unexpected search result: %+v", res)
	}
	filters, _ := gotSearchReq["filter"].([]any)
	if len(filters) != 1 {
		t.Fatalf("expected 1 filter group, got %v", gotSearchReq["filter"])
	}
	group, _ := filters[0].([]any)
	wantExpr := `attributes.category = "coffee \"dark\""`
	if len(group) != 1 || group[0] != wantExpr {
		t.Errorf("filter expr = %v, want [%s]", group, wantExpr)
	}
}

// Indexing hooked to model changes through ID-only events reloads current DB
// state asynchronously on the job queue, respects transaction rollbacks via
// events.DispatchTx, removes drafts when unpublished, and never resurrects
// deleted rows on retry.
func TestEventDrivenQueuedIndexing(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	if _, err := db.ExecContext(ctx, `CREATE TABLE articles (id TEXT PRIMARY KEY, title TEXT, body TEXT, published INTEGER)`); err != nil {
		t.Fatal(err)
	}

	q := jobs.NewSQLQueue(db, "default", jobs.DialectSQLite)
	if err := q.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := jobs.DefaultManagerConfig()
	cfg.DefaultWorkers = 1
	cfg.MaxQueueSize = 0
	cfg.NewQueue = func(string) jobs.Queue { return q }
	jm := jobs.NewJobManager(cfg)

	drv, err := search.NewSQL(db, jobs.DialectSQLite)
	if err != nil {
		t.Fatal(err)
	}
	if err := drv.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	type ArticleChanged struct {
		ID string
	}

	bus := events.New(jm)
	search.IndexOnEvent(bus, "search.articles.sync", drv, "articles", func(ctx context.Context, e ArticleChanged) (search.Document, bool, error) {
		var (
			title, body string
			published   int
		)
		err := db.QueryRowContext(ctx, `SELECT title, body, published FROM articles WHERE id = ?`, e.ID).Scan(&title, &body, &published)
		if errors.Is(err, sql.ErrNoRows) || published == 0 {
			// Returning ok=false with ID removes unpublished or deleted records.
			return search.Document{ID: e.ID}, false, nil
		}
		if err != nil {
			return search.Document{}, false, err
		}
		return search.Document{ID: e.ID, Title: title, Body: body}, true, nil
	})

	// 1. Rolled-back transaction must NOT enqueue indexing.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO articles VALUES ('rolled-back', 'Ghost Article', 'Never committed', 1)`); err != nil {
		t.Fatal(err)
	}
	if err := events.DispatchTx(ctx, tx, bus, ArticleChanged{ID: "rolled-back"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	// 2. Committed transaction enqueues indexing for published article.
	tx2, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx2.ExecContext(ctx, `INSERT INTO articles VALUES ('art-1', 'Queued Search Indexing', 'Driven by domain events.', 1)`); err != nil {
		t.Fatal(err)
	}
	if err := events.DispatchTx(ctx, tx2, bus, ArticleChanged{ID: "art-1"}); err != nil {
		t.Fatal(err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}

	if err := jm.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = jm.Shutdown(stopCtx)
	}()

	waitFor(t, "art-1 indexed via queued event", func() bool {
		res, err := drv.Search(ctx, "articles", search.Query{Text: "queued"})
		return err == nil && res.Total == 1 && res.Hits[0].ID == "art-1"
	})

	// 3. Unpublishing art-1 (published -> draft) removes it from search!
	if _, err := db.ExecContext(ctx, `UPDATE articles SET published = 0 WHERE id = 'art-1'`); err != nil {
		t.Fatal(err)
	}
	if err := events.Dispatch(ctx, bus, ArticleChanged{ID: "art-1"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "unpublished art-1 removed from search", func() bool {
		res, err := drv.Search(ctx, "articles", search.Query{Text: "queued"})
		return err == nil && res.Total == 0
	})

	// 4. Re-publish, index, then delete row from DB and dispatch ArticleChanged:
	// a delayed/retried change event after deletion removes instead of resurrecting.
	if _, err := db.ExecContext(ctx, `UPDATE articles SET published = 1 WHERE id = 'art-1'`); err != nil {
		t.Fatal(err)
	}
	if err := events.Dispatch(ctx, bus, ArticleChanged{ID: "art-1"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "republished art-1 indexed", func() bool {
		res, err := drv.Search(ctx, "articles", search.Query{Text: "queued"})
		return err == nil && res.Total == 1
	})
	if _, err := db.ExecContext(ctx, `DELETE FROM articles WHERE id = 'art-1'`); err != nil {
		t.Fatal(err)
	}
	if err := events.Dispatch(ctx, bus, ArticleChanged{ID: "art-1"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "deleted art-1 removed without resurrection", func() bool {
		res, err := drv.Search(ctx, "articles", search.Query{Text: "queued"})
		return err == nil && res.Total == 0
	})

	// 5. Reindex backfills documents in batches.
	if err := search.Reindex(ctx, drv, "articles", []search.Document{
		{ID: "bf-1", Title: "Backfilled Alpha", Body: "First backfilled doc."},
		{ID: "bf-2", Title: "Backfilled Beta", Body: "Second backfilled doc."},
	}); err != nil {
		t.Fatal(err)
	}
	bf, err := drv.Search(ctx, "articles", search.Query{Text: "backfilled"})
	if err != nil || bf.Total != 2 {
		t.Fatalf("Reindex search = (%+v, %v), want 2 hits", bf, err)
	}
}

func TestSQLMigrateWithRowsOnlyRoleOnPostgres(t *testing.T) {
	dsn := os.Getenv("TJO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TJO_TEST_POSTGRES_DSN is not set")
	}
	scopedDSN := ownPostgres(t, dsn)
	admin, err := sql.Open("pgx", scopedDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	ctx := context.Background()
	_, _ = admin.Exec("DROP TABLE IF EXISTS tjo_search_facets")
	_, _ = admin.Exec("DROP TABLE IF EXISTS tjo_search_documents")
	defer admin.Exec("DROP TABLE IF EXISTS tjo_search_facets")
	defer admin.Exec("DROP TABLE IF EXISTS tjo_search_documents")

	adminDrv, err := search.NewSQL(admin, jobs.DialectPostgres)
	if err != nil {
		t.Fatal(err)
	}
	if err := adminDrv.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	_, _ = admin.Exec("DROP ROLE IF EXISTS tjo_search_rows")
	if _, err := admin.Exec("CREATE ROLE tjo_search_rows LOGIN PASSWORD 'rows'"); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec("DROP ROLE IF EXISTS tjo_search_rows")
	defer admin.Exec("REVOKE ALL ON SCHEMA " + ownSchema + " FROM tjo_search_rows")
	defer admin.Exec("REVOKE ALL ON tjo_search_documents, tjo_search_facets FROM tjo_search_rows")
	if _, err := admin.Exec("GRANT USAGE ON SCHEMA " + ownSchema + " TO tjo_search_rows"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("GRANT SELECT, INSERT, UPDATE, DELETE ON tjo_search_documents, tjo_search_facets TO tjo_search_rows"); err != nil {
		t.Fatal(err)
	}

	u, err := url.Parse(scopedDSN)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("tjo_search_rows", "rows")
	rowsDB, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rowsDB.Close()

	rowsDrv, err := search.NewSQL(rowsDB, jobs.DialectPostgres)
	if err != nil {
		t.Fatal(err)
	}
	if err := rowsDrv.Migrate(ctx); err != nil {
		t.Fatalf("Migrate as rows-only role failed: %v", err)
	}
}

func waitFor(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}
