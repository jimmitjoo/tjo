package database

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ErrInvalidCursor is returned by CursorPaginate for a cursor it did not
// issue for this listing: malformed, changed, signed with another key, or
// from another table or sort order. A handler answers it with 400. It is
// found before any query runs.
var ErrInvalidCursor = errors.New("database: invalid cursor")

// ErrCursorTooLong is returned by CursorPaginate when a row's sort values
// make a cursor longer than the 8 KiB it decodes. It is an error on the page
// that would issue the cursor, so an application can fall back to Paginate
// there, rather than on the request that would bring it back.
var ErrCursorTooLong = errors.New("database: the sort values make a cursor too long")

// SortKey is one column of a cursor's order.
type SortKey struct {
	Column string
	Desc   bool
}

// CursorPage is one page of a cursor walk. Next and Prev are the cursors of
// the pages after and before it, or "" when there is none.
type CursorPage[T any] struct {
	Items []T
	Next  string
	Prev  string
}

// MaxCursorPerPage is the largest page CursorPaginate serves.
const MaxCursorPerPage = 1000

// Cursors signs and checks cursors with a key (#394). A cursor is not
// secret, but an unsigned one could carry a value of another type than its
// column, which some databases answer with an error rather than no rows.
// Signed, only cursors tjo issued are taken.
type Cursors struct {
	key []byte
}

// NewCursors makes cursors signed with key, such as the application's
// encryption key ([]byte(app.EncryptionKey)), which it copies. A key shorter
// than 32 bytes is an error.
func NewCursors(key []byte) (*Cursors, error) {
	if len(key) < 32 {
		return nil, fmt.Errorf("database: NewCursors needs a key of at least 32 bytes, not %d", len(key))
	}
	return &Cursors{key: append([]byte(nil), key...)}, nil
}

// maxCursorLen is the longest cursor decoded: one of tjo's is a few hundred
// bytes, and a longer query parameter is refused before any work.
const maxCursorLen = 8 << 10

const cursorMACSize = 16

type cursorState struct {
	fingerprint string
	prev        bool
	values      []any
}

type cursorJSON struct {
	F string      `json:"f"`
	P bool        `json:"p,omitempty"`
	V [][2]string `json:"v"`
}

// cursorFingerprint ties a cursor to its format, table and sort order.
func cursorFingerprint(table string, keys []SortKey) string {
	var b strings.Builder
	b.WriteString("v1\x00")
	b.WriteString(normTable(table))
	for _, k := range keys {
		fmt.Fprintf(&b, "\x00%s:%t", k.Column, k.Desc)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:8])
}

func (c *Cursors) mac(payload []byte) []byte {
	m := hmac.New(sha256.New, c.key)
	m.Write(payload)
	return m.Sum(nil)[:cursorMACSize]
}

// cursorValue is v with its type tag, for the cursor.
func cursorValue(v any) ([2]string, error) {
	switch x := v.(type) {
	case int:
		return [2]string{"i", strconv.FormatInt(int64(x), 10)}, nil
	case int8:
		return [2]string{"i", strconv.FormatInt(int64(x), 10)}, nil
	case int16:
		return [2]string{"i", strconv.FormatInt(int64(x), 10)}, nil
	case int32:
		return [2]string{"i", strconv.FormatInt(int64(x), 10)}, nil
	case int64:
		return [2]string{"i", strconv.FormatInt(x, 10)}, nil
	case uint:
		return cursorUint(uint64(x))
	case uint8:
		return cursorUint(uint64(x))
	case uint16:
		return cursorUint(uint64(x))
	case uint32:
		return cursorUint(uint64(x))
	case uint64:
		return cursorUint(x)
	case float32:
		return cursorFloat(float64(x))
	case float64:
		return cursorFloat(x)
	case string:
		// JSON would turn each invalid byte into U+FFFD, and the next page
		// would start from another position, so such a string keeps its
		// bytes under a tag of its own (#623).
		if !utf8.ValidString(x) {
			return [2]string{"x", base64.RawURLEncoding.EncodeToString([]byte(x))}, nil
		}
		return [2]string{"s", x}, nil
	case bool:
		return [2]string{"b", strconv.FormatBool(x)}, nil
	case time.Time:
		return [2]string{"t", x.UTC().Format(time.RFC3339Nano)}, nil
	case nil:
		return [2]string{}, errors.New("database: a cursor sort value is NULL: sort on NOT NULL columns")
	}
	return [2]string{}, fmt.Errorf("database: a cursor cannot hold a %T sort value", v)
}

// cursorUint refuses what database/sql does not send: above MaxInt64.
func cursorUint(u uint64) ([2]string, error) {
	if u > math.MaxInt64 {
		return [2]string{}, errors.New("database: a cursor sort value above MaxInt64")
	}
	return [2]string{"u", strconv.FormatUint(u, 10)}, nil
}

