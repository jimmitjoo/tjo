# Full-Text Search

Package `search` provides a single `search.Driver` interface backed by either
your application's SQL database or a Meilisearch server, plus queued
event-driven indexing through `events` and `jobs`.

It is an opt-in package: applications that do not import `search` do not link
it.

## Drivers

| Driver | Constructor | Full-text engine | Filters & facets |
|---|---|---|---|
| SQL | `search.NewSQL(db, dialect)` | PostgreSQL `tsvector` + GIN, SQLite FTS5, MySQL/MariaDB `FULLTEXT` | Yes (`tjo_search_facets`) |
| Meilisearch | `search.NewMeilisearch(baseURL, apiKey)` | Meilisearch REST API (stdlib `net/http`, no SDK dependency) | Yes (`attributes.<key>`) |

### Database driver

```go
drv, err := search.NewSQL(
    app.Data.DB.Pool,
    search.DialectForType(app.Config.Database.Type),
)
if err != nil {
    return err
}
if err := drv.Migrate(ctx); err != nil {
    return err
}
```

- `Migrate` checks the database catalogue first, so PostgreSQL rows-only roles
  and concurrent startups succeed cleanly once the tables exist.
- On PostgreSQL, `WithPostgresConfig("english")` (or `"swedish"`, etc.) sets
  the text search configuration used by `to_tsvector` and
  `websearch_to_tsquery`. The default is `"simple"`, which works consistently
  across languages without language-specific stemming.
- On MySQL and MariaDB, InnoDB `FULLTEXT` uses `innodb_ft_min_token_size`
  (default 3 characters).

### Meilisearch driver

```go
drv, err := search.NewMeilisearch(
    os.Getenv("MEILISEARCH_URL"),
    os.Getenv("MEILISEARCH_KEY"),
)
```

- `Index` and `Delete` wait for Meilisearch's task to succeed by default so
  queued indexing jobs observe failures and retries, and writes are immediately
  searchable. Pass `search.WithMeilisearchAsync()` for fire-and-forget writes.
- Document `Attributes` are stored under a nested `"attributes"` object so user
  attribute keys can never collide with `"id"`, `"title"`, or `"body"`.
  Filterable attributes are merged with any attributes already registered on
  the server.

## Indexing and searching

```go
err := drv.Index(ctx, "products", search.Document{
    ID:    "sku-42",
    Title: "Burr Coffee Grinder",
    Body:  "Precision flat-burr grinder for espresso and filter coffee.",
    Attributes: map[string]string{
        "category": "coffee",
        "status":   "published",
    },
})

res, err := drv.Search(ctx, "products", search.Query{
    Text: "burr grinder",
    Filters: map[string][]string{
        "status":   {"published"},
        "category": {"coffee", "espresso"}, // OR within key, AND across keys
    },
    Facets: []string{"category", "status"},
    Limit:  20,
    Offset: 0,
})
```

- Empty `Query.Text` returns all documents matching `Filters` with facet counts
  and pagination (`Limit`, `Offset`, `Result.Total`).
- User queries are tokenized safely so punctuation and driver syntax characters
  (`-`, `:`, `"`, `*`, `+`) never cause query syntax errors.

## Queued event-driven indexing

Hook model changes to search indexing through `events.Dispatcher` and
`jobs.JobManager` using `search.IndexOnEvent` and `search.DeleteOnEvent`:

```go
type ProductSaved struct {
    ID        string
    Title     string
    Body      string
    Category  string
    Published bool
}

type ProductDeleted struct {
    ID string
}

search.IndexOnEvent(bus, "search.products.index", drv, "products",
    func(ctx context.Context, e ProductSaved) (search.Document, bool, error) {
        if !e.Published {
            return search.Document{}, false, nil
        }
        return search.Document{
            ID:         e.ID,
            Title:      e.Title,
            Body:       e.Body,
            Attributes: map[string]string{"category": e.Category},
        }, true, nil
    },
)

search.DeleteOnEvent(bus, "search.products.delete", drv, "products",
    func(ctx context.Context, e ProductDeleted) (string, error) {
        return e.ID, nil
    },
)

// Dispatch inside the model write transaction so rolled-back writes are never indexed:
_ = events.DispatchTx(ctx, tx, bus, ProductSaved{...})
```

## Blog starter

Projects created with `tjo new myapp -t blog` index posts on create, update and
delete and serve full-text search at `GET /posts?q=...` through `search.NewSQL`.
