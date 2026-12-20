package database

import (
	"context"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
)

// Without ANSI_QUOTES (the default), MySQL and MariaDB read "name" as a string
// literal rather than a column, so Where("\"name\"", "=", "name") matches every
// row. Backticks are a syntax error on PostgreSQL, and quoted identifiers also
// let '?' slip through to PostgreSQL rebinding (#376).
func TestQuotedIdentifiersRejectedAcrossEngines(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		dialect := DialectQuestion
		if e.Driver == "pgx" {
			dialect = DialectDollar
		}
		ctx := context.Background()

		if _, err := db.ExecContext(ctx, `CREATE TABLE tjo_qb_quote (id INT PRIMARY KEY, name VARCHAR(50) NOT NULL)`); err != nil {
			t.Fatalf("create table: %v", err)
		}
		for i, name := range []string{"alice", "bob"} {
			if _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_quote").
				Insert(ctx, map[string]any{"id": i + 1, "name": name}); err != nil {
				t.Fatalf("seed row %d: %v", i+1, err)
			}
		}

		t.Run("double-quoted column in Where", func(t *testing.T) {
			n, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_quote").
				Where(`"name"`, "=", "name").Count(ctx)
			if err == nil {
				t.Fatalf(`Where("\"name\"", "=", "name") returned count=%d, err=nil; want error`, n)
			}
		})

		t.Run("backtick-quoted column in Where", func(t *testing.T) {
			n, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_quote").
				Where("`name`", "=", "alice").Count(ctx)
			if err == nil {
				t.Fatalf("Where(\"`name`\", \"=\", \"alice\") returned count=%d, err=nil; want error", n)
			}
		})

		t.Run("quoted column with question mark", func(t *testing.T) {
			for _, col := range []string{`"a?b"`, "`a?b`"} {
				q, _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_quote").
					Where(col, "=", "x").ToSQL()
				if err == nil {
					t.Fatalf("Where(%q) returned query %q, err=nil; want error", col, q)
				}
			}
		})

		t.Run("plain column matches only target row", func(t *testing.T) {
			n, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_quote").
				Where("name", "=", "alice").Count(ctx)
			if err != nil || n != 1 {
				t.Fatalf("Where(\"name\", \"=\", \"alice\") = %d, %v; want 1, nil", n, err)
			}
		})
	})
}

func TestIsValidIdentifierRejectsQuotedAndQuestionMark(t *testing.T) {
	invalid := []string{
		"",
		`"name"`,
		"`name`",
		`"a?b"`,
		"`a?b`",
		`a?b`,
		`""`,
		"``",
		`"users"."id"`,
		"`users`.`id`",
		`users."id"`,
		"users.`id`",
		`123col`,
		`name; DROP TABLE users`,
		`users.id.extra`,
	}
	for _, id := range invalid {
		if isValidIdentifier(id) {
			t.Errorf("isValidIdentifier(%q) = true, want false", id)
		}
		if q, _, err := NewQueryBuilder(nil).WithDialect(DialectDollar).Table("users").Where(id, "=", 1).ToSQL(); err == nil {
			t.Errorf("Where(%q) succeeded with SQL %q, want error", id, q)
		}
		if q, _, err := NewQueryBuilder(nil).WithDialect(DialectDollar).Table(id).ToSQL(); err == nil {
			t.Errorf("Table(%q) succeeded with SQL %q, want error", id, q)
		}
	}

	// Verify a quoted identifier containing '?' never reaches DialectDollar.rebind
	// and gets rewritten into "$1".
	q, _, err := NewQueryBuilder(nil).WithDialect(DialectDollar).Table("users").Where(`"a?b"`, "=", "x").ToSQL()
	if err == nil || strings.Contains(q, "$1") {
		t.Fatalf(`Postgres ToSQL with '"a?b"' = %q, %v; want error and no rebind`, q, err)
	}

	valid := []string{
		"id",
		"name",
		"_internal",
		"user_id_2",
		"users.id",
		"t1.created_at",
	}
	for _, id := range valid {
		if !isValidIdentifier(id) {
			t.Errorf("isValidIdentifier(%q) = false, want true", id)
		}
	}
}