func cursorFloat(f float64) ([2]string, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return [2]string{}, errors.New("database: a cursor cannot hold NaN or an infinity")
	}
	return [2]string{"f", strconv.FormatFloat(f, 'g', -1, 64)}, nil
}

func parseCursorValue(t [2]string) (any, error) {
	switch t[0] {
	case "i":
		return strconv.ParseInt(t[1], 10, 64)
	case "u":
		u, err := strconv.ParseUint(t[1], 10, 64)
		if err == nil && u > math.MaxInt64 {
			err = errors.New("above MaxInt64")
		}
		return u, err
	case "f":
		f, err := strconv.ParseFloat(t[1], 64)
		if err == nil && (math.IsNaN(f) || math.IsInf(f, 0)) {
			err = errors.New("not finite")
		}
		return f, err
	case "s":
		return t[1], nil
	case "x":
		b, err := base64.RawURLEncoding.DecodeString(t[1])
		return string(b), err
	case "b":
		return strconv.ParseBool(t[1])
	case "t":
		return time.Parse(time.RFC3339Nano, t[1])
	}
	return nil, errors.New("unknown type")
}

func (c *Cursors) encode(s cursorState) string {
	j := cursorJSON{F: s.fingerprint, P: s.prev}
	for _, v := range s.values {
		t, err := cursorValue(v)
		if err != nil {
			return "" // checked by the caller before it encodes
		}
		j.V = append(j.V, t)
	}
	payload, _ := json.Marshal(j)
	return base64.RawURLEncoding.EncodeToString(append(payload, c.mac(payload)...))
}

// issue encodes s, or returns ErrCursorTooLong for a cursor decode would
// refuse: the next request would fail.
func (c *Cursors) issue(s cursorState) (string, error) {
	cursor := c.encode(s)
	if len(cursor) > maxCursorLen {
		return "", fmt.Errorf("%w: %d bytes, and a cursor is at most %d: sort on shorter columns", ErrCursorTooLong, len(cursor), maxCursorLen)
	}
	return cursor, nil
}

