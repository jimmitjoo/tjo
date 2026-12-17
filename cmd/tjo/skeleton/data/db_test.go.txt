package data

import "testing"

// The dialect comes from the framework's resolved DATABASE_TYPE. PostgreSQL
// rejects ? outright, so a model that built ? there would fail every query.
func TestNewDBPicksThePlaceholderSyntax(t *testing.T) {
	for dbType, want := range map[string]string{
		"postgres": "SELECT * FROM users WHERE id = $1",
		"pgx":      "SELECT * FROM users WHERE id = $1",
		"mysql":    "SELECT * FROM users WHERE id = ?",
		"sqlite":   "SELECT * FROM users WHERE id = ?",
	} {
		got, _, err := NewDB(nil, dbType).Table("users").Where("id", "=", 1).ToSQL()
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s: got %q, want %q", dbType, got, want)
		}
	}
}
