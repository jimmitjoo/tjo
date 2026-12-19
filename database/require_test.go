package database

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// statementRecorder is a DB that remembers the last statement it was asked to run,
// so the SQL of Update and Delete, which do not go through ToSQL, can be read.
// QueryRowContext answers from an empty SQLite query, since a *sql.Row can
// only be made by a real database.
type statementRecorder struct {
	query string
	args  []interface{}
	empty *sql.DB
}

func (r *statementRecorder) QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	r.query, r.args = query, args
	return nil, sql.ErrConnDone
}

func (r *statementRecorder) QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row {
	r.query, r.args = query, args
	return r.empty.QueryRowContext(ctx, "SELECT 1 WHERE 1 = 0")
}

func (r *statementRecorder) ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	r.query, r.args = query, args
	return nil, nil
}

func TestRequireSQL(t *testing.T) {
	table := func() *QueryBuilder { return NewQueryBuilder(nil).Table("invoices") }

	cases := []struct {
		name  string
		qb    *QueryBuilder
		want  string
		wantP []interface{}
	}{
		{
			name:  "alone",
			qb:    table().Require("org", "=", "a"),
			want:  "SELECT * FROM invoices WHERE org = ?",
			wantP: []interface{}{"a"},
		},
		{
			name:  "with one Where, the same rows as before",
			qb:    table().Require("org", "=", "a").Where("status", "=", "draft"),
			want:  "SELECT * FROM invoices WHERE org = ? AND (status = ?)",
			wantP: []interface{}{"a", "draft"},
		},
		{
			name:  "an OrWhere stays inside the group",
			qb:    table().Require("org", "=", "a").Where("status", "=", "draft").OrWhere("status", "=", "unpaid"),
			want:  "SELECT * FROM invoices WHERE org = ? AND (status = ? OR status = ?)",
			wantP: []interface{}{"a", "draft", "unpaid"},
		},
		{
			name: "after the conditions it guards, it still comes first",
			qb:   table().Where("status", "=", "draft").OrWhere("status", "=", "unpaid").Require("org", "=", "a"),
			want: "SELECT * FROM invoices WHERE org = ? AND (status = ? OR status = ?)",
			// The arguments follow the text, not the call order: the rebind
			// to $n numbers them by position.
			wantP: []interface{}{"a", "draft", "unpaid"},
		},
		{
			name:  "a leading OrWhere has nothing to its left to OR with",
			qb:    table().Require("org", "=", "a").OrWhere("status", "=", "unpaid"),
			want:  "SELECT * FROM invoices WHERE org = ? AND (status = ?)",
			wantP: []interface{}{"a", "unpaid"},
		},
		{
			name:  "several are all ANDed",
			qb:    table().Require("org", "=", "a").Require("region", "!=", "eu").Where("x", "=", 1).OrWhere("y", "=", 2),
			want:  "SELECT * FROM invoices WHERE org = ? AND region != ? AND (x = ? OR y = ?)",
			wantP: []interface{}{"a", "eu", 1, 2},
		},
		{
			name: "WhereIn, WhereNull, WhereBetween and WhereContainsAny inside the group",
			qb: table().Require("org", "=", "a").
				WhereIn("id", []interface{}{1, 2}).
				OrWhere("status", "=", "unpaid").
				WhereNull("deleted_at").
				WhereBetween("total", 10, 20).
				WhereContainsAny([]string{"name", "note"}, "x"),
			want: "SELECT * FROM invoices WHERE org = ? AND (id IN (?, ?) OR status = ? AND deleted_at IS NULL AND total BETWEEN ? AND ?" +
				" AND (LOWER(name) LIKE LOWER(?) ESCAPE '!' OR LOWER(note) LIKE LOWER(?) ESCAPE '!'))",
			wantP: []interface{}{"a", 1, 2, "unpaid", 10, 20, "%x%", "%x%"},
		},
		{
			name: "the rest of the statement is unchanged",
			qb: table().Select("id").Require("org", "=", "a").Where("x", "=", 1).OrWhere("y", "=", 2).
				GroupBy("id").Having("COUNT(*)", ">", 1).OrderBy("id", "DESC").Limit(5).Offset(10),
			want:  "SELECT id FROM invoices WHERE org = ? AND (x = ? OR y = ?) GROUP BY id HAVING COUNT(*) > ? ORDER BY id DESC LIMIT 5 OFFSET 10",
			wantP: []interface{}{"a", 1, 2, 1},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, params, err := c.qb.ToSQL()
			require.NoError(t, err)
			assert.Equal(t, c.want, got)
			assert.Equal(t, c.wantP, params)
		})
	}

	t.Run("PostgreSQL numbers the placeholders in the order they appear", func(t *testing.T) {
		got, params, err := NewQueryBuilder(nil).WithDialect(DialectDollar).Table("invoices").
			Where("status", "=", "draft").WhereIn("id", []interface{}{7, 8}).OrWhere("status", "=", "unpaid").
			Require("org", "=", "a").ToSQL()
		require.NoError(t, err)
		assert.Equal(t, "SELECT * FROM invoices WHERE org = $1 AND (status = $2 AND id IN ($3, $4) OR status = $5)", got)
		assert.Equal(t, []interface{}{"a", "draft", 7, 8, "unpaid"}, params)
	})

	t.Run("a builder without Require renders as it always has", func(t *testing.T) {
		got, _, err := table().Where("a", "=", 1).OrWhere("b", "=", 2).ToSQL()
		require.NoError(t, err)
		assert.Equal(t, "SELECT * FROM invoices WHERE a = ? OR b = ?", got)
	})

	t.Run("a new Table drops it with the rest of the statement", func(t *testing.T) {
		got, _, err := table().Require("org", "=", "a").Table("other").ToSQL()
		require.NoError(t, err)
		assert.Equal(t, "SELECT * FROM other", got)
	})
}

