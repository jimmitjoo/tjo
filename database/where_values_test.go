package database

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

// Where and OrWhere with IN, NOT IN or BETWEEN take their values, never SQL:
// each value is a bound parameter, as with WhereIn and WhereBetween, and a
// value that is not a list of them is an error before any SQL is run.
func TestWhereWithAListOperatorBindsItsValues(t *testing.T) {
	ctx := context.Background()
	containsDatabases(t, func(t *testing.T, db *sql.DB, dialect Dialect) {
		qb := func() *QueryBuilder { return NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_contains") }
		ids := func(t *testing.T, q *QueryBuilder) []int {
			t.Helper()
			rows, err := All[struct {
				ID int `db:"id"`
			}](ctx, q.OrderBy("id", "ASC"))
			if err != nil {
				t.Fatal(err)
			}
			out := []int{}
			for _, r := range rows {
				out = append(out, r.ID)
			}
			return out
		}
		same := func(t *testing.T, got []int, want ...int) {
			t.Helper()
			if len(want) == 0 {
				want = []int{}
			}
			if len(got) != len(want) {
				t.Fatalf("ids = %v, want %v", got, want)
			}
			for i := range got {
				if got[i] != want[i] {
					t.Fatalf("ids = %v, want %v", got, want)
				}
			}
		}

		t.Run("a list", func(t *testing.T) {
			same(t, ids(t, qb().Where("id", "IN", []any{1, 3})), 1, 3)
			same(t, ids(t, qb().Where("id", "in", []int{2, 4})), 2, 4)
			same(t, ids(t, qb().Where("id", "NOT IN", []any{1, 3})), 2, 4)
			same(t, ids(t, qb().Where("name", "IN", []string{"Ada Lovelace", "Alan Turing"})), 1, 3)
			same(t, ids(t, qb().Where("id", "BETWEEN", []any{2, 3})), 2, 3)
			same(t, ids(t, qb().Where("id", "between", [2]int{3, 4})), 3, 4)
			same(t, ids(t, qb().Where("kept", "=", 0).OrWhere("id", "IN", []any{1})), 1, 3)
			same(t, ids(t, qb().Where("id", "IN", []any{})))
			same(t, ids(t, qb().Where("id", "NOT IN", []any{})), 1, 2, 3, 4)
		})

		t.Run("a value that is not a list", func(t *testing.T) {
			for name, q := range map[string]*QueryBuilder{
				"IN text":         qb().Where("id", "IN", "(1, 2)"),
				"IN text, OR":     qb().Where("id", "=", 1).OrWhere("id", "IN", "(2) OR 1 = 1"),
				"NOT IN text":     qb().Where("id", "NOT IN", "(1)"),
				"BETWEEN text":    qb().Where("id", "BETWEEN", "1 AND 4"),
				"BETWEEN one":     qb().Where("id", "BETWEEN", []any{1}),
				"BETWEEN three":   qb().Where("id", "BETWEEN", []any{1, 2, 3}),
				"IN one value":    qb().Where("id", "IN", 1),
				"IN bytes":        qb().Where("name", "IN", []byte("x")),
				"IN nil":          qb().Where("id", "IN", nil),
				"under a Require": qb().Require("kept", "=", 1).Where("id", "IN", "(1)) OR (1 = 1"),
				"lower-case text": qb().Where("id", "in", "(1, 2)"),
			} {
				t.Run(name, func(t *testing.T) {
					got, args, err := q.ToSQL()
					if err == nil {
						t.Fatalf("no error; it rendered %q with %v", got, args)
					}
					if !strings.Contains(err.Error(), "list") {
						t.Errorf("err = %v, want one that says it takes a list", err)
					}
				})
			}
		})

		t.Run("update and delete", func(t *testing.T) {
			if _, err := qb().Where("id", "IN", "(1) OR 1 = 1").Update(ctx, map[string]any{"kept": 9}); err == nil {
				t.Error("Update with IN text: no error")
			}
			if _, err := qb().Where("id", "IN", "(1) OR 1 = 1").Delete(ctx); err == nil {
				t.Error("Delete with IN text: no error")
			}
			same(t, ids(t, qb().Where("kept", "=", 9)))
			same(t, ids(t, qb()), 1, 2, 3, 4)

			if _, err := qb().Where("id", "IN", []any{2, 4}).Update(ctx, map[string]any{"kept": 7}); err != nil {
				t.Fatalf("Update with a list: %v", err)
			}
			same(t, ids(t, qb().Where("kept", "=", 7)), 2, 4)
			if _, err := qb().Where("id", "BETWEEN", []any{3, 4}).Delete(ctx); err != nil {
				t.Fatalf("Delete with a list: %v", err)
			}
			same(t, ids(t, qb()), 1, 2)
		})
	})
}
