package validate

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

type signup struct {
	Email    string   `form:"email" validate:"required,email,max=254"`
	Name     string   `json:"name" validate:"required,min=2,max=5"`
	Password string   `form:"password" validate:"required,min=8"`
	Confirm  string   `form:"password_confirmation" validate:"same=password"`
	Plan     string   `form:"plan" validate:"in=free|pro"`
	Age      *int     `form:"age" validate:"required,min=18,max=130"`
	Tags     []string `form:"tags" validate:"max=2"`
	Company  string   `form:"company" validate:"required_if=plan:pro"`
	VAT      string   `form:"vat" validate:"required_with=company"`
	Site     string   `form:"site" validate:"url"`
	Born     string   `form:"born" validate:"date"`
	Terms    bool     `form:"terms" validate:"accepted"`
	Ignored  string
}

func valid() signup {
	age := 30
	return signup{
		Email: "a@example.com", Name: "Åsa", Password: "longenough", Confirm: "longenough",
		Plan: "free", Age: &age, Terms: true,
	}
}

func check(t *testing.T, s signup) Errors {
	t.Helper()
	return errorsOf(t, New().Struct(context.Background(), &s))
}

// errorsOf fails the test on an error that is not Errors.
func errorsOf(t *testing.T, err error) Errors {
	t.Helper()
	if err == nil {
		return nil
	}
	errs, ok := err.(Errors)
	if !ok {
		t.Fatalf("not a validation error: %v", err)
	}
	return errs
}

func TestAValidStructHasNoErrors(t *testing.T) {
	if errs := check(t, valid()); errs != nil {
		t.Fatalf("errors on a valid struct: %v", errs)
	}
}

// Each case breaks one rule on an otherwise valid struct and expects an error
// on exactly that field, keyed by the name the client sent (form or json tag).
func TestEachRuleReportsItsField(t *testing.T) {
	cases := []struct {
		name  string
		field string
		edit  func(*signup)
	}{
		{"required, blank after trimming", "email", func(s *signup) { s.Email = "   " }},
		{"email", "email", func(s *signup) { s.Email = "not-an-email" }},
		{"max counts runes, not bytes", "name", func(s *signup) { s.Name = "ÅÄÖåäö" }},
		{"min on a string", "password", func(s *signup) { s.Password, s.Confirm = "short", "short" }},
		{"same", "password_confirmation", func(s *signup) { s.Confirm = "different" }},
		{"in", "plan", func(s *signup) { s.Plan = "enterprise" }},
		{"required on a nil pointer", "age", func(s *signup) { s.Age = nil }},
		{"min on a number", "age", func(s *signup) { n := 17; s.Age = &n }},
		{"max on a number", "age", func(s *signup) { n := 131; s.Age = &n }},
		{"max on a slice", "tags", func(s *signup) { s.Tags = []string{"a", "b", "c"} }},
		{"required_if", "company", func(s *signup) { s.Plan = "pro" }},
		{"required_with", "vat", func(s *signup) { s.Company = "Acme" }},
		{"url", "site", func(s *signup) { s.Site = "javascript:alert(1)" }},
		{"date", "born", func(s *signup) { s.Born = "18/12/2026" }},
		{"accepted", "terms", func(s *signup) { s.Terms = false }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := valid()
			c.edit(&s)
			errs := check(t, s)
			if len(errs) != 1 || errs[c.field] == "" {
				t.Fatalf("errors = %v, want exactly one on %q", errs, c.field)
			}
		})
	}
}

// A pointer that is set to zero is present: required means "was given", and a
// pointer is how a struct says that 0 is a real answer.
func TestRequiredAcceptsAZeroBehindAPointer(t *testing.T) {
	type in struct {
		Quantity *int `form:"quantity" validate:"required"`
	}
	zero := 0
	if errs := errorsOf(t, New().Struct(context.Background(), &in{Quantity: &zero})); errs != nil {
		t.Fatalf("errors = %v", errs)
	}
}