func TestRequireRefusesWhatItCannotBind(t *testing.T) {
	for _, c := range []struct{ column, operator string }{
		{"org; DROP TABLE invoices", "="},
		{"org", "= 1 OR 1 ="},
		// IN and BETWEEN take their right-hand side as SQL text in Where,
		// which a scope value must never be; IS NULL takes none.
		{"org", "IN"},
		{"org", "not in"},
		{"org", "BETWEEN"},
		{"org", "IS NULL"},
		{"org", "is not null"},
	} {
		_, _, err := NewQueryBuilder(nil).Table("invoices").Require(c.column, c.operator, "a").ToSQL()
		assert.Error(t, err, "Require(%q, %q) was accepted", c.column, c.operator)
	}
}

func TestRequireHoldsInUpdateDeleteAndCount(t *testing.T) {
	ctx := context.Background()
	empty, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { empty.Close() })
	rec := &statementRecorder{empty: empty}
	table := func() *QueryBuilder {
		return newQueryBuilderWithDB(rec, nil).WithDialect(DialectDollar).Table("invoices").
			Require("org", "=", "a").Where("status", "=", "draft").OrWhere("status", "=", "unpaid")
	}

	_, err = table().Update(ctx, map[string]interface{}{"note": "x"})
	require.NoError(t, err)
	assert.Equal(t, "UPDATE invoices SET note = $1 WHERE org = $2 AND (status = $3 OR status = $4)", rec.query)
	assert.Equal(t, []interface{}{"x", "a", "draft", "unpaid"}, rec.args)

	_, err = table().Delete(ctx)
	require.NoError(t, err)
	assert.Equal(t, "DELETE FROM invoices WHERE org = $1 AND (status = $2 OR status = $3)", rec.query)
	assert.Equal(t, []interface{}{"a", "draft", "unpaid"}, rec.args)

	_, _ = table().SoftDelete(ctx)
	assert.True(t, strings.HasSuffix(rec.query, " WHERE org = $2 AND (status = $3 OR status = $4)"), rec.query)

	_, _ = table().Count(ctx)
	assert.Equal(t, "SELECT COUNT(*) FROM invoices WHERE org = $1 AND (status = $2 OR status = $3)", rec.query)

	_, _ = table().Exists(ctx)
	assert.Equal(t, "SELECT COUNT(*) FROM invoices WHERE org = $1 AND (status = $2 OR status = $3)", rec.query)

	_, _ = table().Paginate(2, 10).Get(ctx)
	assert.Equal(t, "SELECT * FROM invoices WHERE org = $1 AND (status = $2 OR status = $3) LIMIT 10 OFFSET 10", rec.query)
}

