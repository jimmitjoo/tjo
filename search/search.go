// Package search provides full-text search across SQL databases (PostgreSQL
// tsvector, SQLite FTS5, MySQL/MariaDB FULLTEXT) and Meilisearch behind a
// single Driver interface, with queued event-driven indexing.
package search

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

const (
	defaultSearchLimit   = 20
	maxSearchLimit       = 100
	maxSearchOffset      = 1000
	maxDocIDLength       = 191 // satisfies both Meilisearch (511) and MySQL VARCHAR(191)
	maxAttrValueBytes    = 191 // matches MySQL VARCHAR(191) facet index column
	maxTotalFilterValues = 200 // prevents hitting SQLite's bind variable limit
)

var (
	// ErrInvalidIndex is returned when an index name is empty or contains
	// characters outside [a-zA-Z0-9_-].
	ErrInvalidIndex = errors.New("search: invalid index name")

	// ErrInvalidDocument is returned when a document has an invalid ID,
	// invalid attribute key, or oversized attribute value.
	ErrInvalidDocument = errors.New("search: invalid document")

	// ErrInvalidFilterKey is returned when a filter or facet key contains
	// characters outside [a-zA-Z0-9_-].
	ErrInvalidFilterKey = errors.New("search: invalid filter or facet key")

	// ErrInvalidQuery is returned when a query exceeds Offset or filter limits.
	ErrInvalidQuery = errors.New("search: invalid query")
)

// Document is a searchable record stored in an index.
type Document struct {
	ID         string            // stable document identifier matching [a-zA-Z0-9_-]{1,191}
	Title      string            // primary heading, weighted higher than Body where supported
	Body       string            // main searchable text
	Attributes map[string]string // exact-match filterable and facetable attributes (values <= 191 bytes)
}

// Query describes a full-text search request.
type Query struct {
	// Text is the user's search query. When empty, all documents matching
	// Filters are returned.
	Text string

	// Filters restricts results by attribute values: keys are AND-combined and
	// values within a key are OR-combined. Total filter values across all keys
	// must not exceed 200.
	Filters map[string][]string

	// Facets lists attribute keys whose value counts should be returned in
	// Result.Facets for the matching result set.
	Facets []string

	// Limit caps returned hits (default 20, maximum 100).
	Limit int

	// Offset skips the first Offset hits for pagination (0..1000).
	Offset int
}

// Hit is one matching document returned by Driver.Search.
type Hit struct {
	ID         string
	Title      string
	Body       string
	Attributes map[string]string
	Score      float64
}

// Result is the response from Driver.Search.
type Result struct {
	Hits   []Hit
	Total  int
	Facets map[string]map[string]int
}

// Driver indexes, removes and searches documents.
type Driver interface {
	Index(ctx context.Context, index string, docs ...Document) error
	Delete(ctx context.Context, index string, ids ...string) error
	Search(ctx context.Context, index string, q Query) (*Result, error)
}

func validateIndexName(index string) error {
	if !isSafeIdent(index, 64) {
		return fmt.Errorf("%w: %q (must match [a-zA-Z0-9_-]{1,64})", ErrInvalidIndex, index)
	}
	return nil
}

func validateAttrKey(key string) error {
	if !isSafeIdent(key, 64) {
		return fmt.Errorf("%w: %q (must match [a-zA-Z0-9_-]{1,64})", ErrInvalidFilterKey, key)
	}
	return nil
}

func validateDocumentID(id string) error {
	if !isSafeIdent(id, maxDocIDLength) {
		return fmt.Errorf("%w: ID %q must match [a-zA-Z0-9_-]{1,%d}", ErrInvalidDocument, id, maxDocIDLength)
	}
	return nil
}

func validateDocument(doc Document) error {
	if err := validateDocumentID(doc.ID); err != nil {
		return err
	}
	for k, v := range doc.Attributes {
		if err := validateAttrKey(k); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidDocument, err)
		}
		if len(v) > maxAttrValueBytes {
			return fmt.Errorf("%w: attribute %q value exceeds %d bytes", ErrInvalidDocument, k, maxAttrValueBytes)
		}
	}
	return nil
}

func normalizeDocument(doc Document) Document {
	doc.Title = norm.NFC.String(doc.Title)
	doc.Body = norm.NFC.String(doc.Body)
	return doc
}

func validateQuery(q Query) (Query, error) {
	if q.Limit <= 0 {
		q.Limit = defaultSearchLimit
	}
	if q.Limit > maxSearchLimit {
		q.Limit = maxSearchLimit
	}
	if q.Offset < 0 || q.Offset > maxSearchOffset {
		return q, fmt.Errorf("%w: offset %d must be between 0 and %d", ErrInvalidQuery, q.Offset, maxSearchOffset)
	}
	totalFilterVals := 0
	for k, vals := range q.Filters {
		if err := validateAttrKey(k); err != nil {
			return q, err
		}
		totalFilterVals += len(vals)
		if totalFilterVals > maxTotalFilterValues {
			return q, fmt.Errorf("%w: filter value count exceeds %d", ErrInvalidQuery, maxTotalFilterValues)
		}
	}
	for _, f := range q.Facets {
		if err := validateAttrKey(f); err != nil {
			return q, err
		}
	}
	return q, nil
}

func isSafeIdent(s string, maxLen int) bool {
	if len(s) == 0 || len(s) > maxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// tokenizeQuery normalizes text to Unicode NFC and splits it into safe
// alphanumeric search terms so decomposed accents ("naïve"), punctuation, and
// driver-specific operators behave consistently across all drivers.
func tokenizeQuery(text string) []string {
	text = norm.NFC.String(text)
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(unicode.ToLower(r))
		} else {
			flush()
		}
	}
	flush()
	return tokens
}