// Empty optional fields are not checked by format rules: an empty site is not
// an invalid URL, it is no URL.
func TestFormatRulesSkipEmptyOptionalFields(t *testing.T) {
	s := valid()
	s.Site, s.Born, s.Plan = "", "", ""
	if errs := check(t, s); errs != nil {
		t.Fatalf("errors = %v", errs)
	}
}

func TestMessagesCarryTheirArguments(t *testing.T) {
	s := valid()
	s.Password, s.Confirm = "short", "short"
	if got := check(t, s)["password"]; !strings.Contains(got, "8") {
		t.Fatalf("message %q does not name the minimum", got)
	}
}

func TestATagThatDoesNotParseIsReportedNotIgnored(t *testing.T) {
	type bad struct {
		A string `validate:"max=lots"`
	}
	defer func() {
		if recover() == nil {
			t.Fatal("a malformed rule was silently accepted")
		}
	}()
	New().Struct(context.Background(), &bad{})
}

func TestParseExposesTheRulesForOtherPackages(t *testing.T) {
	rules, err := Parse("required,max=10,in=a|b")
	if err != nil {
		t.Fatal(err)
	}
	want := []Rule{{Name: "required"}, {Name: "max", Arg: "10"}, {Name: "in", Arg: "a|b"}}
	if len(rules) != len(want) {
		t.Fatalf("rules = %v", rules)
	}
	for i := range want {
		if rules[i] != want[i] {
			t.Fatalf("rules[%d] = %v, want %v", i, rules[i], want[i])
		}
	}
	if _, err := Parse("min=many"); err == nil {
		t.Fatal("a non-numeric min parsed")
	}
}

// Parse cannot know a Validator's custom rules, so an unknown name is caught
// when a Validator without it meets the tag.
func TestAnUnknownRuleFailsLoudly(t *testing.T) {
	type in struct {
		A string `validate:"nosuchrule"`
	}
	defer func() {
		if recover() == nil {
			t.Fatal("an unknown rule was silently skipped")
		}
	}()
	New().Struct(context.Background(), &in{A: "x"})
}

func TestCustomRules(t *testing.T) {
	v := New(WithRule("even", func(_ context.Context, f Field) (string, []any, bool) {
		n, _ := f.Value.Interface().(int)
		return "validation.even", nil, n%2 == 0
	}))
	type in struct {
		N int `form:"n" validate:"even"`
	}
	if errs := errorsOf(t, v.Struct(context.Background(), &in{N: 3})); errs["n"] == "" {
		t.Fatalf("errors = %v", errs)
	}
	if errs := errorsOf(t, v.Struct(context.Background(), &in{N: 4})); errs != nil {
		t.Fatalf("errors = %v", errs)
	}
}

