package search

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/sqlerr"
	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/jobs"
)

const (
	searchDocsTable     = "tjo_search_documents"
	searchFacetsTable   = "tjo_search_facets"
	searchFTSTable      = "tjo_search_fts"
	searchDocsTSVIndex  = "tjo_search_documents_tsv"
	searchDocsFTIndex   = "tjo_search_documents_ft"
	searchFacetsLookup  = "tjo_search_facets_lookup"
	defaultPGTextConfig = "simple"
)

// SQLDriver implements Driver using PostgreSQL tsvector, SQLite FTS5, or
// MySQL/MariaDB FULLTEXT indexes, plus a shared facet/filter table.
type SQLDriver struct {
	db       *sql.DB
	dialect  jobs.Dialect
	pgConfig string
	now      func() time.Time
}

// SQLOption configures NewSQL.
type SQLOption func(*SQLDriver)

// WithSQLClock overrides the clock used for document updated_at timestamps.
func WithSQLClock(now func() time.Time) SQLOption {
	return func(d *SQLDriver) { d.now = now }
}

// WithPostgresConfig sets the PostgreSQL text search configuration passed to
// to_tsvector and websearch_to_tsquery (default "simple", e.g. "english" or "swedish").
func WithPostgresConfig(regconfig string) SQLOption {
	return func(d *SQLDriver) {
		if regconfig != "" {
			d.pgConfig = regconfig
		}
	}
}

