package jsonstrict

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

// foldDuplicate reports whether any object in the first JSON value of body
// names two members that strings.EqualFold says are the same, which is how
// encoding/json matches a member to a struct field. It walks the value on
// its own, by recursion, and compares every pair, so it shares nothing with
// RejectDuplicateKeys but the tokenizer. ok is false for a body it cannot
// read as a JSON value.
func foldDuplicate(body []byte) (dup, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	var value func() (bool, error)
	value = func() (bool, error) {
		tok, err := dec.Token()
		if err != nil {
			return false, err
		}
		d, isDelim := tok.(json.Delim)
		if !isDelim {
			return false, nil
		}
		found := false
		if d == '[' {
			for dec.More() {
				dup, err := value()
				if err != nil {
					return false, err
				}
				found = found || dup
			}
			_, err := dec.Token()
			return found, err
		}
		var names []string
		for dec.More() {
			tok, err := dec.Token()
			if err != nil {
				return false, err
			}
			name, _ := tok.(string)
			for _, seen := range names {
				if strings.EqualFold(seen, name) {
					found = true
				}
			}
			names = append(names, name)
			dup, err := value()
			if err != nil {
				return false, err
			}
			found = found || dup
		}
		_, err = dec.Token()
		return found, err
	}
	dup, err := value()
	return dup, err == nil
}

// DecodeRequest, whatever the body, decodes exactly one JSON value or fails,
// and it never lets through a value whose objects name a member twice under
// case folding: two components that resolve such a body differently disagree
// about what the request said (#181). It also reads no more than its limit.
func FuzzDecodeRequest(f *testing.F) {
	for _, seed := range []string{
		`{"role":"user"}`,
		`{"role":"user","role":"admin"}`,
		`{"role":"user","ROLE":"admin"}`,
		`{"k":1,"\u212a":2}`,
		`{"s":1,"\u017f":2}`,
		`{"a":{"b":1,"B":2}}`,
		`{"a":{},"b":1,"b":2}`,
		`{"a":[1,[2]],"B":1,"b":2}`,
		`[{"a":1},{"a":2}]`,
		`{"a":[{"x":1,"X":1}]}`,
		`{"role":"role"}`,
		`{"a":1} {"a":2}`,
		`{"a":1}garbage`,
		`0{"X":0,"X"00`,
		`{"a":"\xff","\xfe":1}`,
		`{"a":1,"a"`,
		`"just a string"`,
		``,
	} {
		f.Add([]byte(seed))
	}
	const limit = 1 << 12
	f.Fuzz(func(t *testing.T, body []byte) {
		r := httptest.NewRequest("POST", "/", bytes.NewReader(body))
		var dst any
		err := DecodeRequest(r, &dst, limit)
		if len(body) > limit {
			if err == nil {
				t.Fatalf("a %d-byte body decoded with a %d-byte limit", len(body), limit)
			}
			return
		}
		if err != nil {
			// A body of more than one value is refused anyway, whichever of
			// them holds the duplicate.
			if errors.Is(err, ErrDuplicateKey) && json.Valid(body) {
				if dup, ok := foldDuplicate(body); ok && !dup {
					t.Fatalf("%q refused as a duplicate, but no object names a member twice", body)
				}
			}
			return
		}
		if dup, ok := foldDuplicate(body); !ok {
			t.Fatalf("%q decoded, but it is not one JSON value", body)
		} else if dup {
			t.Fatalf("%q decoded, but an object in it names a member twice", body)
		}
		if err := json.Unmarshal(body, new(any)); err != nil {
			t.Fatalf("%q decoded here, but encoding/json refuses it: %v", body, err)
		}
	})
}
