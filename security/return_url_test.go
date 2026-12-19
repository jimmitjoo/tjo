package security

import (
	"errors"
	"net/url"
	"testing"
)

func TestResolveReturnURL(t *testing.T) {
	base, err := url.Parse("https://app.example.com")
	if err != nil {
		t.Fatal(err)
	}
	baseWithPath, err := url.Parse("https://app.example.com/sub/dir?old=1#frag")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("valid same-origin paths", func(t *testing.T) {
		tests := []struct {
			name string
			base *url.URL
			raw  string
			want string
		}{
			{
				name: "empty raw with base",
				base: base,
				raw:  "",
				want: "",
			},
			{
				name: "empty raw with nil base",
				base: nil,
				raw:  "",
				want: "",
			},
			{
				name: "root path",
				base: base,
				raw:  "/",
				want: "https://app.example.com/",
			},
			{
				name: "simple path",
				base: base,
				raw:  "/team/acme/billing",
				want: "https://app.example.com/team/acme/billing",
			},
			{
				name: "path with query and fragment",
				base: base,
				raw:  "/team/acme/billing?paid=1&next=%2Fdashboard#receipt",
				want: "https://app.example.com/team/acme/billing?paid=1&next=%2Fdashboard#receipt",
			},
			{
				name: "base with path is replaced by rooted path",
				base: baseWithPath,
				raw:  "/orders/abc123?ok=1",
				want: "https://app.example.com/orders/abc123?ok=1",
			},
			{
				name: "at sign in path stays on same origin",
				base: base,
				raw:  "/@alice/profile",
				want: "https://app.example.com/@alice/profile",
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, err := ResolveReturnURL(tt.base, tt.raw)
				if err != nil {
					t.Fatalf("ResolveReturnURL(%v, %q) unexpected error: %v", tt.base, tt.raw, err)
				}
				if got != tt.want {
					t.Errorf("ResolveReturnURL(%v, %q) = %q, want %q", tt.base, tt.raw, got, tt.want)
				}
			})
		}
	})

	t.Run("rejected open-redirect and parser-bypass payloads", func(t *testing.T) {
		// Includes the #234 bypasses and WHATWG/proxy path-normalization vectors.
		rejected := []struct {
			name string
			raw  string
		}{
			{name: "https external", raw: "https://evil.example/steal"},
			{name: "http external", raw: "http://evil.example/steal"},
			{name: "same host absolute", raw: "https://app.example.com/billing"},
			{name: "schemeless opaque", raw: "https:evil.example"},
			{name: "javascript scheme", raw: "javascript:alert(1)"},
			{name: "data scheme", raw: "data:text/html,<script>alert(1)</script>"},
			{name: "protocol relative", raw: "//evil.example"},
			{name: "protocol relative with path", raw: "//evil.example/billing"},
			{name: "triple slash", raw: "///evil.example"},
			{name: "leading slash backslash (#234)", raw: `/\evil.example`},
			{name: "leading slash tab slash (#234)", raw: "/\t/evil.example"},
			{name: "leading slash newline slash", raw: "/\n/evil.example"},
			{name: "leading slash cr slash", raw: "/\r/evil.example"},
			{name: "backslash in middle", raw: `/billing\evil.example`},
			{name: "slash backslash slash (#234)", raw: `/\/evil.example`},
			{name: "encoded backslash uppercase", raw: `/%5Cevil.example`},
			{name: "encoded backslash lowercase", raw: `/%5cevil.example`},
			{name: "encoded slash uppercase", raw: `/%2Fevil.example`},
			{name: "encoded slash lowercase", raw: `/%2fevil.example`},
			{name: "encoded slash in subpath", raw: `/billing/%2f/evil`},
			{name: "encoded double slash no leading slash", raw: `%2F%2Fevil.example`},
			{name: "encoded tab in path", raw: `/%09/evil.example`},
			{name: "encoded crlf in path", raw: `/billing%0d%0aSet-Cookie:a=b`},
			{name: "del control char", raw: "/billing\x7f"},
			{name: "null byte", raw: "/billing\x00"},
			{name: "relative without leading slash", raw: "evil.example/billing"},
			{name: "dot relative", raw: "./billing"},
			{name: "whitespace only", raw: "   "},
			{name: "leading space before slash", raw: " /billing"},
			{name: "invalid percent escape", raw: "/%zz"},
			{name: "crlf in query", raw: "/billing?a=1\r\nX-Test: 1"},
		}

		for _, tt := range rejected {
			t.Run(tt.name, func(t *testing.T) {
				got, err := ResolveReturnURL(base, tt.raw)
				if err == nil {
					t.Fatalf("ResolveReturnURL(base, %q) = %q, want error", tt.raw, got)
				}
				if !errors.Is(err, ErrInvalidReturnURL) {
					t.Errorf("ResolveReturnURL(base, %q) error = %v, want ErrInvalidReturnURL", tt.raw, err)
				}
			})
		}
	})

	t.Run("invalid base URLs", func(t *testing.T) {
		badBases := []*url.URL{
			nil,
			{Scheme: "ftp", Host: "app.example.com"},
			{Scheme: "javascript", Opaque: "alert(1)"},
			{Scheme: "https", Host: ""},
			{Scheme: "", Host: "app.example.com"},
			{Scheme: "https", Host: "app.example.com", User: url.User("alice")},
		}
		for _, b := range badBases {
			got, err := ResolveReturnURL(b, "/billing")
			if err == nil {
				t.Errorf("ResolveReturnURL(%v, /billing) = %q, want error", b, got)
			}
			if !errors.Is(err, ErrInvalidReturnURL) {
				t.Errorf("ResolveReturnURL(%v, /billing) error = %v, want ErrInvalidReturnURL", b, err)
			}
		}
	})
}