// Require is what the rows of every database come back by, and what Update
// and Delete reach, with an OrWhere in the chain.
func TestRequireOnEveryDatabase(t *testing.T) {
	containsDatabases(t, func(t *testing.T, db *sql.DB, dialect Dialect) {
		ctx := context.Background()
		// kept = 1 for 1, 2 and 4; 3 is the row an OrWhere used to let in.
		kept := func() *QueryBuilder {
			return NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_contains").Require("kept", "=", 1)
		}

		if got := containsIDs(t, kept().Where("id", "=", 1).OrWhere("id", "=", 3)); !sameInts(got, []int{1}) {
			t.Errorf("Where/OrWhere rows = %v, want [1]", got)
		}
		if got := containsIDs(t, kept().WhereIn("id", []interface{}{3}).OrWhere("id", "=", 4)); !sameInts(got, []int{4}) {
			t.Errorf("WhereIn/OrWhere rows = %v, want [4]", got)
		}
		if got := containsIDs(t, kept().Where("id", "=", 2).OrWhere("name", "LIKE", "Alan%")); !sameInts(got, []int{2}) {
			t.Errorf("LIKE rows = %v, want [2]", got)
		}
		n, err := kept().Where("id", "=", 1).OrWhere("id", "=", 3).Count(ctx)
		require.NoError(t, err)
		if n != 1 {
			t.Errorf("Count = %d, want 1", n)
		}

		if _, err := kept().Where("id", "=", 1).OrWhere("id", "=", 3).Update(ctx, map[string]interface{}{"note": "touched"}); err != nil {
			t.Fatal(err)
		}
		if got := containsIDs(t, NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_contains").Where("note", "=", "touched")); !sameInts(got, []int{1}) {
			t.Errorf("Update reached %v, want [1]", got)
		}

		if _, err := kept().Where("id", "=", 2).OrWhere("id", "=", 3).Delete(ctx); err != nil {
			t.Fatal(err)
		}
		if got := containsIDs(t, NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_contains")); !sameInts(got, []int{1, 3, 4}) {
			t.Errorf("after Delete the table holds %v, want [1 3 4]", got)
		}
	})
}

// Chunk and ChunkByID copy the builder for each page; the copy has to keep
// what Require set, or every page is every tenant's.
func TestChunkKeepsRequire(t *testing.T) {
	containsDatabases(t, func(t *testing.T, db *sql.DB, dialect Dialect) {
		ctx := context.Background()
		kept := func() *QueryBuilder {
			return NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_contains").
				Select("id").Require("kept", "=", 0).Where("id", ">", 0).OrWhere("id", "<", 100)
		}
		collect := func(ids *[]int) func(rows *sql.Rows) bool {
			return func(rows *sql.Rows) bool {
				for rows.Next() {
					var id int
					if err := rows.Scan(&id); err != nil {
						t.Fatal(err)
					}
					*ids = append(*ids, id)
				}
				return false
			}
		}

		var ids []int
		require.NoError(t, kept().OrderBy("id", "ASC").Chunk(ctx, 10, collect(&ids)))
		if !sameInts(ids, []int{3}) {
			t.Errorf("Chunk rows = %v, want [3]", ids)
		}

		ids = nil
		require.NoError(t, kept().ChunkByID(ctx, 10, "id", collect(&ids)))
		if !sameInts(ids, []int{3}) {
			t.Errorf("ChunkByID rows = %v, want [3]", ids)
		}
	})
}
