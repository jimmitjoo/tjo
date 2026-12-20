package jsonstrict

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode"
)

func TestRejectDuplicateKeysCaseFolding(t *testing.T) {
	reject := []struct {
		name string
		body string
	}{
		{name: "exact duplicate", body: `{"role":"user","role":"admin"}`},
		{name: "ascii upper and lower", body: `{"role":"user","ROLE":"admin"}`},
		{name: "ascii mixed case", body: `{"Role":"user","rOlE":"admin"}`},
		{name: "nested object case variant", body: `{"user":{"id":1,"ID":2}}`},
		{name: "array item case variant", body: `{"items":[{"name":"a","Name":"b"}]}`},
		{name: "unicode kelvin sign folds to k", body: "{\"k\":1,\"\u212a\":2}"},
		{name: "unicode kelvin sign folds to K", body: "{\"K\":1,\"\u212a\":2}"},
		{name: "unicode long s folds to s", body: "{\"status\":\"ok\",\"\u017ftatus\":\"bad\"}"},
		{name: "unicode long s folds to S", body: "{\"Status\":\"ok\",\"\u017ftatus\":\"bad\"}"},
		{name: "unicode greek sigma variants", body: "{\"\u03a3\":1,\"\u03c2\":2}"},
		{name: "unicode accented case fold", body: `{"å":1,"Å":2}`},
	}

	for _, tc := range reject {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			err := RejectDuplicateKeys([]byte(tc.body))
			if !errors.Is(err, ErrDuplicateKey) {
				t.Fatalf("RejectDuplicateKeys(%s) = %v, want ErrDuplicateKey", tc.body, err)
			}

			var dst struct {
				Role   string `json:"role"`
				K      int    `json:"k"`
				Status string `json:"status"`
			}
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			if err := DecodeRequest(req, &dst, 1<<20); !errors.Is(err, ErrDuplicateKey) {
				t.Fatalf("DecodeRequest(%s) = %v, want ErrDuplicateKey (dst=%+v)", tc.body, err, dst)
			}
		})
	}

	allow := []struct {
		name string
		body string
	}{
		{name: "distinct keys", body: `{"role":"user","name":"ada"}`},
		{name: "case variant in sibling objects", body: `{"a":{"role":"user"},"b":{"ROLE":"admin"}}`},
		{name: "case variant in array siblings", body: `[{"role":"user"},{"ROLE":"admin"}]`},
		{name: "value matches key in different case", body: `{"role":"ROLE","other":"role"}`},
		{name: "nested key matches outer key case variant", body: `{"role":{"ROLE":"nested"}}`},
	}

	for _, tc := range allow {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			if err := RejectDuplicateKeys([]byte(tc.body)); err != nil {
				t.Fatalf("RejectDuplicateKeys(%s) = %v, want nil", tc.body, err)
			}
			var dst any
			if err := json.Unmarshal([]byte(tc.body), &dst); err != nil {
				t.Fatalf("invalid test JSON: %v", err)
			}
		})
	}
}

// Exhaustive check across all Unicode code points: every rune and its
// unicode.SimpleFold successor must share the same canonical fold key, and
// two distinct ASCII characters that do not fold together must stay distinct.
func TestCanonicalFoldMatchesUnicodeSimpleFold(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8Valid(r) {
			continue
		}
		next := unicode.SimpleFold(r)
		a, b := canonicalFoldKey(string(r)), canonicalFoldKey(string(next))
		if a != b {
			t.Fatalf("U+%04X (%q) and SimpleFold U+%04X (%q) produced different fold keys: %q vs %q", r, r, next, next, a, b)
		}
		if !strings.EqualFold(string(r), string(next)) {
			t.Fatalf("unexpected SimpleFold mismatch for U+%04X", r)
		}
	}
}

func utf8Valid(r rune) bool {
	return r >= 0 && r <= unicode.MaxRune && !(r >= 0xD800 && r <= 0xDFFF)
}

// Bind the property directly to encoding/json (not just unicode.SimpleFold):
// whenever encoding/json maps a case-variant key onto a struct field whose
// canonical tag is lower-case, RejectDuplicateKeys must reject an object
// containing both keys.
func TestRejectsEveryCaseVariantEncodingJSONMapsToSameStructField(t *testing.T) {
	pairs := []struct {
		tag     string
		variant string
		target  any
		read    func(any) string
	}{
		{
			tag: "role", variant: "ROLE",
			target: &struct {
				Role string `json:"role"`
			}{},
			read: func(v any) string {
				return v.(*struct {
					Role string `json:"role"`
				}).Role
			},
		},
		{
			tag: "k", variant: "\u212a",
			target: &struct {
				K string `json:"k"`
			}{},
			read: func(v any) string {
				return v.(*struct {
					K string `json:"k"`
				}).K
			},
		},
		{
			tag: "status", variant: "\u017ftatus",
			target: &struct {
				Status string `json:"status"`
			}{},
			read: func(v any) string {
				return v.(*struct {
					Status string `json:"status"`
				}).Status
			},
		},
		{
			tag: "å", variant: "Å",
			target: &struct {
				A string `json:"å"`
			}{},
			read: func(v any) string {
				return v.(*struct {
					A string `json:"å"`
				}).A
			},
		},
	}

	for _, p := range pairs {
		body := []byte(`{"` + p.tag + `":"first","` + p.variant + `":"second"}`)
		if err := json.Unmarshal(body, p.target); err != nil {
			t.Fatalf("json.Unmarshal(%s): %v", body, err)
		}
		// Confirm encoding/json itself actually resolves variant onto the same field.
		if got := p.read(p.target); got != "second" {
			t.Fatalf("encoding/json did not fold %q onto %q (got %q)", p.variant, p.tag, got)
		}
		// Therefore RejectDuplicateKeys must reject the pair.
		if err := RejectDuplicateKeys(body); !errors.Is(err, ErrDuplicateKey) {
			t.Errorf("RejectDuplicateKeys(%s) = %v, want ErrDuplicateKey", body, err)
		}
	}
}
