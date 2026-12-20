package database

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
)

// Without ANSI_QUOTES (the default), MySQL and MariaDB read "name" as a string
// literal rather than a column, so Where("\"name\"", "=", "name") matches every
// row, and SQLite falls back to a string literal for an unknown "name".
// Backticks are a syntax error on PostgreSQL, and permissive quoted identifiers
// also let '?' slip through to DialectDollar.rebind (#376).
//
// Each dialect accepts only its own quote character around a bare identifier
// ("col" on DialectDollar, `col` on DialectQuestion), so reserved words like
// order/user remain reachable while cross-dialect traps and '?' are rejected.
func TestQuotedIdentifiersPerDialectAcrossEngines(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		dialect := DialectQuestion
		ownQuote := func(id string) string { return "`" + id + "`" }
		wrongQuote := func(id string) string { return `"` + id + `"` }
		if e.Driver == "pgx" {
			dialect = DialectDollar
			ownQuote = func(id string) string { return `"` + id + `"` }
			wrongQuote = func(id string) string { return "`" + id + "`" }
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

		// Reserved-word table ("order" / `order`) and column ("user" / `user`)
		// must keep working with the dialect's own quote character.
		resTable := ownQuote("order")
		resCol := ownQuote("user")
		if _, err := db.ExecContext(ctx, `CREATE TABLE `+resTable+` (id INT PRIMARY KEY, `+resCol+` VARCHAR(50) NOT NULL)`); err != nil {
			t.Fatalf("create reserved table: %v", err)
		}
		for i, u := range []string{"alice", "bob"} {
			if _, err := NewQueryBuilder(db).WithDialect(dialect).Table(resTable).
				Insert(ctx, map[string]any{"id": i + 1, resCol: u}); err != nil {
				t.Fatalf("insert into reserved table row %d: %v", i+1, err)
			}
		}

		t.Run("double-quoted column on Question is rejected and on Dollar matches column only", func(t *testing.T) {
			n, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_quote").
				Where(`"name"`, "=", "name").Count(ctx)
			if dialect == DialectQuestion {
				if err == nil {
					t.Fatalf(`Where("\"name\"", "=", "name") on Question returned count=%d, err=nil; want error`, n)
				}
				return
			}
			if err != nil || n != 0 {
				t.Fatalf(`Where("\"name\"", "=", "name") on Dollar = %d, %v; want 0, nil`, n, err)
			}
		})

		t.Run("wrong-dialect quote is rejected", func(t *testing.T) {
			n, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_quote").
				Where(wrongQuote("name"), "=", "alice").Count(ctx)
			if err == nil {
				t.Fatalf("Where(%q) returned count=%d, err=nil; want error", wrongQuote("name"), n)
			}
		})

		t.Run("reserved word table and column work with dialect quote", func(t *testing.T) {
			type row struct {
				ID   int    `db:"id"`
				User string `db:"user"`
			}
			got, err := All[row](ctx, NewQueryBuilder(db).WithDialect(dialect).Table(resTable).
				Select("id", resCol).
				Where(resCol, "=", "alice").
				OrderBy(resCol, "ASC"))
			if err != nil || len(got) != 1 || got[0].User != "alice" {
				t.Fatalf("reserved word query = %+v, %v; want [alice], nil", got, err)
			}

			// ChunkByID with dialect-quoted id column works on every engine.
			var seen int
			err = NewQueryBuilder(db).WithDialect(dialect).Table(resTable).
				Select("id", resCol).
				ChunkByID(ctx, 1, ownQuote("id"), func(rows *sql.Rows) bool {
					for rows.Next() {
						seen++
					}
					return true
				})
			if err != nil || seen != 2 {
				t.Fatalf("ChunkByID(%q) = seen %d, err %v; want 2, nil", ownQuote("id"), seen, err)
			}
		})

		t.Run("quoted column with question mark is rejected", func(t *testing.T) {
			for _, col := range []string{`"a?b"`, "`a?b`"} {
				q, _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_quote").
					Where(col, "=", "x").ToSQL()
				if err == nil {
					t.Fatalf("Where(%q) returned query %q, err=nil; want error", col, q)
				}
			}
		})
	})
}

func TestIsValidIdentifierForDialect(t *testing.T) {
	alwaysInvalid := []string{
		"",
		`"a?b"`,
		"`a?b`",
		`a?b`,
		`""`,
		"``",
		`"a.b"`,
		"`a.b`",
		`"a b"`,
		"`a b`",
		`"123col"`,
		"`123col`",
		`"users"."id"`,
		"`users`.`id`",
		`users."id"`,
		"users.`id`",
		`123col`,
		`name; DROP TABLE users`,
		`users.id.extra`,
	}
	for _, d := range []Dialect{DialectQuestion, DialectDollar} {
		for _, id := range alwaysInvalid {
			if isValidIdentifierFor(d, id) {
				t.Errorf("isValidIdentifierFor(%v, %q) = true, want false", d, id)
			}
			if q, _, err := NewQueryBuilder(nil).WithDialect(d).Table("users").Where(id, "=", 1).ToSQL(); err == nil {
				t.Errorf("dialect %v Where(%q) succeeded with SQL %q, want error", d, id, q)
			}
			if q, _, err := NewQueryBuilder(nil).WithDialect(d).Table(id).ToSQL(); err == nil {
				t.Errorf("dialect %v Table(%q) succeeded with SQL %q, want error", d, id, q)
			}
		}
	}

	// Dialect-specific quote rules.
	if !isValidIdentifierFor(DialectDollar, `"order"`) {
		t.Error(`DialectDollar must accept "order"`)
	}
	if isValidIdentifierFor(DialectDollar, "`order`") {
		t.Error("DialectDollar must reject `order`")
	}
	if !isValidIdentifierFor(DialectQuestion, "`order`") {
		t.Error("DialectQuestion must accept `order`")
	}
	if isValidIdentifierFor(DialectQuestion, `"order"`) {
		t.Error(`DialectQuestion must reject "order"`)
	}

	// Switching dialect after adding a backtick identifier must reject it.
	if q, _, err := NewQueryBuilder(nil).Table("`order`").WithDialect(DialectDollar).ToSQL(); err == nil {
		t.Fatalf("Table(`order`).WithDialect(DialectDollar) returned %q, err=nil; want error", q)
	}

	// Quoted identifier with '?' never reaches DialectDollar.rebind.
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
	for _, d := range []Dialect{DialectQuestion, DialectDollar} {
		for _, id := range valid {
			if !isValidIdentifierFor(d, id) {
				t.Errorf("isValidIdentifierFor(%v, %q) = false, want true", d, id)
			}
		}
	}
}