// NewSQL creates a database-backed search Driver. Call Migrate once before use.
func NewSQL(db *sql.DB, dialect jobs.Dialect, opts ...SQLOption) (*SQLDriver, error) {
	if db == nil {
		return nil, errors.New("search: SQLDriver requires a non-nil *sql.DB")
	}
	d := &SQLDriver{
		db:       db,
		dialect:  dialect,
		pgConfig: defaultPGTextConfig,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	if !isSafeIdent(d.pgConfig, 32) {
		return nil, fmt.Errorf("search: invalid PostgreSQL text search config %q", d.pgConfig)
	}
	return d, nil
}

// DialectForType maps a tjo DATABASE_TYPE string ("postgres", "mysql",
// "mariadb", "sqlite", "sqlite3") to a jobs.Dialect.
func DialectForType(dbType string) jobs.Dialect {
	switch strings.ToLower(strings.TrimSpace(dbType)) {
	case "postgres", "postgresql", "pgx":
		return jobs.DialectPostgres
	case "mysql", "mariadb":
		return jobs.DialectMySQL
	default:
		return jobs.DialectSQLite
	}
}

func (d *SQLDriver) clock() time.Time {
	if d.now != nil {
		return d.now().UTC()
	}
	return time.Now().UTC()
}

func (d *SQLDriver) rebind(query string) string {
	if d.dialect != jobs.DialectPostgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, r := range query {
		if r == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (d *SQLDriver) beginTx(ctx context.Context) (*sql.Tx, error) {
	if d.dialect == jobs.DialectSQLite {
		return d.db.BeginTx(ctx, nil)
	}
	return d.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

type ddlObject struct {
	name    string
	indexOn string
	ddl     string
}

// Migrate creates the search tables and full-text indexes when missing.
// Checks the database catalogue first so rows-only PostgreSQL roles and
// concurrent startups succeed without errors.
func (d *SQLDriver) Migrate(ctx context.Context) error {
	var objects []ddlObject
	var collation string
	switch d.dialect {
	case jobs.DialectPostgres:
		objects = []ddlObject{
			{
				name: searchDocsTable,
				ddl: `CREATE TABLE ` + searchDocsTable + ` (
					index_name TEXT NOT NULL,
					doc_id     TEXT NOT NULL,
					title      TEXT NOT NULL,
					body       TEXT NOT NULL,
					attributes TEXT NOT NULL,
					tsv        TSVECTOR NOT NULL,
					updated_at TIMESTAMPTZ NOT NULL,
					PRIMARY KEY (index_name, doc_id)
				)`,
			},
			{
				name:    searchDocsTSVIndex,
				indexOn: searchDocsTable,
				ddl:     `CREATE INDEX ` + searchDocsTSVIndex + ` ON ` + searchDocsTable + ` USING GIN (tsv)`,
			},
			{
				name: searchFacetsTable,
				ddl: `CREATE TABLE ` + searchFacetsTable + ` (
					index_name TEXT NOT NULL,
					doc_id     TEXT NOT NULL,
					name       TEXT NOT NULL,
					value      TEXT NOT NULL,
					PRIMARY KEY (index_name, doc_id, name)
				)`,
			},
			{
				name:    searchFacetsLookup,
				indexOn: searchFacetsTable,
				ddl:     `CREATE INDEX ` + searchFacetsLookup + ` ON ` + searchFacetsTable + ` (index_name, name, value, doc_id)`,
			},
		}
	case jobs.DialectMySQL:
		// Exact keys, as on the other databases: case, accents and trailing
		// spaces (#444).
		var err error
		if collation, err = sqlkeys.Collation(ctx, d.db); err != nil {
			return fmt.Errorf("search: migrate: %w", err)
		}
		short, long := sqlkeys.Type(collation, 64), sqlkeys.Type(collation, 191)
		objects = []ddlObject{
			{
				name: searchDocsTable,
				ddl: `CREATE TABLE ` + searchDocsTable + ` (
					index_name ` + short + ` NOT NULL,
					doc_id     ` + long + ` NOT NULL,
					title      TEXT NOT NULL,
					body       LONGTEXT NOT NULL,
					attributes LONGTEXT NOT NULL,
					updated_at DATETIME(6) NOT NULL,
					PRIMARY KEY (index_name, doc_id),
					FULLTEXT INDEX ` + searchDocsFTIndex + ` (title, body)
				)`,
			},
			{
				name: searchFacetsTable,
				ddl: `CREATE TABLE ` + searchFacetsTable + ` (
					index_name ` + short + ` NOT NULL,
					doc_id     ` + long + ` NOT NULL,
					name       ` + short + ` NOT NULL,
					value      ` + long + ` NOT NULL,
					PRIMARY KEY (index_name, doc_id, name)
				)`,
			},
			{
				name:    searchFacetsLookup,
				indexOn: searchFacetsTable,
				ddl:     `CREATE INDEX ` + searchFacetsLookup + ` ON ` + searchFacetsTable + ` (index_name, name, value, doc_id)`,
			},
		}
	default:
		objects = []ddlObject{
			{
				name: searchDocsTable,
				ddl: `CREATE TABLE ` + searchDocsTable + ` (
					index_name TEXT NOT NULL,
					doc_id     TEXT NOT NULL,
					title      TEXT NOT NULL,
					body       TEXT NOT NULL,
					attributes TEXT NOT NULL,
					updated_at DATETIME NOT NULL,
					PRIMARY KEY (index_name, doc_id)
				)`,
			},
			{
				name: searchFTSTable,
				ddl: `CREATE VIRTUAL TABLE ` + searchFTSTable + ` USING fts5(
					index_name UNINDEXED,
					doc_id UNINDEXED,
					title,
					body,
					tokenize='unicode61'
				)`,
			},
			{
				name: searchFacetsTable,
				ddl: `CREATE TABLE ` + searchFacetsTable + ` (
					index_name TEXT NOT NULL,
					doc_id     TEXT NOT NULL,
					name       TEXT NOT NULL,
					value      TEXT NOT NULL,
					PRIMARY KEY (index_name, doc_id, name)
				)`,
			},
			{
				name:    searchFacetsLookup,
				indexOn: searchFacetsTable,
				ddl:     `CREATE INDEX ` + searchFacetsLookup + ` ON ` + searchFacetsTable + ` (index_name, name, value, doc_id)`,
			},
		}
	}

	create := func(q pglock.Querier) error {
		for _, obj := range objects {
			// Looking and creating are tried again when they lose to another
			// instance's DDL: MySQL's 1213 (#508).
			if err := sqlerr.Ensure(ctx, q, obj.name, obj.ddl, func() (bool, error) { return d.schemaHas(ctx, q, obj) }); err != nil {
				var look *sqlerr.LookError
				if errors.As(err, &look) {
					return fmt.Errorf("search: migrate: checking %s: %w", obj.name, look.Err)
				}
				return fmt.Errorf("search: migrate: creating %s: %w", obj.name, err)
			}
		}
		return nil
	}
	if d.dialect == jobs.DialectMySQL {
		if err := create(d.db); err != nil {
			return err
		}
		// Tables made before #444 are said how to convert, never converted.
		col := func(name string, size int) sqlkeys.Column { return sqlkeys.Column{Name: name, Size: size} }
		return sqlkeys.Advise(ctx, d.db, "search", collation,
			sqlkeys.Table{Name: searchDocsTable, Columns: []sqlkeys.Column{col("index_name", 64), col("doc_id", 191)}},
			sqlkeys.Table{Name: searchFacetsTable, Columns: []sqlkeys.Column{col("index_name", 64), col("doc_id", 191), col("name", 64), col("value", 191)}})
	}
	if d.dialect != jobs.DialectPostgres {
		return create(d.db)
	}
	// Looking again is not enough on PostgreSQL: the loser of the race failed
	// with 42710 and did not find the winner's table (#486). So what is
	// missing is created one instance at a time.
	return pglock.Ensure(ctx, d.db, pglock.SearchSchema, func(q pglock.Querier) bool {
		for _, obj := range objects {
			if ok, err := d.schemaHas(ctx, q, obj); err != nil || !ok {
				return true
			}
		}
		return false
	}, create)
}

func (d *SQLDriver) schemaHas(ctx context.Context, q pglock.Querier, o ddlObject) (bool, error) {
	var (
		query string
		args  []any
	)
	switch {
	case d.dialect == jobs.DialectPostgres:
		query = `SELECT COUNT(*) FROM (SELECT to_regclass($1) AS rel) found WHERE rel IS NOT NULL`
		args = []any{o.name}
	case d.dialect == jobs.DialectMySQL && o.indexOn != "":
		query = `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`
		args = []any{o.indexOn, o.name}
	case d.dialect == jobs.DialectMySQL:
		query = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`
		args = []any{o.name}
	case o.indexOn != "":
		query = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`
		args = []any{o.name}
	default:
		query = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`
		args = []any{o.name}
	}
	var n int
	if err := q.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// Index inserts or updates documents in the named index.
func (d *SQLDriver) Index(ctx context.Context, index string, docs ...Document) error {
	if err := validateIndexName(index); err != nil {
		return err
	}
	if len(docs) == 0 {
		return nil
	}
	for _, doc := range docs {
		if err := validateDocument(doc); err != nil {
			return err
		}
	}

	tx, err := d.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := d.clock()
	for _, rawDoc := range docs {
		doc := normalizeDocument(rawDoc)
		attrs := doc.Attributes
		if attrs == nil {
			attrs = map[string]string{}
		}
		attrsJSON, err := json.Marshal(attrs)
		if err != nil {
			return err
		}

		switch d.dialect {
		case jobs.DialectPostgres:
			if _, err := tx.ExecContext(ctx, d.rebind(
				`INSERT INTO `+searchDocsTable+` (index_name, doc_id, title, body, attributes, tsv, updated_at)
				 VALUES (?, ?, ?, ?, ?,
				         setweight(to_tsvector(?::regconfig, ?), 'A') || setweight(to_tsvector(?::regconfig, ?), 'B'),
				         ?)
				 ON CONFLICT (index_name, doc_id) DO UPDATE SET
				     title = EXCLUDED.title,
				     body = EXCLUDED.body,
				     attributes = EXCLUDED.attributes,
				     tsv = EXCLUDED.tsv,
				     updated_at = EXCLUDED.updated_at`),
				index, doc.ID, doc.Title, doc.Body, string(attrsJSON),
				d.pgConfig, doc.Title, d.pgConfig, doc.Body, now); err != nil {
				return err
			}
		case jobs.DialectMySQL:
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO `+searchDocsTable+` (index_name, doc_id, title, body, attributes, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?)
				 ON DUPLICATE KEY UPDATE
				     title = VALUES(title),
				     body = VALUES(body),
				     attributes = VALUES(attributes),
				     updated_at = VALUES(updated_at)`,
				index, doc.ID, doc.Title, doc.Body, string(attrsJSON), now); err != nil {
				return err
			}
		default:
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO `+searchDocsTable+` (index_name, doc_id, title, body, attributes, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?)
				 ON CONFLICT (index_name, doc_id) DO UPDATE SET
				     title = excluded.title,
				     body = excluded.body,
				     attributes = excluded.attributes,
				     updated_at = excluded.updated_at`,
				index, doc.ID, doc.Title, doc.Body, string(attrsJSON), now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM `+searchFTSTable+` WHERE index_name = ? AND doc_id = ?`,
				index, doc.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO `+searchFTSTable+` (index_name, doc_id, title, body) VALUES (?, ?, ?, ?)`,
				index, doc.ID, doc.Title, doc.Body); err != nil {
				return err
			}
		}

		if _, err := tx.ExecContext(ctx, d.rebind(
			`DELETE FROM `+searchFacetsTable+` WHERE index_name = ? AND doc_id = ?`),
			index, doc.ID); err != nil {
			return err
		}
		if len(attrs) > 0 {
			keys := make([]string, 0, len(attrs))
			for k := range attrs {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if _, err := tx.ExecContext(ctx, d.rebind(
					`INSERT INTO `+searchFacetsTable+` (index_name, doc_id, name, value) VALUES (?, ?, ?, ?)`),
					index, doc.ID, k, attrs[k]); err != nil {
					return err
				}
			}
		}
	}

	return tx.Commit()
}

// Delete removes documents by ID from the named index.
func (d *SQLDriver) Delete(ctx context.Context, index string, ids ...string) error {
	if err := validateIndexName(index); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}

	tx, err := d.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, d.rebind(
			`DELETE FROM `+searchDocsTable+` WHERE index_name = ? AND doc_id = ?`),
			index, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, d.rebind(
			`DELETE FROM `+searchFacetsTable+` WHERE index_name = ? AND doc_id = ?`),
			index, id); err != nil {
			return err
		}
		if d.dialect == jobs.DialectSQLite {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM `+searchFTSTable+` WHERE index_name = ? AND doc_id = ?`,
				index, id); err != nil {
				return err
			}
		}
	}

	return tx.Commit()
}

// Search executes a full-text query with optional filters, facets and pagination.
func (d *SQLDriver) Search(ctx context.Context, index string, q Query) (*Result, error) {
	if err := validateIndexName(index); err != nil {
		return nil, err
	}
	var err error
	q, err = validateQuery(q)
	if err != nil {
		return nil, err
	}

	trimmed := strings.TrimSpace(q.Text)
	tokens := tokenizeQuery(trimmed)
	if trimmed != "" && len(tokens) == 0 {
		// Pure punctuation query matches nothing rather than dumping the index.
		return &Result{Hits: []Hit{}, Facets: emptyFacets(q.Facets)}, nil
	}

	fromClause, whereParts, whereArgs, scoreExpr, scoreArgs := d.buildSearchClauses(index, trimmed, tokens, q.Filters)
	whereSQL := strings.Join(whereParts, " AND ")

	// 1. Total matching documents.
	var total int
	countQuery := "SELECT COUNT(*) FROM " + fromClause + " WHERE " + whereSQL
	if err := d.db.QueryRowContext(ctx, d.rebind(countQuery), whereArgs...).Scan(&total); err != nil {
		return nil, fmt.Errorf("search: count: %w", err)
	}

	res := &Result{
		Hits:   []Hit{},
		Total:  total,
		Facets: emptyFacets(q.Facets),
	}
	if total == 0 {
		return res, nil
	}

	// 2. Ranked, paginated hits.
	selectArgs := make([]any, 0, len(scoreArgs)+len(whereArgs)+2)
	selectArgs = append(selectArgs, scoreArgs...)
	selectArgs = append(selectArgs, whereArgs...)
	selectArgs = append(selectArgs, q.Limit, q.Offset)

	orderBy := "score DESC, d.updated_at DESC, d.doc_id ASC"
	if trimmed == "" {
		orderBy = "d.updated_at DESC, d.doc_id ASC"
	}

	selectQuery := "SELECT d.doc_id, d.title, d.body, d.attributes, " + scoreExpr + " AS score" +
		" FROM " + fromClause +
		" WHERE " + whereSQL +
		" ORDER BY " + orderBy +
		" LIMIT ? OFFSET ?"

	rows, err := d.db.QueryContext(ctx, d.rebind(selectQuery), selectArgs...)
	if err != nil {
		return nil, fmt.Errorf("search: query: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			hit       Hit
			attrsJSON string
		)
		if err := rows.Scan(&hit.ID, &hit.Title, &hit.Body, &attrsJSON, &hit.Score); err != nil {
			return nil, err
		}
		if attrsJSON != "" {
			var attrs map[string]string
			if err := json.Unmarshal([]byte(attrsJSON), &attrs); err == nil && len(attrs) > 0 {
				hit.Attributes = attrs
			}
		}
		res.Hits = append(res.Hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 3. Facet distribution across all matching documents.
	if len(q.Facets) > 0 {
		facetNames := slices.Clone(q.Facets)
		sort.Strings(facetNames)
		facetPlaceholders := strings.TrimSuffix(strings.Repeat("?,", len(facetNames)), ",")

		facetArgs := make([]any, 0, 1+len(facetNames)+len(whereArgs))
		facetArgs = append(facetArgs, index)
		for _, fn := range facetNames {
			facetArgs = append(facetArgs, fn)
		}
		facetArgs = append(facetArgs, whereArgs...)

		facetQuery := "SELECT f.name, f.value, COUNT(*) FROM " + searchFacetsTable + " f" +
			" WHERE f.index_name = ? AND f.name IN (" + facetPlaceholders + ")" +
			" AND f.doc_id IN (SELECT d.doc_id FROM " + fromClause + " WHERE " + whereSQL + ")" +
			" GROUP BY f.name, f.value"

		fRows, err := d.db.QueryContext(ctx, d.rebind(facetQuery), facetArgs...)
		if err != nil {
			return nil, fmt.Errorf("search: facets: %w", err)
		}
		defer fRows.Close()

		for fRows.Next() {
			var (
				name, val string
				count     int
			)
			if err := fRows.Scan(&name, &val, &count); err != nil {
				return nil, err
			}
			if res.Facets[name] == nil {
				res.Facets[name] = map[string]int{}
			}
			res.Facets[name][val] = count
		}
		if err := fRows.Err(); err != nil {
			return nil, err
		}
	}

	return res, nil
}

func (d *SQLDriver) buildSearchClauses(index, trimmed string, tokens []string, filters map[string][]string) (fromClause string, whereParts []string, whereArgs []any, scoreExpr string, scoreArgs []any) {
	fromClause = searchDocsTable + " d"
	whereParts = []string{"d.index_name = ?"}
	whereArgs = []any{index}
	scoreExpr = "0.0"

	if trimmed != "" {
		switch d.dialect {
		case jobs.DialectPostgres:
			// Use plainto_tsquery (not websearch_to_tsquery) so words like "or"
			// are treated as plain terms ANDed together, matching SQLite and MySQL.
			qText := strings.Join(tokens, " ")
			whereParts = append(whereParts, "d.tsv @@ plainto_tsquery(?::regconfig, ?)")
			whereArgs = append(whereArgs, d.pgConfig, qText)
			scoreExpr = "ts_rank(d.tsv, plainto_tsquery(?::regconfig, ?))"
			scoreArgs = []any{d.pgConfig, qText}
		case jobs.DialectMySQL:
			boolQuery := mysqlBooleanQuery(tokens)
			whereParts = append(whereParts, "MATCH(d.title, d.body) AGAINST (? IN BOOLEAN MODE) > 0")
			whereArgs = append(whereArgs, boolQuery)
			scoreExpr = "MATCH(d.title, d.body) AGAINST (? IN BOOLEAN MODE)"
			scoreArgs = []any{boolQuery}
		default:
			ftsQuery := sqliteFTS5Query(tokens)
			fromClause = searchFTSTable + " fts JOIN " + searchDocsTable + " d ON d.index_name = fts.index_name AND d.doc_id = fts.doc_id"
			whereParts = append(whereParts, searchFTSTable+" MATCH ?")
			whereArgs = append(whereArgs, ftsQuery)
			// bm25 returns more-negative scores for better matches; negate so higher is better.
			scoreExpr = "-bm25(" + searchFTSTable + ", 0.0, 0.0, 2.0, 1.0)"
		}
	}

	if len(filters) > 0 {
		keys := make([]string, 0, len(filters))
		for k := range filters {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			vals := filters[k]
			if len(vals) == 0 {
				continue
			}
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(vals)), ",")
			whereParts = append(whereParts,
				"EXISTS (SELECT 1 FROM "+searchFacetsTable+" sf WHERE sf.index_name = d.index_name AND sf.doc_id = d.doc_id AND sf.name = ? AND sf.value IN ("+placeholders+"))")
			whereArgs = append(whereArgs, k)
			for _, v := range vals {
				whereArgs = append(whereArgs, v)
			}
		}
	}

	return fromClause, whereParts, whereArgs, scoreExpr, scoreArgs
}

func sqliteFTS5Query(tokens []string) string {
	quoted := make([]string, len(tokens))
	for i, tok := range tokens {
		quoted[i] = `"` + tok + `"`
	}
	return strings.Join(quoted, " ")
}

// innodbStopwords are the default MySQL/MariaDB InnoDB FULLTEXT stopwords.
// Requiring them with "+" in boolean mode empties results even when the other
// terms match, so mysqlBooleanQuery drops them when stronger terms are present.
var innodbStopwords = map[string]bool{
	"a": true, "about": true, "an": true, "are": true, "as": true, "at": true,
	"be": true, "by": true, "com": true, "de": true, "en": true, "for": true,
	"from": true, "how": true, "i": true, "in": true, "is": true, "it": true,
	"la": true, "of": true, "on": true, "or": true, "that": true, "the": true,
	"this": true, "to": true, "was": true, "what": true, "when": true,
	"where": true, "who": true, "will": true, "with": true, "und": true, "www": true,
}

func mysqlBooleanQuery(tokens []string) string {
	var strong []string
	for _, tok := range tokens {
		if len([]rune(tok)) >= 3 && !innodbStopwords[tok] {
			strong = append(strong, "+"+tok)
		}
	}
	if len(strong) > 0 {
		return strings.Join(strong, " ")
	}
	terms := make([]string, len(tokens))
	for i, tok := range tokens {
		terms[i] = "+" + tok
	}
	return strings.Join(terms, " ")
}

func emptyFacets(names []string) map[string]map[string]int {
	if len(names) == 0 {
		return nil
	}
	out := make(map[string]map[string]int, len(names))
	for _, name := range names {
		out[name] = map[string]int{}
	}
	return out
}