func (c *Cursors) decode(cursor, fingerprint string, n int) (cursorState, error) {
	if len(cursor) > maxCursorLen {
		return cursorState{}, ErrInvalidCursor
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || len(raw) <= cursorMACSize {
		return cursorState{}, ErrInvalidCursor
	}
	payload, sum := raw[:len(raw)-cursorMACSize], raw[len(raw)-cursorMACSize:]
	if !hmac.Equal(sum, c.mac(payload)) {
		return cursorState{}, ErrInvalidCursor
	}
	var j cursorJSON
	if err := json.Unmarshal(payload, &j); err != nil || j.F != fingerprint || len(j.V) != n {
		return cursorState{}, ErrInvalidCursor
	}
	s := cursorState{fingerprint: j.F, prev: j.P}
	for _, t := range j.V {
		v, err := parseCursorValue(t)
		if err != nil {
			return cursorState{}, ErrInvalidCursor
		}
		s.values = append(s.values, v)
	}
	return s, nil
}

// CursorPaginate is one page of qb's rows in the order of keys, after (or,
// for a Prev cursor, before) cursor; "" is the first page (#394):
//
//	page, err := database.CursorPaginate(ctx, cursors, qb().Table("posts"),
//	    r.URL.Query().Get("cursor"), 20,
//	    []database.SortKey{{Column: "published_at", Desc: true}, {Column: "id", Desc: true}},
//	    func(p Post) []any { return []any{p.PublishedAt, p.ID} })
//
// Unlike Paginate's offsets, a cursor is a position: rows inserted or
// deleted between two requests do not shift the pages, and a page deep in a
// large table costs what the first one does.
//
// The keys must end in a column that is unique for the listing, such as id,
// and be NOT NULL. values returns a row's values for them, in their order.
// qb keeps its own conditions, joins, Require and tenancy, and an OrWhere in
// it cannot widen the cursor's condition; it must not have an OrderBy, a
// Limit, an Offset or a Union, since the keys are the order and the page is
// the limit. qb is not changed.
func CursorPaginate[T any](ctx context.Context, c *Cursors, qb *QueryBuilder, cursor string, perPage int,
	keys []SortKey, values func(T) []any) (CursorPage[T], error) {
	var page CursorPage[T]
	switch {
	case c == nil:
		return page, errors.New("database: CursorPaginate needs Cursors, from NewCursors")
	case qb == nil:
		return page, ErrNoConnection
	case qb.err != nil:
		return page, qb.err
	case qb.table == "":
		return page, errors.New("database: CursorPaginate needs a builder with a Table")
	case len(qb.orderBy) > 0 || qb.limitCount > 0 || qb.offsetCount > 0 || qb.unionQuery != nil:
		return page, errors.New("database: CursorPaginate orders and limits the query itself: the builder cannot have OrderBy, Limit, Offset or Union")
	case len(keys) == 0:
		return page, errors.New("database: CursorPaginate needs sort keys, ending in a unique column")
	case perPage < 1 || perPage > MaxCursorPerPage:
		return page, fmt.Errorf("database: CursorPaginate takes 1 to %d rows a page, not %d", MaxCursorPerPage, perPage)
	case values == nil:
		return page, errors.New("database: CursorPaginate needs a values function")
	}
	cols := make(map[string]bool, len(keys))
	for _, k := range keys {
		if !isValidIdentifier(k.Column) {
			return page, fmt.Errorf("database: invalid column name in a cursor sort key: %q", k.Column)
		}
		if cols[strings.ToLower(k.Column)] {
			return page, fmt.Errorf("database: the cursor sort key %q is listed twice", k.Column)
		}
		cols[strings.ToLower(k.Column)] = true
	}
	fp := cursorFingerprint(qb.table, keys)

	var at cursorState
	if cursor != "" {
		var err error
		if at, err = c.decode(cursor, fp, len(keys)); err != nil {
			return page, err
		}
	}
	back := cursor != "" && at.prev

	q := qb.clone()
	for _, k := range keys {
		dir := "ASC"
		if k.Desc != back {
			dir = "DESC"
		}
		q.orderBy = append(q.orderBy, k.Column+" "+dir)
	}
	if cursor != "" {
		cond, params := keysetCondition(keys, at.values, back)
		q.requiredConds = append(q.requiredConds, whereCondition{raw: cond, params: params, logic: "AND"})
	}
	q.limitCount = perPage + 1

	rows, err := All[T](ctx, q)
	if err != nil {
		return page, err
	}
	more := len(rows) > perPage
	if more {
		rows = rows[:perPage]
	}
	if back {
		for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
			rows[i], rows[j] = rows[j], rows[i]
		}
	}
	page.Items = rows
	if len(rows) == 0 {
		return page, nil
	}

	cursorFor := func(r T, prev bool) (string, error) {
		vs := values(r)
		if len(vs) != len(keys) {
			return "", fmt.Errorf("database: the values function returned %d values for %d sort keys", len(vs), len(keys))
		}
		for _, v := range vs {
			if _, err := cursorValue(v); err != nil {
				return "", err
			}
		}
		return c.issue(cursorState{fingerprint: fp, prev: prev, values: vs})
	}
	// Forward, there is a next page when the extra row came, and a previous
	// one when this page came from a cursor. Back, the other way round.
	hasNext, hasPrev := more, cursor != ""
	if back {
		hasNext, hasPrev = true, more
	}
	if hasNext {
		if page.Next, err = cursorFor(rows[len(rows)-1], false); err != nil {
			return CursorPage[T]{}, err
		}
	}
	if hasPrev {
		if page.Prev, err = cursorFor(rows[0], true); err != nil {
			return CursorPage[T]{}, err
		}
	}
	// A first page with no other still checks values, so a mistake in it is
	// found on the first request, not the first one with two pages.
	if !hasNext && !hasPrev {
		if _, err := cursorFor(rows[0], false); err != nil {
			return CursorPage[T]{}, err
		}
	}
	return page, nil
}

// keysetCondition is "after vals in the order of keys", in parentheses of
// its own and expanded so that every database takes it and mixed directions
// work:
//
//	(a >= ? AND (a > ? OR (a = ? AND b > ?)))
//
// with < and <= for a descending key, and every comparison turned round when
// going back. The leading a >= ? gives a planner a range on the first key;
// one key is the one comparison.
func keysetCondition(keys []SortKey, vals []any, back bool) (string, []any) {
	op := func(k SortKey) string {
		if k.Desc != back {
			return "<"
		}
		return ">"
	}
	if len(keys) == 1 {
		return fmt.Sprintf("(%s %s ?)", keys[0].Column, op(keys[0])), []any{vals[0]}
	}
	var b strings.Builder
	var params []any
	fmt.Fprintf(&b, "(%s %s= ? AND ", keys[0].Column, op(keys[0]))
	params = append(params, vals[0])
	var expr func(i int)
	expr = func(i int) {
		k := keys[i]
		if i == len(keys)-1 {
			fmt.Fprintf(&b, "%s %s ?", k.Column, op(k))
			params = append(params, vals[i])
			return
		}
		fmt.Fprintf(&b, "(%s %s ? OR (%s = ? AND ", k.Column, op(k), k.Column)
		params = append(params, vals[i], vals[i])
		expr(i + 1)
		b.WriteString("))")
	}
	expr(0)
	b.WriteString(")")
	return b.String(), params
}
