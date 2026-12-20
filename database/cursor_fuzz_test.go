package database

import (
	"encoding/base64"
	"math"
	"slices"
	"strings"
	"testing"
)

// A cursor is a query parameter, the client's to send. Whatever it is,
// decode takes only a cursor that encode issued for the same listing, and
// a position encode issued comes back exactly as it went in (#181).
func FuzzCursorDecode(f *testing.F) {
	key := []byte("0123456789abcdef0123456789abcdef")
	c, err := NewCursors(key)
	if err != nil {
		f.Fatal(err)
	}
	other, err := NewCursors([]byte("fedcba9876543210fedcba9876543210"))
	if err != nil {
		f.Fatal(err)
	}
	listing := cursorFingerprint("posts", []SortKey{{Column: "published_at", Desc: true}, {Column: "id", Desc: true}})
	elsewhere := cursorFingerprint("users", []SortKey{{Column: "published_at", Desc: true}, {Column: "id", Desc: true}})

	// The payloads issued for the listing.
	issued := map[string]bool{}
	payload := func(cursor string) string {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || len(raw) <= cursorMACSize {
			return ""
		}
		return string(raw[:len(raw)-cursorMACSize])
	}
	for _, s := range []cursorState{
		{fingerprint: listing, values: []any{"2026-12-20", int64(7)}},
		{fingerprint: listing, prev: true, values: []any{"2026-12-20", int64(7)}},
		{fingerprint: listing, values: []any{"", int64(math.MinInt64)}},
	} {
		cursor := c.encode(s)
		issued[payload(cursor)] = true
		f.Add(cursor, int64(7), "ada", 1.5, true)
	}
	f.Add(c.encode(cursorState{fingerprint: elsewhere, values: []any{"x", int64(1)}}), int64(0), "", 0.0, false)
	f.Add(other.encode(cursorState{fingerprint: listing, values: []any{"x", int64(1)}}), int64(-1), "\xff", math.Copysign(0, -1), false)
	f.Add(c.encode(cursorState{fingerprint: listing, values: []any{"x"}}), int64(math.MaxInt64), "ü", math.SmallestNonzeroFloat64, true)
	f.Add("", int64(0), "", 0.0, false)
	f.Add("not base64!", int64(0), "", 0.0, false)
	f.Add("0", int64(1), strings.Repeat("\x11", 1400), 4.5, true)

	f.Fuzz(func(t *testing.T, cursor string, i int64, s string, fl float64, b bool) {
		// A position goes in and comes back as it was. CursorPaginate issues
		// no cursor longer than maxCursorLen, and returns an error instead.
		values := []any{i, s, fl, b}
		if enc := c.encode(cursorState{fingerprint: listing, prev: b, values: values}); enc != "" && len(enc) <= maxCursorLen {
			got, err := c.decode(enc, listing, len(values))
			if err != nil {
				t.Fatalf("a cursor for %v does not decode: %v", values, err)
			}
			if got.prev != b || !slices.Equal(got.values, values) {
				t.Fatalf("a cursor for %v (prev %t) decodes as %v (prev %t)", values, b, got.values, got.prev)
			}
		}

		// A cursor of any shape is one issued for this listing, or refused.
		got, err := c.decode(cursor, listing, 2)
		if err != nil {
			if err != ErrInvalidCursor {
				t.Fatalf("decode(%q) = %v, want ErrInvalidCursor", cursor, err)
			}
			return
		}
		if !issued[payload(cursor)] {
			t.Fatalf("decode(%q) = %v, a cursor that was never issued for this listing", cursor, got.values)
		}
	})
}
