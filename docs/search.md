# Full-Text Search

Package `search` provides a single `search.Driver` interface backed by either
your application's SQL database or a Meilisearch server, plus queued
event-driven indexing through `events` and `jobs`.

It is an opt-in package: applications that do not import `search` do not link
it.

## Drivers

| Driver | Constructor | Full-text engine | Filters & facets |
|---|---|---|---|
| SQL | `search.NewSQL(db, dialect)` | PostgreSQL `tsvector` + GIN (`plainto_tsquery`), SQLite FTS5, MySQL/MariaDB `FULLTEXT` | Yes (`tjo_search_facets`) |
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
  and concurrent startups succeed cleanly once the tables exist. Call `Migrate`
  once at startup, not on every request.
- On PostgreSQL, `WithPostgresConfig("english")` (or `"swedish"`, etc.) sets
  the text search configuration used by `to_tsvector` and `plainto_tsquery`.
  The default is `"simple"`, which works consistently across languages without
  language-specific stemming.
- On MySQL and MariaDB, InnoDB `FULLTEXT` ignores tokens shorter than
  `innodb_ft_min_token_size` (default 3 characters) and InnoDB stopwords;
  `SQLDriver` drops those from boolean queries when longer non-stopword terms
  are present so queries such as `"the postgres guide"` still match.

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

## Indexing, validation and searching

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

- All drivers enforce the same validation upfront: index names and attribute
  keys match `[a-zA-Z0-9_-]{1,64}`, document IDs match `[a-zA-Z0-9_-]{1,191}`,
  attribute values are at most 191 bytes, `Offset` is bounded to `0..1000`, and
  a query accepts at most 200 total filter values. HTTP handlers passing
  user-supplied `Offset` or `Filters` should check
  `errors.Is(err, search.ErrInvalidQuery)` and
  `errors.Is(err, search.ErrInvalidFilterKey)` and return `400 Bad Request`.
- Text is normalized to Unicode NFC before indexing and tokenizing so composed
  and decomposed accents (`"naïve"`) match consistently across all drivers.
- Empty `Query.Text` returns all documents matching `Filters` with facet counts
  and pagination (`Limit`, `Offset`, `Result.Total`).

## Queued event-driven indexing

Carry **only the model ID** in domain events and reload the current row inside
`toDoc`. That prevents retried jobs from resurrecting deleted models or
overwriting newer edits with stale snapshots. Returning `(Document{ID: id},
false, nil)` removes the document from the index when a model is deleted or
transitions from published to draft:

```go
type ProductChanged struct {
    ID string
}

search.IndexOnEvent(bus, "search.products.sync", drv, "products",
    func(ctx context.Context, e ProductChanged) (search.Document, bool, error) {
        p, err := models.Products.Find(ctx, e.ID)
        if errors.Is(err, sql.ErrNoRows) {
            // Deleted record: returning ok=false with ID removes it from the index.
            return search.Document{ID: e.ID}, false, nil
        }
        if err != nil {
            return search.Document{}, false, err
        }
        if !p.Published {
            // Unpublished draft: remove from the index.
            return search.Document{ID: e.ID}, false, nil
        }
        return search.Document{
            ID:         p.ID,
            Title:      p.Title,
            Body:       p.Description,
            Attributes: map[string]string{"category": p.Category},
        }, true, nil
    },
)

// Dispatch inside the model write transaction so rolled-back writes are never indexed:
_ = events.DispatchTx(ctx, tx, bus, ProductChanged{ID: product.ID})
```

To backfill existing records after enabling search or switching drivers, call
`search.Reindex(ctx, drv, "products", docs)`.

**Known concurrency limitation:** with multiple concurrent job workers, two
workers handling events for the same document ID at the exact same moment can
race (worker A reads before delete, worker B deletes, worker A writes the
older row). Applications that need strict single-document ordering under high
concurrency should serialize indexing per document or run periodic `Reindex`
sweeps.

## Blog starter

Projects created with `tjo new myapp -t blog` migrate the search index once at
startup (`InitPostSearch`), backfill existing posts (`ReindexPosts`), queue
post indexing and deletion inside the write transaction via
`events.DispatchTx` (`PostChanged{ID}`), and serve full-text search at
`GET /posts?q=...`.
