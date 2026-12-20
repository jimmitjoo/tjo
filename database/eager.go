package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// eagerChunk is the most keys one eager load puts in an IN list: a chunk and
// a builder's own parameters stay far under every driver's limit, SQLite's
// old default of 999 included.
const eagerChunk = 500

// ErrEagerLimit is returned by LoadMany and LoadOne for a builder with a
// Limit, an Offset or a Union. A limit would apply across every parent, not
// to each, which is a wrong answer rather than an error.
var ErrEagerLimit = errors.New("database: an eager load cannot take a builder with Limit, Offset or Union")

var errEagerFuncs = errors.New("database: an eager load needs its parentKey, childKey and set functions")

// LoadMany loads a has-many relation for every parent in one query per 500
// distinct keys, instead of one query per parent (#393):
//
//	err := database.LoadMany(ctx, db.Table("comments").OrderBy("id", "ASC"), posts, "post_id",
//	    func(p *Post) int64 { return p.ID },
//	    func(c *Comment) int64 { return c.PostID },
//	    func(p *Post, cs []*Comment) { p.Comments = cs })
//
// The children are qb's rows, scanned with All, whose column is one of the
// parents' keys. qb is not changed, and everything else it says still
// applies: its Where, OrderBy (each parent's children come in its order),
// joins, Require and tenancy. The keys are required outside qb's own
// conditions, so an OrWhere in it cannot reach other parents' rows.
//
// set is called once for every parent, in order, with a slice of its own: an
// empty one for a parent without children. Nothing is set when a query
// fails, and no query runs when no parent is given.
func LoadMany[P any, C any, K comparable](ctx context.Context, qb *QueryBuilder, parents []P, column string,
	parentKey func(P) K, childKey func(C) K, set func(P, []C)) error {
	if parentKey == nil || childKey == nil || set == nil {
		return errEagerFuncs
	}
	keys := make([]K, 0, len(parents))
	for _, p := range parents {
		keys = append(keys, parentKey(p))
	}
	groups, err := eagerLoad(ctx, qb, column, keys, childKey)
	if err != nil {
		return err
	}
	for i, p := range parents {
		g := groups[keys[i]]
		own := make([]C, len(g))
		copy(own, g)
		set(p, own)
	}
	return nil
}

// LoadOne loads a belongs-to relation for every parent in one query per 500
// distinct keys (#393):
//
//	err := database.LoadOne(ctx, db.Table("customers"), orders, "id",
//	    func(o *Order) (int64, bool) { return o.CustomerID.Int64, o.CustomerID.Valid },
//	    func(c *Customer) int64 { return c.ID },
//	    func(o *Order, c *Customer) { o.Customer = c })
//
// parentKey reports false for a parent with no key, such as a NULL foreign
// key; it is skipped. set is called for each parent whose related row was
// found, with the first in qb's order when several share a key. qb is used
// as LoadMany uses it.
func LoadOne[P any, C any, K comparable](ctx context.Context, qb *QueryBuilder, parents []P, column string,
	parentKey func(P) (K, bool), childKey func(C) K, set func(P, C)) error {
	if parentKey == nil || childKey == nil || set == nil {
		return errEagerFuncs
	}
	keys := make([]K, 0, len(parents))
	has := make([]bool, len(parents))
	for i, p := range parents {
		k, ok := parentKey(p)
		has[i] = ok
		if ok {
			keys = append(keys, k)
		}
	}
	groups, err := eagerLoad(ctx, qb, column, keys, childKey)
	if err != nil {
		return err
	}
	for i, p := range parents {
		if !has[i] {
			continue
		}
		k, _ := parentKey(p)
		if g := groups[k]; len(g) > 0 {
			set(p, g[0])
		}
	}
	return nil
}

// eagerLoad runs qb once per chunk of the distinct keys, with column IN the
// chunk required, and groups the rows by childKey.
func eagerLoad[C any, K comparable](ctx context.Context, qb *QueryBuilder, column string, keys []K, childKey func(C) K) (map[K][]C, error) {
	// Every check runs with no parents too: an empty list is not a way
	// around one.
	if qb == nil {
		return nil, ErrNoConnection
	}
	if qb.err != nil {
		return nil, qb.err
	}
	if qb.table == "" {
		return nil, errors.New("database: an eager load needs a builder with a Table")
	}
	if !isValidIdentifier(column) {
		return nil, fmt.Errorf("database: invalid column name in an eager load: %q", column)
	}
	if qb.limitCount > 0 || qb.offsetCount > 0 || qb.unionQuery != nil {
		return nil, ErrEagerLimit
	}

	seen := make(map[K]bool, len(keys))
	distinct := make([]K, 0, len(keys))
	for _, k := range keys {
		if !seen[k] {
			seen[k] = true
			distinct = append(distinct, k)
		}
	}

	if len(distinct) == 0 {
		// No query, but a tenant-owned table still needs a tenant. Asked only
		// here: a query asks itself, and would log AllTenants twice.
		if _, err := qb.mode(ctx); err != nil {
			return nil, err
		}
		return nil, nil
	}

	groups := make(map[K][]C, len(distinct))
	for start := 0; start < len(distinct); start += eagerChunk {
		chunk := distinct[start:min(start+eagerChunk, len(distinct))]
		params := make([]interface{}, len(chunk))
		for i, k := range chunk {
			params[i] = k
		}
		c := qb.clone()
		c.requiredConds = append(c.requiredConds, whereCondition{
			column:       column,
			operator:     "IN",
			placeholders: "(" + strings.TrimSuffix(strings.Repeat("?, ", len(chunk)), ", ") + ")",
			params:       params,
			logic:        "AND",
		})
		rows, err := All[C](ctx, c)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			k := childKey(r)
			groups[k] = append(groups[k], r)
		}
	}
	return groups, nil
}
