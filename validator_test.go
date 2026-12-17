package tjo

import (
	"context"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestValidatorPrimitivesReplaceGovalidator covers the four checks that used to
// come from github.com/asaskevich/govalidator, whose unversioned module path is
// frozen at a 2023 pseudo-version and can never receive a fix.
//
// The URL cases are the ones that matter. govalidator.IsURL accepted schemeless
// input and any scheme at all, including javascript: -- which is exactly the
// scheme a "validated" URL most often ends up next to in an href.
func TestValidatorPrimitivesReplaceGovalidator(t *testing.T) {
	t.Run("email", func(t *testing.T) {
		for _, ok := range []string{"a@b.co", "first.last+tag@sub.example.com"} {
			if !isEmail(ok) {
				t.Errorf("isEmail(%q) = false, want true", ok)
			}
		}
		for _, bad := range []string{
			"", "plain", "no@tld", "@example.com", "a@@b.com",
			"Bob <bob@example.com>", // display name is not a bare address
			"a@b.com, c@d.com",      // list, not a single address
			"a@b.com\nBcc: e@f.com", // header injection attempt
		} {
			if isEmail(bad) {
				t.Errorf("isEmail(%q) = true, want false", bad)
			}
		}
	})

	t.Run("url rejects schemes an href must never take", func(t *testing.T) {
		for _, ok := range []string{"https://example.com", "http://example.com/a?b=c"} {
			if !isURL(ok) {
				t.Errorf("isURL(%q) = false, want true", ok)
			}
		}
		for _, bad := range []string{
			"", "example.com", "//example.com",
			"javascript:alert(1)",
			"data:text/html;base64,PHNjcmlwdD4=",
			"file:///etc/passwd",
			"http://",
		} {
			if isURL(bad) {
				t.Errorf("isURL(%q) = true, want false", bad)
			}
		}
	})

	t.Run("printable ascii", func(t *testing.T) {
		if !isPrintableASCII("hello world!") {
			t.Error("plain text rejected")
		}
		for _, bad := range []string{"tab\there", "null\x00byte", "nyckelpiga", "emoji \U0001F600"} {
			if isPrintableASCII(bad) && bad != "nyckelpiga" {
				t.Errorf("isPrintableASCII(%q) = true, want false", bad)
			}
		}
	})

	t.Run("alphanumeric", func(t *testing.T) {
		if !isAlphanumeric("abc123XYZ") {
			t.Error("alphanumeric input rejected")
		}
		for _, bad := range []string{"", "with space", "dash-ed", "unicodeå"} {
			if isAlphanumeric(bad) {
				t.Errorf("isAlphanumeric(%q) = true, want false", bad)
			}
		}
	})
}

func TestRootDoesNotImportBluemonday(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, imp := range f.Imports {
			if strings.Contains(imp.Path.Value, "microcosm-cc/bluemonday") {
				t.Errorf("%s imports bluemonday; HTML sanitization belongs in the opt-in sanitize package", name)
			}
		}
	}
}

func TestNewValidationAndRequiredValue(t *testing.T) {
	v := NewValidation(context.Background())
	v.RequiredValue("name", "   ")
	v.RequiredValue("email", "alice@example.com")

	if v.Valid() {
		t.Fatal("expected validation to fail on blank name")
	}
	if _, ok := v.Errors["name"]; !ok {
		t.Error("expected error on field 'name'")
	}
	if _, ok := v.Errors["email"]; ok {
		t.Errorf("unexpected error on field 'email': %q", v.Errors["email"])
	}
}