func openSQLite(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE users (id INTEGER PRIMARY KEY, email TEXT); INSERT INTO users (id, email) VALUES (1, 'taken@example.com')`); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestUniqueAndExists(t *testing.T) {
	v := New(WithDB(openSQLite(t), "sqlite"))
	ctx := context.Background()

	type register struct {
		Email string `form:"email" validate:"unique=users.email"`
	}
	if errs := errorsOf(t, v.Struct(ctx, &register{Email: "taken@example.com"})); errs["email"] == "" {
		t.Fatalf("a taken email passed: %v", errs)
	}
	if errs := errorsOf(t, v.Struct(ctx, &register{Email: "free@example.com"})); errs != nil {
		t.Fatalf("a free email failed: %v", errs)
	}

	// Updating your own row must not collide with itself.
	type update struct {
		ID    int    `form:"id"`
		Email string `form:"email" validate:"unique=users.email:ID"`
	}
	if errs := errorsOf(t, v.Struct(ctx, &update{ID: 1, Email: "taken@example.com"})); errs != nil {
		t.Fatalf("the row's own value collided with itself: %v", errs)
	}
	if errs := errorsOf(t, v.Struct(ctx, &update{ID: 2, Email: "taken@example.com"})); errs["email"] == "" {
		t.Fatalf("another row's value passed: %v", errs)
	}

	type ref struct {
		UserID int `form:"user_id" validate:"exists=users.id"`
	}
	if errs := errorsOf(t, v.Struct(ctx, &ref{UserID: 1})); errs != nil {
		t.Fatalf("an existing id failed: %v", errs)
	}
	if errs := errorsOf(t, v.Struct(ctx, &ref{UserID: 9})); errs["user_id"] == "" {
		t.Fatalf("a missing id passed: %v", errs)
	}
}

// Table and column names come from struct tags, not from users, but they are
// written into SQL, so anything that is not a plain identifier is refused.
func TestDatabaseRulesRefuseNonIdentifiers(t *testing.T) {
	if _, err := Parse("unique=users.email;DROP TABLE users"); err == nil {
		t.Fatal("an injected identifier parsed")
	}
	if _, err := Parse("exists=users"); err == nil {
		t.Fatal("exists without a column parsed")
	}
}

func TestDatabaseRulesWithoutADatabaseFailLoudly(t *testing.T) {
	type in struct {
		Email string `validate:"unique=users.email"`
	}
	defer func() {
		if recover() == nil {
			t.Fatal("unique without WithDB was silently skipped")
		}
	}()
	New().Struct(context.Background(), &in{Email: "x"})
}

func TestDateRuleUsesISOFormat(t *testing.T) {
	type in struct {
		D string `validate:"date"`
	}
	if errs := errorsOf(t, New().Struct(context.Background(), &in{D: time.Now().Format("2006-01-02")})); errs != nil {
		t.Fatalf("errors = %v", errs)
	}
}

// A database that cannot answer is an error, not "already taken".
func TestADatabaseErrorIsNotAValidationResult(t *testing.T) {
	db := openSQLite(t)
	v := New(WithDB(db, "sqlite"))
	db.Close()
	type in struct {
		Email string `validate:"unique=users.email"`
	}
	err := v.Struct(context.Background(), &in{Email: "x@example.com"})
	if err == nil {
		t.Fatal("no error from a closed database")
	}
	if _, isValidation := err.(Errors); isValidation {
		t.Fatalf("a database failure was reported as a validation error: %v", err)
	}
}

// A misspelt ignore field (the form name instead of the Go name) would drop the
// "AND id <> ?" and make every update collide with its own row, so it fails
// loudly like same and required_if do.
func TestUniqueWithAnUnknownIgnoreFieldFailsLoudly(t *testing.T) {
	v := New(WithDB(openSQLite(t), "sqlite"))
	type in struct {
		ID    int
		Email string `validate:"unique=users.email:Id"`
	}
	defer func() {
		if recover() == nil {
			t.Fatal("an unknown ignore field was silently skipped")
		}
	}()
	v.Struct(context.Background(), &in{ID: 1, Email: "taken@example.com"})
}

// 0 is a number, not a missing one: min=1 refuses it on a plain int.
func TestMinRefusesZeroOnAPlainNumber(t *testing.T) {
	type in struct {
		Quantity int `form:"quantity" validate:"min=1"`
	}
	if errs := errorsOf(t, New().Struct(context.Background(), &in{})); errs["quantity"] == "" {
		t.Fatalf("errors = %v", errs)
	}
}

func TestBuiltinReturnsSortedKnownRules(t *testing.T) {
	got := Builtin()
	if len(got) != len(builtin) {
		t.Fatalf("Builtin() returned %d rules, want %d", len(got), len(builtin))
	}
	for i, name := range got {
		if _, ok := builtin[name]; !ok {
			t.Errorf("Builtin() returned unknown rule %q", name)
		}
		if i > 0 && got[i-1] >= name {
			t.Errorf("Builtin() not strictly sorted at %d: %q >= %q", i, got[i-1], name)
		}
	}
}
